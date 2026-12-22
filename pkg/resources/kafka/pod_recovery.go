// Copyright 2026 Adobe. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package kafka

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"time"

	"emperror.dev/errors"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	apiutil "github.com/banzaicloud/koperator/api/util"
	banzaiv1beta1 "github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	"github.com/banzaicloud/koperator/pkg/k8sutil"
	"github.com/banzaicloud/koperator/pkg/util"
	kafkautils "github.com/banzaicloud/koperator/pkg/util/kafka"
)

type brokerPodUpdateAction int

const (
	brokerPodActionNone brokerPodUpdateAction = iota
	brokerPodActionUpdateLabels
	brokerPodActionWaitPendingGrace
	brokerPodActionRecoverPending
	brokerPodActionRecoverFailed
	brokerPodActionRollingUpgrade
)

type brokerPodUpdateDecision struct {
	action        brokerPodUpdateAction
	patchBytes    []byte
	specIntentErr error
	podTainted    bool
	stoppedHelper bool
	bypassBackoff bool
	requeueAfter  time.Duration
}

const scheduledPendingPodGracePeriod = time.Minute

type brokerPodStates struct {
	existing            map[string]struct{}
	failed              map[string]struct{}
	neverStartedPending map[string]*corev1.Pod
	stoppedHelper       map[string]struct{}
}

func (r *Reconciler) collectBrokerPodStates(pods []corev1.Pod) brokerPodStates {
	states := brokerPodStates{
		existing:            make(map[string]struct{}, len(pods)),
		failed:              make(map[string]struct{}),
		neverStartedPending: make(map[string]*corev1.Pod),
		stoppedHelper:       make(map[string]struct{}),
	}
	for i := range pods {
		pod := &pods[i]
		brokerID := pod.GetLabels()[banzaiv1beta1.BrokerIdLabelKey]
		states.existing[brokerID] = struct{}{}
		if !kafkautils.IsManagedByCluster(pod, r.KafkaCluster) {
			continue
		}
		if r.isRecoverableFailedBrokerPod(pod) {
			states.failed[brokerID] = struct{}{}
		} else if isNeverStartedPendingBrokerPod(pod) {
			states.neverStartedPending[brokerID] = pod
		}
		if k8sutil.IsPodContainsTerminatedOtherContainer(pod, kafkaContainerName) {
			states.stoppedHelper[brokerID] = struct{}{}
		}
	}
	return states
}

// stoppedHelperBreaksServiceReachability reports whether a non-Ready broker Pod loses Service
// reachability (per-broker Service without PublishNotReadyAddresses). Headless broker Pods set
// Spec.Subdomain and stay reachable through their headless Service even when not Ready, regardless
// of the cluster's current HeadlessServiceEnabled flag.
//
// Known edge case: a leaving broker keeps its existing per-broker Service as-is, so it does not
// pick up a later spec.publishNotReadyAddresses change. If publishNotReadyAddresses is flipped from
// false to true during removal and a helper container of that broker stops afterwards, this check
// treats the broker as reachable even though its Service still drops not-Ready endpoints; removal
// can stall until the Pod is deleted or publishNotReadyAddresses is reverted to false.
func (r *Reconciler) stoppedHelperBreaksServiceReachability(pod *corev1.Pod) bool {
	return pod.Spec.Subdomain == "" && !r.KafkaCluster.Spec.PublishNotReadyAddresses
}

// Broker pods use RestartPolicy: Never, so any PodFailed phase is terminal regardless of Reason.
// Helper containers are excluded so a helper exit does not trigger immediate broker replacement.
func isBrokerPodFailed(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodFailed ||
		k8sutil.IsPodContainsTerminatedContainerByName(pod, kafkaContainerName)
}

func (r *Reconciler) isRecoverableFailedBrokerPod(pod *corev1.Pod) bool {
	if isBrokerPodFailed(pod) {
		return true
	}
	return r.stoppedHelperBreaksServiceReachability(pod) && k8sutil.IsPodContainsTerminatedOtherContainer(pod, kafkaContainerName)
}

func isNativeSidecarInitContainer(initContainers []corev1.Container, name string) bool {
	for i := range initContainers {
		if initContainers[i].Name == name {
			return initContainers[i].RestartPolicy != nil &&
				*initContainers[i].RestartPolicy == corev1.ContainerRestartPolicyAlways
		}
	}
	return false
}

// isNeverStartedPendingBrokerPod reports whether pod is still Pending and has never started
// the kafka broker container (nor has a non-sidecar init container currently running). This covers
// both never-scheduled pods (FailedScheduling: CPU/memory, affinity/taints, removed PVC) and
// scheduled pods stuck before Kafka starts (ImagePullBackOff, CreateContainerConfigError,
// FailedMount), even when regular or native sidecar containers are already running. When the
// desired pod spec has changed or the pod is tainted, such a pod holds no live broker state and
// can be deleted bypassing the rolling-upgrade gate to break the deadlock where the unstarted
// broker keeps the gate closed.
func isNeverStartedPendingBrokerPod(pod *corev1.Pod) bool {
	if pod == nil || pod.Status.Phase != corev1.PodPending {
		return false
	}
	for _, cs := range pod.Status.InitContainerStatuses {
		if cs.State.Running != nil && !isNativeSidecarInitContainer(pod.Spec.InitContainers, cs.Name) {
			return false
		}
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name != kafkaContainerName {
			continue
		}
		if cs.State.Running != nil ||
			(cs.Started != nil && *cs.Started) ||
			cs.State.Terminated != nil ||
			cs.LastTerminationState.Terminated != nil ||
			cs.RestartCount > 0 {
			return false
		}
	}
	return true
}

func isBlockedWaitingReason(reason string) bool {
	return reason != "" && reason != "ContainerCreating" && reason != "PodInitializing"
}

func scheduledPendingPodHasBlockedStartup(pod *corev1.Pod) bool {
	for _, cs := range pod.Status.InitContainerStatuses {
		if cs.State.Waiting != nil && isBlockedWaitingReason(cs.State.Waiting.Reason) {
			return true
		}
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name != kafkaContainerName {
			continue
		}
		if cs.State.Waiting != nil && isBlockedWaitingReason(cs.State.Waiting.Reason) {
			return true
		}
	}
	return false
}

func scheduledPendingPodAnchorTime(pod *corev1.Pod) time.Time {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionTrue && !cond.LastTransitionTime.IsZero() {
			return cond.LastTransitionTime.Time
		}
	}
	if !pod.CreationTimestamp.IsZero() {
		return pod.CreationTimestamp.Time
	}
	return time.Time{}
}

// pendingPodGraceWait returns the remaining startup grace wait for a scheduled never-started
// Pending pod that shows no blocked-startup evidence yet, or 0 when it may be replaced now.
func (r *Reconciler) pendingPodGraceWait(pod *corev1.Pod) time.Duration {
	if pod.Spec.NodeName == "" || scheduledPendingPodHasBlockedStartup(pod) {
		return 0
	}
	anchor := scheduledPendingPodAnchorTime(pod)
	if anchor.IsZero() {
		return scheduledPendingPodGracePeriod
	}
	elapsed := r.now().Sub(anchor)
	if elapsed >= scheduledPendingPodGracePeriod {
		return 0
	}
	return scheduledPendingPodGracePeriod - elapsed
}

// classifyBrokerPodUpdate owns the single set of rules deciding whether currentPod is left alone,
// label-updated in place, deferred for a pending startup grace period, recovered immediately, or
// replaced through the health-gated rolling-upgrade flow.
func (r *Reconciler) classifyBrokerPodUpdate(log logr.Logger, desiredPod, currentPod *corev1.Pod, recoveryOnly bool) brokerPodUpdateDecision {
	// Compare koperator's desired spec against the last-applied annotation (not the live pod) so
	// admission-controller mutations do not trigger restarts while intentional CR changes always do.
	intentChanged, patchBytes, specIntentErr := podSpecIntentChanged(currentPod, desiredPod)
	brokerID := currentPod.Labels[banzaiv1beta1.BrokerIdLabelKey]
	brokerState := r.KafkaCluster.Status.BrokersState[brokerID]
	podTainted := r.isPodTainted(log, currentPod)
	stoppedHelper := !isBrokerPodFailed(currentPod) && k8sutil.IsPodContainsTerminatedOtherContainer(currentPod, kafkaContainerName)
	decision := brokerPodUpdateDecision{
		patchBytes:    patchBytes,
		specIntentErr: specIntentErr,
		podTainted:    podTainted,
		stoppedHelper: stoppedHelper,
		bypassBackoff: intentChanged || brokerState.ConfigurationState == banzaiv1beta1.ConfigOutOfSync,
	}

	if r.isRecoverableFailedBrokerPod(currentPod) {
		decision.action = brokerPodActionRecoverFailed
		return decision
	}

	if isNeverStartedPendingBrokerPod(currentPod) {
		needsReplacement := podTainted ||
			(specIntentErr == nil && intentChanged && !r.isLabelsOnlyPatch(patchBytes)) ||
			(specIntentErr != nil && podUnschedulableReferencingRemovedPVC(currentPod, desiredPod))
		if needsReplacement {
			if graceWait := r.pendingPodGraceWait(currentPod); graceWait > 0 {
				decision.action = brokerPodActionWaitPendingGrace
				decision.requeueAfter = graceWait
				return decision
			}
			decision.action = brokerPodActionRecoverPending
			return decision
		}
	}
	if recoveryOnly {
		return decision
	}

	if !stoppedHelper && specIntentErr == nil && !podTainted && r.isLabelsOnlyPatch(patchBytes) {
		decision.action = brokerPodActionUpdateLabels
		return decision
	}
	if specIntentErr == nil && !podTainted && !intentChanged && !stoppedHelper && brokerState.ConfigurationState == banzaiv1beta1.ConfigInSync {
		return decision
	}
	decision.action = brokerPodActionRollingUpgrade
	return decision
}

// findPendingBrokersForRecovery returns broker IDs whose never-started Pending pod should be
// queued for recovery checking:
//   - in-spec brokers ready for immediate replacement (tainted, spec changed excluding
//     labels-only patches, or unscheduled pod referencing a removed PVC when last-applied
//     comparison fails); in-spec Pending pods still in their startup grace window are excluded
//     so they do not share recovery priority ahead of failed pods
//   - leaving brokers with an unfinished downscale, without preparing their pod here; the restore
//     loop handles preparation, operational errors, unrestorable skips, startup grace, and
//     replacement in one place
func (r *Reconciler) findPendingBrokersForRecovery(ctx context.Context, log logr.Logger, neverStartedPendingBrokers map[string]*corev1.Pod, standaloneBootstrapControllerID int32) map[string]struct{} {
	if len(neverStartedPendingBrokers) == 0 {
		return nil
	}
	pendingForRecovery := make(map[string]struct{}, len(neverStartedPendingBrokers))
	for brokerIDStr, currentPod := range neverStartedPendingBrokers {
		broker := util.GetBrokerFromKafkaClusterSpec(brokerIDStr, r.KafkaCluster.Spec)
		if broker == nil {
			if isUnfinishedDownscale(r.KafkaCluster.Status.BrokersState[brokerIDStr].GracefulActionState.CruiseControlState) {
				pendingForRecovery[brokerIDStr] = struct{}{}
			}
			continue
		}
		brokerConfig, err := broker.GetBrokerConfig(r.KafkaCluster.Spec)
		if err != nil {
			continue
		}
		desiredPod, err := r.desiredPodForBroker(ctx, *broker, brokerConfig, nil, standaloneBootstrapControllerID, r.KafkaCluster.Spec.HeadlessServiceEnabled, false, log)
		if err != nil {
			continue
		}
		if r.classifyBrokerPodUpdate(log, desiredPod, currentPod, true).action == brokerPodActionRecoverPending {
			pendingForRecovery[brokerIDStr] = struct{}{}
		}
	}
	return pendingForRecovery
}

func (r *Reconciler) checkPodRecoveryBackoff(log logr.Logger, currentPod *corev1.Pod, brokerID string, bypassBackoff bool) error {
	recoveryKey := brokerRecoveryKey(r.KafkaCluster.Namespace, r.KafkaCluster.Name, r.KafkaCluster.UID, brokerID)
	if bypassBackoff {
		// Spec or read-only config changes may fix the failure; replace immediately without waiting out backoff.
		r.podRecoveryBackoff.Reset(recoveryKey)
		return nil
	}
	if allow, wait := r.podRecoveryBackoff.AllowDelete(recoveryKey, currentPod.UID); !allow {
		log.Info("backing off repeated failed broker pod replacement",
			banzaiv1beta1.BrokerIdLabelKey, brokerID,
			"requeueAfter", wait.Round(time.Millisecond))
		return errorfactory.BrokerRecoveryBackoff{
			Err:          errors.New("repeated broker pod failure backoff"),
			RequeueAfter: wait,
		}
	}
	return nil
}

func (r *Reconciler) pruneRemovedBrokerRecoveryBackoff() {
	activeBrokers := make(map[string]struct{}, len(r.KafkaCluster.Spec.Brokers)+len(r.KafkaCluster.Status.BrokersState))
	for _, b := range r.KafkaCluster.Spec.Brokers {
		activeBrokers[strconv.Itoa(int(b.Id))] = struct{}{}
	}
	for id := range r.KafkaCluster.Status.BrokersState {
		activeBrokers[id] = struct{}{}
	}
	r.podRecoveryBackoff.PruneClusterBrokers(r.KafkaCluster.Namespace, r.KafkaCluster.Name, r.KafkaCluster.UID, activeBrokers)
}

func (r *Reconciler) recoverBrokerPod(log logr.Logger, currentPod *corev1.Pod, desiredType reflect.Type, brokerID string, decision brokerPodUpdateDecision) error {
	if currentPod.DeletionTimestamp != nil {
		return nil
	}
	if decision.stoppedHelper && r.KafkaCluster.Spec.KRaftMode {
		podList := &corev1.PodList{}
		matchingLabels := client.MatchingLabels(apiutil.LabelsForKafka(r.KafkaCluster.Name))
		if err := r.DirectClient.List(context.TODO(), podList,
			client.ListOption(client.InNamespace(r.KafkaCluster.Namespace)),
			client.ListOption(matchingLabels),
		); err != nil {
			return errors.WrapIf(err, "failed to list broker pods for KRaft controller quorum check")
		}
		if blockingControllers := r.controllersBlockingKRaftQuorum(filterManagedBrokerPods(podList.Items, r.KafkaCluster), currentPod); len(blockingControllers) > 0 {
			log.Info("waiting for KRaft controllers to rejoin quorum before replacing broker pod",
				banzaiv1beta1.BrokerIdLabelKey, brokerID,
				"notReadyControllerBrokerIDs", strings.Join(blockingControllers, ","))
			return errorfactory.BrokerRecoveryBackoff{
				Err:          errors.New("KRaft controller quorum is not stable yet"),
				RequeueAfter: 15 * time.Second,
			}
		}
	}
	if err := r.checkPodRecoveryBackoff(log, currentPod, brokerID, decision.bypassBackoff); err != nil {
		return err
	}
	if decision.action == brokerPodActionRecoverPending {
		logRecoverablePendingBrokerPod(log, currentPod)
	} else {
		logFailedBrokerPod(log, currentPod)
	}
	return r.deleteBrokerPod(log, currentPod, desiredType, brokerID)
}

func (r *Reconciler) logBrokerPodUpdateReason(log logr.Logger, desiredType reflect.Type, decision brokerPodUpdateDecision) {
	switch {
	case decision.specIntentErr != nil:
		log.Error(decision.specIntentErr, "could not compare desired pod against last-applied configuration", "kind", desiredType)
	case decision.podTainted:
		log.Info("pod has tainted labels, deleting it")
	case decision.stoppedHelper:
		if decision.action == brokerPodActionRecoverFailed {
			log.Info("helper container terminated, replacing broker pod")
		} else {
			log.Info("helper container terminated, scheduling rolling upgrade")
		}
	case len(decision.patchBytes) > 0 && string(decision.patchBytes) != "{}":
		log.Info("kafka pod spec changed")
		log.V(1).Info("kafka pod spec patch", "patch", string(decision.patchBytes))
	}
}

func logRecoverablePendingBrokerPod(log logr.Logger, pod *corev1.Pod) {
	brokerID := pod.Labels[banzaiv1beta1.BrokerIdLabelKey]
	var scheduleReason, scheduleMessage string
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionFalse {
			scheduleReason = cond.Reason
			scheduleMessage = cond.Message
			break
		}
	}
	log.Info("deleting never-started pending broker pod",
		banzaiv1beta1.BrokerIdLabelKey, brokerID,
		"nodeName", pod.Spec.NodeName,
		"phase", string(pod.Status.Phase),
		"scheduleReason", scheduleReason,
		"scheduleMessage", scheduleMessage)

	for _, cs := range pod.Status.InitContainerStatuses {
		if waiting := cs.State.Waiting; waiting != nil {
			log.Info("waiting init container for never-started pending broker pod",
				banzaiv1beta1.BrokerIdLabelKey, brokerID,
				"initContainerName", cs.Name,
				"reason", waiting.Reason)
		}
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if waiting := cs.State.Waiting; waiting != nil {
			log.Info("waiting container for never-started pending broker pod",
				banzaiv1beta1.BrokerIdLabelKey, brokerID,
				"containerName", cs.Name,
				"reason", waiting.Reason)
		}
	}
}

func logFailedBrokerPod(log logr.Logger, pod *corev1.Pod) {
	brokerID := pod.Labels[banzaiv1beta1.BrokerIdLabelKey]
	log.Info("deleting failed broker pod",
		banzaiv1beta1.BrokerIdLabelKey, brokerID,
		"phase", string(pod.Status.Phase),
		"reason", pod.Status.Reason,
		"message", pod.Status.Message)

	for _, cs := range pod.Status.InitContainerStatuses {
		if terminated := cs.State.Terminated; k8sutil.IsFailedTermination(terminated) {
			log.Info("terminated init container for broker pod",
				banzaiv1beta1.BrokerIdLabelKey, brokerID,
				"initContainerName", cs.Name,
				"exitCode", terminated.ExitCode,
				"reason", terminated.Reason)
		}
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if terminated := cs.State.Terminated; terminated != nil {
			log.Info("terminated container for broker pod",
				banzaiv1beta1.BrokerIdLabelKey, brokerID,
				"containerName", cs.Name,
				"exitCode", terminated.ExitCode,
				"reason", terminated.Reason)
		}
	}
}
