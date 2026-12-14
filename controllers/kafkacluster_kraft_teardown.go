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

package controllers

import (
	"context"
	"slices"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

const (
	brokerShutdownPollInterval = 3 * time.Second
	brokerShutdownAllowance    = 30 * time.Second
)

func (r *KafkaClusterReconciler) reconcileBrokerFirstTeardown(ctx context.Context, cluster *v1beta1.KafkaCluster, now time.Time) (time.Duration, error) {
	log := logr.FromContextOrDiscard(ctx)
	switch {
	case slices.Contains(cluster.Finalizers, metav1.FinalizerDeleteDependents):
		log.Info("Broker-first shutdown unavailable: foreground deletion")
		return 0, nil
	case slices.Contains(cluster.Finalizers, metav1.FinalizerOrphanDependents):
		log.Info("Broker-first shutdown unavailable: orphan deletion")
		return 0, nil
	}
	ns := &corev1.Namespace{}
	if err := r.DirectClient.Get(ctx, client.ObjectKey{Name: cluster.Namespace}, ns); err != nil {
		switch {
		case apierrors.IsNotFound(err):
			log.Info("Broker-first shutdown unavailable: Namespace no longer exists", "namespace", cluster.Namespace)
			return 0, nil
		case apierrors.IsForbidden(err):
			log.Info("Broker-first shutdown unavailable: cannot read Namespace", "namespace", cluster.Namespace)
			return 0, nil
		default:
			return 0, err
		}
	}
	if !ns.DeletionTimestamp.IsZero() || ns.Status.Phase == corev1.NamespaceTerminating {
		log.Info("Broker-first shutdown unavailable: Namespace is terminating", "namespace", cluster.Namespace)
		return 0, nil
	}

	roles, err := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
		Key: v1beta1.ProcessRolesKey, Operator: metav1.LabelSelectorOpIn,
		Values: []string{v1beta1.BrokerNodeProcessRole, v1beta1.ControllerNodeProcessRole},
	}}})
	if err != nil {
		return 0, err
	}
	var pods corev1.PodList
	if err := r.DirectClient.List(ctx, &pods, client.InNamespace(cluster.Namespace), client.MatchingLabelsSelector{Selector: roles}); err != nil {
		return 0, err
	}
	var brokers []*corev1.Pod
	hasController := false
	for i := range pods.Items {
		pod := &pods.Items[i]
		owner := metav1.GetControllerOf(pod)
		if owner == nil || owner.Kind != "KafkaCluster" || cluster.UID == "" || owner.UID != cluster.UID {
			continue
		}
		switch pod.Labels[v1beta1.ProcessRolesKey] {
		case v1beta1.ControllerNodeProcessRole:
			hasController = true
		case v1beta1.BrokerNodeProcessRole:
			brokers = append(brokers, pod)
		}
	}
	if !hasController || len(brokers) == 0 {
		log.V(1).Info("Skipping broker-first shutdown: split-role Pods not present",
			"hasControllerOnlyPod", hasController, "brokerOnlyPods", len(brokers))
		return 0, nil
	}

	return r.shutdownBrokerPods(ctx, log, cluster, brokers, now)
}

func (r *KafkaClusterReconciler) shutdownBrokerPods(
	ctx context.Context, log logr.Logger, cluster *v1beta1.KafkaCluster, brokers []*corev1.Pod, now time.Time,
) (time.Duration, error) {
	var wait time.Duration
	for _, pod := range brokers {
		podLog := log.WithValues("clusterUID", cluster.UID, "pod", pod.Name, "podUID", pod.UID, "node", pod.Spec.NodeName)
		remaining := brokerShutdownPollInterval
		switch {
		case pod.DeletionTimestamp.IsZero():
			if err := r.Delete(ctx, pod, client.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion}); err == nil {
				podLog.Info("Requested broker Pod shutdown")
			} else if !apierrors.IsNotFound(err) {
				return 0, err
			}
		case kafkaExited(pod):
			continue
		default:
			// The API timestamp already includes the effective grace period.
			deadline := pod.DeletionTimestamp.Add(brokerShutdownAllowance)
			if !now.Before(deadline) {
				podLog.Info("BrokerShutdownWaitExpired", "deadline", deadline, "phase", pod.Status.Phase)
				continue
			}
			podLog.V(1).Info("Waiting for broker Pod to exit", "deadline", deadline, "phase", pod.Status.Phase)
			remaining = min(remaining, deadline.Sub(now))
		}
		if wait == 0 || remaining < wait {
			wait = remaining
		}
	}
	return wait, nil
}

func kafkaExited(pod *corev1.Pod) bool {
	if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
		return false
	}
	return slices.ContainsFunc(pod.Status.ContainerStatuses, func(status corev1.ContainerStatus) bool {
		return status.Name == "kafka" && status.State.Terminated != nil
	})
}
