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

// This file guards the deletion of broker data. The recorded Cruise Control state can be wrong, so a broker or
// disk is only deleted when Kafka confirms that it holds no replicas, or when its data is already gone.

import (
	"cmp"
	"context"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"emperror.dev/errors"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	apiutil "github.com/banzaicloud/koperator/api/util"
	"github.com/banzaicloud/koperator/api/v1alpha1"
	banzaiv1beta1 "github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/k8sutil"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	"github.com/banzaicloud/koperator/pkg/scale"
	"github.com/banzaicloud/koperator/pkg/util"
	kafkautils "github.com/banzaicloud/koperator/pkg/util/kafka"
)

const (
	// drainRetryBackoff separates a finished drain that left replicas behind from the next one.
	drainRetryBackoff = 30 * time.Second
	// drainRepeatBackoff is the wait while another drain is unlikely to do better: for a broker that is not serving,
	// and for a disk.
	drainRepeatBackoff = 5 * time.Minute
	// retainedDataRequeue is how soon a kept broker or disk is checked again.
	retainedDataRequeue = 20 * time.Second
	// kafkaCheckBudget limits the time that one reconcile spends on asking Kafka about removed brokers. It is shared,
	// so that several kept brokers cannot add up. Four request deadlines: enough for a full topic list from each of
	// 30 brokers at 4 seconds each.
	kafkaCheckBudget = 2 * time.Minute
)

type dataState int

const (
	dataEmpty dataState = iota
	dataPresent
	dataUnknown
)

// retainedData is a broker (empty mountPath) or disk that was not deleted, and why.
type retainedData struct {
	brokerID  string
	mountPath string
	reason    string
}

func (r *Reconciler) retain(log logr.Logger, brokerID, mountPath, reason string) {
	log.Info("keeping data that is not proven to be unused", banzaiv1beta1.BrokerIdLabelKey, brokerID,
		kafkautils.MountPathAnnotationKey, mountPath, "reason", reason)
	r.retained = append(r.retained, retainedData{brokerID: brokerID, mountPath: mountPath, reason: reason})
}

// recordRetainedData writes what was kept into the status. If the checks did not finish, entries of brokers that
// are still outside the spec stay.
func (r *Reconciler) recordRetainedData(ctx context.Context, incomplete bool) error {
	return k8sutil.UpdateClusterStatus(ctx, r.Client, r.KafkaCluster, func(cluster *banzaiv1beta1.KafkaCluster) {
		kept := slices.Clone(r.retained)
		if incomplete {
			for _, old := range cluster.Status.RetainedData {
				if util.GetBrokerFromKafkaClusterSpec(old.BrokerID, cluster.Spec) == nil {
					kept = append(kept, retainedData{brokerID: old.BrokerID, mountPath: old.MountPath, reason: old.Reason})
				}
			}
		}
		slices.SortStableFunc(kept, func(a, b retainedData) int {
			return cmp.Or(cmp.Compare(a.brokerID, b.brokerID), cmp.Compare(a.mountPath, b.mountPath))
		})
		kept = slices.CompactFunc(kept, func(a, b retainedData) bool {
			return a.brokerID == b.brokerID && a.mountPath == b.mountPath
		})
		cluster.Status.RetainedData = nil
		for _, data := range kept {
			cluster.Status.RetainedData = append(cluster.Status.RetainedData,
				banzaiv1beta1.RetainedData{BrokerID: data.brokerID, MountPath: data.mountPath, Reason: data.reason})
		}
	})
}

func (r *Reconciler) withKafkaClient(f func(kafkaclient.KafkaClient) error) error {
	kafkaClient, closeClient, err := r.kafkaClientProvider.NewFromCluster(r.Client, r.KafkaCluster)
	if err != nil {
		return errors.WrapIf(err, "could not connect to Kafka")
	}
	defer closeClient()
	return f(kafkaClient)
}

// withBrokerCheck runs f with a Kafka client, within what is left of kafkaCheckBudget.
func (r *Reconciler) withBrokerCheck(f func(context.Context, kafkaclient.KafkaClient) error) error {
	left := kafkaCheckBudget - r.kafkaCheckTime
	if left <= 0 {
		return errors.New("no time is left in this reconcile to ask Kafka")
	}
	start := time.Now()
	defer func() { r.kafkaCheckTime += time.Since(start) }()
	ctx, cancel := context.WithTimeout(context.Background(), left)
	defer cancel()
	return r.withKafkaClient(func(kafkaClient kafkaclient.KafkaClient) error {
		return f(ctx, kafkaClient)
	})
}

// brokerData asks Kafka whether a broker still holds replicas. A full topic list is expensive on a large cluster,
// so a live broker is asked for its log dirs first.
func (r *Reconciler) brokerData(brokerID string) (dataState, string) {
	state, reason := dataUnknown, ""
	err := r.withBrokerCheck(func(ctx context.Context, kafkaClient kafkaclient.KafkaClient) error {
		parsed, err := strconv.ParseInt(brokerID, 10, 32)
		if err != nil {
			return err
		}
		id := int32(parsed)
		live, err := kafkaClient.LiveBrokers(ctx)
		if err != nil {
			return err
		}
		if len(live) == 0 {
			return errors.New("Kafka lists no live broker")
		}
		if slices.Contains(live, id) {
			state, reason, err = liveBrokerData(ctx, kafkaClient, id, live)
		} else {
			state, reason, err = deadBrokerData(ctx, kafkaClient, id, live)
		}
		return err
	})
	if err != nil {
		return dataUnknown, err.Error()
	}
	return state, reason
}

const stillAssigned = "Kafka still assigns replicas to the broker"

func liveBrokerData(ctx context.Context, kafkaClient kafkaclient.KafkaClient, id int32, live []int32) (dataState, string, error) {
	// A problem with the log dirs never makes the broker empty. It does not stop a drain either: replicas that Kafka
	// assigns to the broker have other copies to move, and without a drain the removal stays stuck.
	replicas, dirsErr := logDirReplicas(kafkaClient, id)
	// One topic list is enough next to the log dirs. Ask another broker if there is one: it does not share a
	// delay in the metadata of this broker.
	from := id
	if other := slices.IndexFunc(live, func(broker int32) bool { return broker != id }); other >= 0 {
		from = live[other]
	}
	assignments, err := kafkaClient.ReplicaAssignments(ctx, from)
	switch {
	case err == nil && assignments.Assigned[id]:
		return dataPresent, stillAssigned, nil
	case dirsErr != nil:
		return dataUnknown, "", errors.Combine(dirsErr, err)
	case err != nil:
		return dataUnknown, "", err
	case replicas > 0:
		// The metadata does not assign these replicas, so a drain would not move them. Keep the data.
		return dataUnknown, fmt.Sprintf("the broker holds %d replicas that Kafka does not assign to it", replicas), nil
	}
	return dataEmpty, "", nil
}

// logDirReplicas counts the replicas in the log dirs of a live broker. It fails unless it can read every one.
func logDirReplicas(kafkaClient kafkaclient.KafkaClient, id int32) (int, error) {
	dirs, err := kafkaClient.LogDirs(id)
	if err != nil {
		return 0, err
	}
	// Every broker has a log dir. An empty list is how an old broker answers a caller that is not authorized.
	if len(dirs) == 0 {
		return 0, errors.New("the broker reports no log dirs")
	}
	replicas := 0
	for name, dir := range dirs {
		if dir.Err != nil {
			return 0, errors.WrapIff(dir.Err, "log dir %s cannot be read", name)
		}
		replicas += dir.Replicas
	}
	return replicas, nil
}

// deadBrokerData has only the metadata to go by, so every live broker must agree that nothing is assigned.
func deadBrokerData(ctx context.Context, kafkaClient kafkaclient.KafkaClient, id int32, live []int32) (dataState, string, error) {
	for i := 0; i < len(live); i++ {
		assignments, err := kafkaClient.ReplicaAssignments(ctx, live[i])
		if err != nil {
			return dataUnknown, "", err
		}
		if assignments.Assigned[id] {
			return dataPresent, stillAssigned, nil
		}
		for _, broker := range assignments.Live {
			if broker == id {
				return dataUnknown, "", errors.Errorf("broker %d lists the broker as live again", live[i])
			}
			if !slices.Contains(live, broker) {
				live = append(live, broker)
			}
		}
	}
	return dataEmpty, "", nil
}

// logDirData asks a broker whether one of its disks still holds replicas.
func (r *Reconciler) logDirData(brokerID, mountPath string) (dataState, string) {
	state, reason := dataUnknown, ""
	err := r.withKafkaClient(func(kafkaClient kafkaclient.KafkaClient) error {
		dir, found, err := logDirOfMount(kafkaClient, brokerID, mountPath)
		switch {
		case err != nil:
			return err
		case !found:
			reason = "the broker does not report the log dir"
		case dir.Err != nil:
			return errors.WrapIf(dir.Err, "the log dir cannot be read")
		case dir.Replicas > 0:
			state, reason = dataPresent, fmt.Sprintf("the log dir still holds %d replicas", dir.Replicas)
		default:
			state = dataEmpty
		}
		return nil
	})
	if err != nil {
		return dataUnknown, err.Error()
	}
	return state, reason
}

func logDirOfMount(kafkaClient kafkaclient.KafkaClient, brokerID, mountPath string) (kafkaclient.LogDir, bool, error) {
	id, err := strconv.ParseInt(brokerID, 10, 32)
	if err != nil {
		return kafkaclient.LogDir{}, false, err
	}
	dirs, err := kafkaClient.LogDirs(int32(id))
	if err != nil {
		return kafkaclient.LogDir{}, false, err
	}
	want := path.Clean(util.StorageConfigKafkaMountPath(strings.TrimRight(mountPath, "/")))
	for name, dir := range dirs {
		if path.Clean(name) == want {
			return dir, true, nil
		}
	}
	return kafkaclient.LogDir{}, false, nil
}

// isPodServing reports whether the pod is ready and not terminating.
func isPodServing(pod *corev1.Pod) bool {
	return pod != nil && pod.DeletionTimestamp == nil && isPodReady(pod)
}

// isBrokerAlive reports whether the broker has a ready pod and Kafka counts it as live. If Kafka cannot tell,
// a broker with a ready pod is considered alive.
func (r *Reconciler) isBrokerAlive(brokerID string, pod *corev1.Pod) bool {
	if !isPodServing(pod) {
		return false
	}
	alive := true
	_ = r.withBrokerCheck(func(ctx context.Context, kafkaClient kafkaclient.KafkaClient) error {
		live, err := kafkaClient.LiveBrokers(ctx)
		if err != nil {
			return err
		}
		alive = slices.ContainsFunc(live, func(id int32) bool { return strconv.Itoa(int(id)) == brokerID })
		return nil
	})
	return alive
}

// isDiskAlive reports whether the broker can still read the disk, so that it can still be drained.
func (r *Reconciler) isDiskAlive(ctx context.Context, brokerID, mountPath string) (bool, error) {
	pods := &corev1.PodList{}
	if err := r.DirectClient.List(ctx, pods, client.InNamespace(r.KafkaCluster.Namespace), client.MatchingLabels(
		apiutil.MergeLabels(apiutil.LabelsForKafka(r.KafkaCluster.Name), map[string]string{banzaiv1beta1.BrokerIdLabelKey: brokerID}),
	)); err != nil {
		return false, errors.WrapIfWithDetails(err, "could not list pods of broker", "id", brokerID)
	}
	ready := slices.ContainsFunc(filterManagedBrokerPods(pods.Items, r.KafkaCluster), func(pod corev1.Pod) bool {
		return isPodServing(&pod)
	})
	if !ready {
		return false, nil
	}
	alive := true
	_ = r.withKafkaClient(func(kafkaClient kafkaclient.KafkaClient) error {
		dir, found, err := logDirOfMount(kafkaClient, brokerID, mountPath)
		if err != nil {
			return err
		}
		alive = found && dir.Err == nil
		return nil
	})
	return alive, nil
}

// noDataLeft reports whether the data of a broker is already gone, so that there is nothing left to protect.
// A dead broker reaches this state when its PVCs are deleted by hand. pod is nil if the broker has no pod.
func (r *Reconciler) noDataLeft(ctx context.Context, brokerID string, pod *corev1.Pod) (bool, error) {
	// Every PVC of the broker counts, also one that the operator does not manage, for example after a restore.
	// Read from the API server: an empty cache must not look like a broker without PVCs.
	labelled, err := r.brokerPVCs(ctx, brokerID)
	if err != nil {
		return false, err
	}
	pvcs := make(map[string]corev1.PersistentVolumeClaim, len(labelled))
	for _, pvc := range labelled {
		pvcs[pvc.Name] = pvc
	}

	dataVolumes, emptyDir := 0, false
	var volumes []corev1.Volume
	if pod != nil {
		volumes = pod.Spec.Volumes
	}
	for _, volume := range volumes {
		if !strings.HasPrefix(volume.Name, kafkaDataVolumeMount) {
			continue
		}
		dataVolumes++
		emptyDir = emptyDir || volume.EmptyDir != nil
		// A mounted claim counts even if it lost the labels of the broker.
		if claim := volume.PersistentVolumeClaim; claim != nil {
			pvc := corev1.PersistentVolumeClaim{}
			err := r.DirectClient.Get(ctx, client.ObjectKey{Namespace: r.KafkaCluster.Namespace, Name: claim.ClaimName}, &pvc)
			if client.IgnoreNotFound(err) != nil {
				return false, errors.WrapIfWithDetails(err, "could not get pvc", "name", claim.ClaimName)
			}
			if err == nil {
				pvcs[pvc.Name] = pvc
			}
		}
	}

	for _, pvc := range pvcs {
		if pvc.DeletionTimestamp == nil {
			return false, nil
		}
	}
	// A terminating PVC is still in use by a live broker, which can finish its drain first.
	if len(pvcs) > 0 && r.isBrokerAlive(brokerID, pod) {
		return false, nil
	}
	if pod == nil || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return true, nil
	}
	// A pod without any known data volume or PVC gives no proof either way.
	return !emptyDir && (dataVolumes > 0 || len(pvcs) > 0), nil
}

// brokerPVCs reads all PVCs with the labels of the broker from the API server.
func (r *Reconciler) brokerPVCs(ctx context.Context, brokerID string) ([]corev1.PersistentVolumeClaim, error) {
	var pvcs corev1.PersistentVolumeClaimList
	if err := r.DirectClient.List(ctx, &pvcs, client.InNamespace(r.KafkaCluster.Namespace), client.MatchingLabels(
		apiutil.MergeLabels(apiutil.LabelsForKafka(r.KafkaCluster.Name), map[string]string{banzaiv1beta1.BrokerIdLabelKey: brokerID}),
	)); err != nil {
		return nil, errors.WrapIfWithDetails(err, "could not list pvcs for broker", "id", brokerID)
	}
	return pvcs.Items, nil
}

// removalOperation returns the referenced CruiseControlOperation, or nil if there is none.
func (r *Reconciler) removalOperation(ctx context.Context, ref *corev1.LocalObjectReference) (*v1alpha1.CruiseControlOperation, error) {
	if ref == nil {
		return nil, nil
	}
	operation := &v1alpha1.CruiseControlOperation{}
	err := r.DirectClient.Get(ctx, client.ObjectKey{Namespace: r.KafkaCluster.Namespace, Name: ref.Name}, operation)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.WrapIfWithDetails(err, "could not get CruiseControlOperation", "name", ref.Name)
	}
	return operation, nil
}

// stopRemoval deletes the referenced operation if it can still run, which a paused one does once it is unpaused.
// Its finalizer stops a running execution.
func (r *Reconciler) stopRemoval(ctx context.Context, ref *corev1.LocalObjectReference) error {
	operation, err := r.removalOperation(ctx, ref)
	if err != nil || operation == nil {
		return err
	}
	return r.deleteUnfinished(ctx, operation)
}

func (r *Reconciler) deleteUnfinished(ctx context.Context, operation *v1alpha1.CruiseControlOperation) error {
	if operation.IsFinished() {
		return nil
	}
	if err := r.Delete(ctx, operation); client.IgnoreNotFound(err) != nil {
		return errors.WrapIfWithDetails(err, "could not delete CruiseControlOperation", "name", operation.Name)
	}
	return nil
}

// stopRemovalsOf stops the removals of this cluster that target one of the given brokers or log dirs, also those
// that no status refers to because the status write after their creation failed.
func (r *Reconciler) stopRemovalsOf(ctx context.Context, operationType v1alpha1.CruiseControlTaskOperation,
	parameter string, targets []string) error {
	operations, err := r.unfinishedOperations(ctx, operationType, parameter, targets)
	if err != nil {
		return err
	}
	for _, operation := range operations {
		if err := r.deleteUnfinished(ctx, operation); err != nil {
			return err
		}
	}
	return nil
}

// unfinishedOperations returns the operations of this cluster that can still run and target one of the given brokers
// or log dirs.
func (r *Reconciler) unfinishedOperations(ctx context.Context, operationType v1alpha1.CruiseControlTaskOperation,
	parameter string, targets []string) ([]*v1alpha1.CruiseControlOperation, error) {
	return r.unfinishedOperationsWhere(ctx, operationType, parameter,
		func(target string) bool { return slices.Contains(targets, target) })
}

// unfinishedOperationsWhere is unfinishedOperations with a test for the targets.
func (r *Reconciler) unfinishedOperationsWhere(ctx context.Context, operationType v1alpha1.CruiseControlTaskOperation,
	parameter string, match func(string) bool) ([]*v1alpha1.CruiseControlOperation, error) {
	operations := &v1alpha1.CruiseControlOperationList{}
	if err := r.DirectClient.List(ctx, operations, client.InNamespace(r.KafkaCluster.Namespace),
		client.MatchingLabels(apiutil.LabelsForKafka(r.KafkaCluster.Name))); err != nil {
		return nil, errors.WrapIf(err, "could not list CruiseControlOperations")
	}
	var found []*v1alpha1.CruiseControlOperation
	for i := range operations.Items {
		operation := &operations.Items[i]
		if !metav1.IsControlledBy(operation, r.KafkaCluster) || operation.CurrentTaskOperation() != operationType ||
			operation.IsFinished() {
			continue
		}
		if slices.ContainsFunc(strings.Split(operation.CurrentTaskParameters()[parameter], ","), match) {
			found = append(found, operation)
		}
	}
	return found, nil
}

// stopDiskRemoval stops the removal of a disk that is back in the spec.
func (r *Reconciler) stopDiskRemoval(ctx context.Context, brokerID, mountPath string, ref *corev1.LocalObjectReference) error {
	if err := r.stopRemoval(ctx, ref); err != nil {
		return err
	}
	logDir := util.StorageConfigKafkaMountPath(strings.TrimRight(mountPath, "/"))
	return r.stopRemovalsOf(ctx, v1alpha1.OperationRemoveDisks, scale.ParamBrokerIDAndLogDirs, []string{brokerID + "-" + logDir})
}

// cancelRemovalOfReturnedBrokers cancels the downscale of brokers that are back in the spec. The operation is
// deleted before the state is reset, so that a failed delete is retried.
func (r *Reconciler) cancelRemovalOfReturnedBrokers(ctx context.Context, log logr.Logger) error {
	var returned []string
	for _, broker := range r.KafkaCluster.Spec.Brokers {
		brokerID := strconv.Itoa(int(broker.Id))
		state := r.KafkaCluster.Status.BrokersState[brokerID].GracefulActionState
		if !state.CruiseControlState.IsDownscale() {
			continue
		}
		if err := r.stopRemoval(ctx, state.CruiseControlOperationReference); err != nil {
			return err
		}
		returned = append(returned, brokerID)
	}
	if len(returned) == 0 {
		return nil
	}
	if err := r.stopRemovalsOf(ctx, v1alpha1.OperationRemoveBroker, scale.ParamBrokerID, returned); err != nil {
		return err
	}
	log.Info("cancelling the removal of brokers that are back in the spec; they can hold fewer replicas than before, "+
		"run a rebalance to use them fully", "brokers", returned)
	if err := k8sutil.UpdateBrokerStatus(r.Client, returned, r.KafkaCluster,
		banzaiv1beta1.GracefulActionState{CruiseControlState: banzaiv1beta1.GracefulUpscaleSucceeded}, log); err != nil {
		return errors.WrapIfWithDetails(err, "could not update status for brokers", "ids", returned)
	}
	return nil
}

// mayStartNewDrain reports whether a new Cruise Control task may replace the referenced one, which left data behind.
func (r *Reconciler) mayStartNewDrain(ctx context.Context, ref *corev1.LocalObjectReference, backoff time.Duration) (bool, error) {
	operation, err := r.removalOperation(ctx, ref)
	if err != nil || operation == nil {
		return err == nil, err
	}
	// errorPolicy ignore stops retries. The data stays.
	if operation.IsErrorPolicyIgnore() {
		return false, nil
	}
	finished := operation.CurrentTaskFinished()
	return finished == nil || r.now().Sub(finished.Time) >= backoff, nil
}

// removeBrokerIfSafe deletes a broker that left the spec if its data is gone, or if stateAllows its removal and
// Kafka confirms that it holds no replicas. pod is nil if the broker has no pod. ccAvailable reports that Cruise
// Control was asked which brokers can be drained.
func (r *Reconciler) removeBrokerIfSafe(ctx context.Context, brokerID string, pod *corev1.Pod, stateAllows func() bool,
	ccAvailable bool, log logr.Logger) error {
	if pod != nil && pod.DeletionTimestamp != nil {
		log.Info("broker is already terminating", banzaiv1beta1.BrokerIdLabelKey, brokerID)
		return nil
	}
	gone, err := r.noDataLeft(ctx, brokerID, pod)
	if err != nil {
		return err
	}
	if gone {
		// An unfinished drain of a broker without data would be retried forever.
		ref := r.KafkaCluster.Status.BrokersState[brokerID].GracefulActionState.CruiseControlOperationReference
		if err := r.stopRemoval(ctx, ref); err != nil {
			return err
		}
		return r.deleteRemovedBroker(ctx, brokerID, pod, log)
	}
	if !stateAllows() {
		if r.KafkaCluster.Status.BrokersState[brokerID].GracefulActionState.CruiseControlState.IsDownscale() {
			r.stillRetained(brokerID, "")
		}
		if !ccAvailable || !r.cannotBeDrained(brokerID, pod) {
			return nil
		}
		// Nothing else would ever look at this broker again, so either it is empty or the status says why it stays.
		state, reason := r.brokerData(brokerID)
		if state == dataEmpty {
			return r.deleteRemovedBroker(ctx, brokerID, pod, log)
		}
		r.retain(log, brokerID, "", reason+"; no drain started, because Cruise Control does not list the broker")
		return nil
	}

	state, reason := r.brokerData(brokerID)
	switch state {
	case dataEmpty:
		return r.deleteRemovedBroker(ctx, brokerID, pod, log)
	case dataPresent:
		r.retain(log, brokerID, "", reason)
		return r.requireDrain(ctx, brokerID, pod)
	case dataUnknown:
		r.retain(log, brokerID, "", reason)
	}
	return nil
}

// cannotBeDrained reports whether a removed broker waits for a drain that nothing will start: it is not serving,
// and it was not marked for a drain although Cruise Control answered.
func (r *Reconciler) cannotBeDrained(brokerID string, pod *corev1.Pod) bool {
	state := r.KafkaCluster.Status.BrokersState[brokerID].GracefulActionState.CruiseControlState
	return !isPodServing(pod) &&
		(state == banzaiv1beta1.GracefulUpscaleSucceeded || state == banzaiv1beta1.GracefulUpscaleRequired)
}

// requireDrain asks for a new drain of a removed broker that still holds replicas.
func (r *Reconciler) requireDrain(ctx context.Context, brokerID string, pod *corev1.Pod) error {
	// Cruise Control cannot drain a controller-only node.
	if pod != nil && pod.Labels[banzaiv1beta1.ProcessRolesKey] == banzaiv1beta1.ControllerNodeProcessRole {
		return nil
	}
	state := r.KafkaCluster.Status.BrokersState[brokerID].GracefulActionState
	if state.CruiseControlState == banzaiv1beta1.GracefulDownscaleRequired && state.CruiseControlOperationReference == nil {
		return nil
	}
	backoff := drainRepeatBackoff
	if isPodServing(pod) {
		backoff = drainRetryBackoff
	}
	mayStart, err := r.mayStartNewDrain(ctx, state.CruiseControlOperationReference, backoff)
	if err != nil || !mayStart {
		return err
	}
	r.drainRequired = append(r.drainRequired, brokerID)
	return nil
}

// markDrainRequired records the new drains in one update, so that the brokers share one CruiseControlOperation.
func (r *Reconciler) markDrainRequired(ctx context.Context, log logr.Logger) error {
	if len(r.drainRequired) == 0 {
		return nil
	}
	if err := k8sutil.UpdateBrokerStatus(r.Client, r.drainRequired, r.KafkaCluster,
		banzaiv1beta1.GracefulActionState{CruiseControlState: banzaiv1beta1.GracefulDownscaleRequired}, log); err != nil {
		return errors.WrapIfWithDetails(err, "could not update status for brokers", "ids", r.drainRequired)
	}
	return r.deleteReplacedDrains(ctx, v1alpha1.OperationRemoveBroker, scale.ParamBrokerID, r.drainRequired)
}

// deleteReplacedDrains deletes the finished operations of earlier drains of the targets. A broker that stays away
// gets drain after drain, and without a TTL nothing else would delete them. An operation that a status still refers
// to is kept: it tells when that drain finished.
func (r *Reconciler) deleteReplacedDrains(ctx context.Context, operationType v1alpha1.CruiseControlTaskOperation,
	parameter string, targets []string) error {
	if len(targets) == 0 {
		return nil
	}
	operations := &v1alpha1.CruiseControlOperationList{}
	if err := r.DirectClient.List(ctx, operations, client.InNamespace(r.KafkaCluster.Namespace),
		client.MatchingLabels(apiutil.LabelsForKafka(r.KafkaCluster.Name))); err != nil {
		return errors.WrapIf(err, "could not list CruiseControlOperations")
	}
	referenced := map[string]bool{}
	for _, broker := range r.KafkaCluster.Status.BrokersState {
		if ref := broker.GracefulActionState.CruiseControlOperationReference; ref != nil {
			referenced[ref.Name] = true
		}
		for _, volume := range broker.GracefulActionState.VolumeStates {
			if ref := volume.CruiseControlOperationReference; ref != nil {
				referenced[ref.Name] = true
			}
		}
	}
	for i := range operations.Items {
		operation := &operations.Items[i]
		if referenced[operation.Name] || !metav1.IsControlledBy(operation, r.KafkaCluster) ||
			operation.CurrentTaskOperation() != operationType || !operation.IsFinished() ||
			!slices.ContainsFunc(strings.Split(operation.CurrentTaskParameters()[parameter], ","),
				func(target string) bool { return slices.Contains(targets, target) }) {
			continue
		}
		if err := r.Delete(ctx, operation); client.IgnoreNotFound(err) != nil {
			return errors.WrapIfWithDetails(err, "could not delete CruiseControlOperation", "name", operation.Name)
		}
	}
	return nil
}

// stillRetained keeps the record of kept data while another drain of it runs, when it is not checked.
func (r *Reconciler) stillRetained(brokerID, mountPath string) {
	for _, data := range r.KafkaCluster.Status.RetainedData {
		if data.BrokerID == brokerID && data.MountPath == mountPath {
			r.retained = append(r.retained, retainedData{brokerID: brokerID, mountPath: mountPath, reason: data.Reason})
		}
	}
}

func isDiskRemovalState(state banzaiv1beta1.CruiseControlVolumeState) bool {
	return state.IsDiskRemoval() || state.IsDiskRemovalSucceeded() ||
		state == banzaiv1beta1.GracefulDiskRemovalCompletedWithError || state == banzaiv1beta1.GracefulDiskRemovalPaused
}

// forgetDeletedDisks drops the removal state of disks whose PVC no longer exists, for example because the PVC
// of a dead disk was deleted by hand.
func (r *Reconciler) forgetDeletedDisks(ctx context.Context, brokerID string, pvcs []corev1.PersistentVolumeClaim,
	desiredPvcs []*corev1.PersistentVolumeClaim, log logr.Logger) error {
	known := make(map[string]bool, len(pvcs)+len(desiredPvcs))
	for i := range pvcs {
		known[pvcs[i].Annotations[kafkautils.MountPathAnnotationKey]] = true
	}
	for _, pvc := range desiredPvcs {
		known[pvc.Annotations[kafkautils.MountPathAnnotationKey]] = true
	}
	var missing []string
	for mountPath, state := range r.KafkaCluster.Status.BrokersState[brokerID].GracefulActionState.VolumeStates {
		if !known[mountPath] && isDiskRemovalState(state.CruiseControlVolumeState) {
			missing = append(missing, mountPath)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	current, err := r.brokerPVCs(ctx, brokerID)
	if err != nil {
		return err
	}
	for i := range current {
		mount := current[i].Annotations[kafkautils.MountPathAnnotationKey]
		// A PVC without the annotation can belong to any of the disks.
		if mount == "" {
			return nil
		}
		missing = slices.DeleteFunc(missing, func(mountPath string) bool { return mountPath == mount })
	}
	slices.Sort(missing)
	for _, mountPath := range missing {
		if err := k8sutil.DeleteVolumeStatus(r.Client, brokerID, mountPath, r.KafkaCluster, log); err != nil {
			return errors.WrapIfWithDetails(err, "could not delete volume status", "brokerId", brokerID, kafkautils.MountPathAnnotationKey, mountPath)
		}
	}
	return nil
}
