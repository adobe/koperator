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

// Package health decides whether a Kafka cluster is healthy. Healthy means that every partition has a leader, Kafka
// answers, every broker is up, no Cruise Control operation keeps failing and no data was kept.
package health

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	apiutil "github.com/banzaicloud/koperator/api/util"
	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
)

const (
	// startingGracePeriod is how long a new pod that is not ready counts as starting rather than down.
	startingGracePeriod = 5 * time.Minute
	// recoveryPeriod is how long the pod of a broker that was down has to be ready before the broker counts as up.
	// A broker that keeps crashing is ready for a few seconds after every start.
	recoveryPeriod = 30 * time.Second
	// stuckRetryCount is how many retries make a failing operation one that likely needs a person.
	stuckRetryCount = 3
	// DefaultRecheckDelay is how long to wait before a Kafka problem is checked again and then reported.
	DefaultRecheckDelay = 3 * time.Second

	kafkaUnreachable = "could not read metadata from Kafka, see the operator log"
)

// Report is what was found.
type Report struct {
	Degraded *v1beta1.DegradedState
	Retry    *v1beta1.CruiseControlRetryState
	// Stuck names an operation that is paused or has failed several times, and so likely needs a person.
	Stuck string
	// Starting is set when a broker is not up yet, but is too new to count as down.
	Starting bool
	// RecoversIn is set when a broker that was down is up again, but not yet for long enough. Check again then.
	RecoversIn time.Duration
}

// Unhealthy tells whether the cluster is degraded. Kept data is read from the cluster, which is its only record.
func (r Report) Unhealthy(cluster *v1beta1.KafkaCluster) bool {
	return r.Degraded != nil || r.Retry != nil || len(cluster.Status.RetainedData) > 0
}

// SetReasons writes what was found into the status. Every writer of the state calls it, so that both agree. Kept data
// is recorded separately.
func (r Report) SetReasons(status *v1beta1.KafkaClusterStatus) {
	retry := r.Retry
	// The operation only holds a limited history, so the time of its first failure is kept.
	if recorded := status.CruiseControlRetryState; retry != nil && recorded != nil && recorded.FirstFailedAt != nil &&
		retry.OperationRef == recorded.OperationRef {
		retry = retry.DeepCopy()
		retry.FirstFailedAt = recorded.FirstFailedAt
	}
	status.Degraded = r.Degraded
	status.CruiseControlRetryState = retry
}

// ObservedState is the state after a check outside a reconcile. It never returns ClusterRunning: only a successful
// reconcile does that. It never changes ClusterRollingUpgrading.
func (r Report) ObservedState(cluster *v1beta1.KafkaCluster) v1beta1.ClusterState {
	current := cluster.Status.State
	switch {
	case current == v1beta1.KafkaClusterRollingUpgrading:
		return current
	case r.Unhealthy(cluster):
		return v1beta1.KafkaClusterDegraded
	case current == v1beta1.KafkaClusterDegraded, current == v1beta1.KafkaClusterRunning && r.Starting:
		return v1beta1.KafkaClusterReconciling
	}
	return current
}

// StateAfterReconcile is the state at the end of a successful reconcile.
func (r Report) StateAfterReconcile(cluster *v1beta1.KafkaCluster) v1beta1.ClusterState {
	switch {
	case r.Unhealthy(cluster):
		return v1beta1.KafkaClusterDegraded
	case !r.Starting:
		return v1beta1.KafkaClusterRunning
	case cluster.Status.State == v1beta1.KafkaClusterRollingUpgrading:
		return v1beta1.KafkaClusterRollingUpgrading
	}
	return v1beta1.KafkaClusterReconciling
}

// Checker evaluates the health of clusters.
type Checker struct {
	Client              client.Client
	KafkaClientProvider kafkaclient.Provider
	// RecheckDelay is the wait before a Kafka problem is checked a second time.
	RecheckDelay time.Duration
	// MinKafkaInterval is how long an answer of Kafka is used again. Zero asks every time.
	MinKafkaInterval time.Duration

	mu    sync.Mutex
	cache map[client.ObjectKey]kafkaAnswer
}

// NewChecker returns a Checker that uses an answer of Kafka again for minKafkaInterval. Zero asks every time.
func NewChecker(c client.Client, provider kafkaclient.Provider, minKafkaInterval time.Duration) *Checker {
	return &Checker{Client: c, KafkaClientProvider: provider,
		RecheckDelay: DefaultRecheckDelay, MinKafkaInterval: minKafkaInterval}
}

type kafkaAnswer struct {
	at         time.Time
	leaderless int
	listed     []int32
	err        error
	// known holds the brokers that the answer covers: those that Kafka listed and those that were ready then. The
	// answer is not used again once another broker is ready, so that this one is not reported as missing.
	known []int32
}

// anyMissing reports whether one of the ids is not in the list.
func anyMissing(ids, list []int32) bool {
	return slices.ContainsFunc(ids, func(id int32) bool { return !slices.Contains(list, id) })
}

// Evaluate checks the cluster. It changes nothing.
func (c *Checker) Evaluate(ctx context.Context, cluster *v1beta1.KafkaCluster) (Report, error) {
	var report Report

	retry, stuck, err := c.retryState(ctx, cluster)
	if err != nil {
		return report, err
	}
	report.Retry, report.Stuck = retry, stuck
	// There is no broker to ask, and the reconcile stops for such a cluster.
	if len(cluster.Spec.Brokers) == 0 {
		report.Degraded = &v1beta1.DegradedState{KafkaError: "spec.brokers is empty"}
		return report, nil
	}

	nodes, err := c.nodes(ctx, cluster)
	if err != nil {
		return report, err
	}
	var ready []int32
	for _, node := range nodes {
		if node.isBroker && node.ready && !node.starting {
			ready = append(ready, node.id)
		}
	}
	answer := c.askKafka(ctx, cluster, ready)
	if ctx.Err() != nil {
		return report, ctx.Err()
	}

	degraded := v1beta1.DegradedState{OfflinePartitionCount: answer.leaderless}
	degraded.BrokersDown, report.Starting, report.RecoversIn = judge(nodes, answer)
	allNew := !slices.ContainsFunc(nodes, func(n node) bool { return !n.starting })
	switch {
	case answer.err == nil:
	case allNew && len(nodes) > 0:
		// Kafka cannot answer while all of its pods are still starting, for example when the cluster is created.
		report.Starting = true
	default:
		degraded.KafkaError = kafkaUnreachable
	}
	if degraded.OfflinePartitionCount > 0 || degraded.KafkaError != "" || len(degraded.BrokersDown) > 0 {
		report.Degraded = &degraded
	}
	return report, nil
}

type node struct {
	id           int32
	isBroker     bool
	isController bool
	ready        bool
	// starting is set for a node whose pod is new, or that never had one. A rolling upgrade also counts a pod that it
	// has just deleted.
	starting bool
	// wasDown is set for a node that the status reports as down.
	wasDown bool
	// recoversIn is how much longer a ready pod has to stay ready for the recoveryPeriod.
	recoversIn time.Duration
}

// judge returns the nodes that are down, sorted, whether one that is not up is still starting, and how much longer a
// node that was down has to stay ready until it counts as up.
func judge(nodes []node, answer kafkaAnswer) (down []int32, starting bool, recoversIn time.Duration) {
	var startingControllers []int32
	controllerDown := false
	for _, node := range nodes {
		listed := answer.err != nil || !node.isBroker || slices.Contains(answer.listed, node.id)
		up := node.ready && listed
		if up && node.wasDown {
			// Without an answer of Kafka it is not known that the broker is back.
			up = answer.err == nil && node.recoversIn <= 0
			if answer.err == nil {
				recoversIn = max(recoversIn, node.recoversIn)
			}
		}
		switch {
		case up:
		case node.starting:
			starting = true
			if node.isController {
				startingControllers = append(startingControllers, node.id)
			}
		default:
			down = append(down, node.id)
			controllerDown = controllerDown || node.isController
		}
	}
	// Together they can be the reason for a lost quorum.
	if controllerDown {
		down = append(down, startingControllers...)
	}
	slices.Sort(down)
	return down, starting, recoversIn
}

// nodes returns the nodes that should be running: the ones of the spec, and the ones that left it and still drain.
func (c *Checker) nodes(ctx context.Context, cluster *v1beta1.KafkaCluster) ([]node, error) {
	var pods corev1.PodList
	if err := c.Client.List(ctx, &pods, client.InNamespace(cluster.Namespace),
		client.MatchingLabels(apiutil.LabelsForKafka(cluster.Name))); err != nil {
		return nil, fmt.Errorf("could not list broker pods: %w", err)
	}
	podsByID := map[string][]*corev1.Pod{}
	for i := range pods.Items {
		id := pods.Items[i].Labels[v1beta1.BrokerIdLabelKey]
		podsByID[id] = append(podsByID[id], &pods.Items[i])
	}

	rolling := cluster.Status.State == v1beta1.KafkaClusterRollingUpgrading
	var nodes []node
	add := func(n node, inSpec bool) {
		key := strconv.Itoa(int(n.id))
		if len(podsByID[key]) == 0 {
			// The image is recorded once the node has had a pod. In a rolling upgrade, the new pod may not be visible yet.
			n.starting = cluster.Status.BrokersState[key].Image == "" || (rolling && inSpec)
		}
		for _, pod := range podsByID[key] {
			if since, ready := readySince(pod); ready {
				n.ready, n.recoversIn = true, recoveryPeriod-time.Since(since)
			} else if isStarting(pod) || (rolling && inSpec && isStopping(pod)) {
				n.starting = true
			}
		}
		// A ready pod that is new can be missing in Kafka for a moment.
		if n.ready && slices.ContainsFunc(podsByID[key], isStarting) {
			n.starting = true
		}
		nodes = append(nodes, n)
	}

	inSpec := map[string]bool{}
	for i := range cluster.Spec.Brokers {
		broker := &cluster.Spec.Brokers[i]
		inSpec[strconv.Itoa(int(broker.Id))] = true
		config, err := broker.GetBrokerConfig(cluster.Spec)
		if err != nil {
			return nil, fmt.Errorf("could not get the config of broker %d: %w", broker.Id, err)
		}
		n := node{id: broker.Id, isBroker: true}
		// Every node is a broker in ZooKeeper mode, where the roles are not set.
		if cluster.Spec.KRaftMode {
			n.isBroker = config != nil && config.IsBrokerNode()
			n.isController = config != nil && config.IsControllerNode()
		}
		add(n, true)
	}
	for key, state := range cluster.Status.BrokersState {
		ccState := state.GracefulActionState.CruiseControlState
		if inSpec[key] || !ccState.IsDownscale() || ccState == v1beta1.GracefulDownscaleSucceeded {
			continue
		}
		id, err := strconv.ParseInt(key, 10, 32)
		if err != nil {
			continue
		}
		add(node{id: int32(id)}, false)
	}
	// A broker that was down stays down until it has recovered, however new its pod is. A rolling upgrade restarts
	// healthy brokers, and must not wait for this.
	if was := cluster.Status.Degraded; was != nil && !rolling {
		for i := range nodes {
			if slices.Contains(was.BrokersDown, nodes[i].id) {
				nodes[i].wasDown, nodes[i].starting = true, false
			}
		}
	}
	return nodes, nil
}

// readySince returns since when the pod is ready, and whether it is.
func readySince(pod *corev1.Pod) (time.Time, bool) {
	i := slices.IndexFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
	if pod.DeletionTimestamp != nil || i < 0 {
		return time.Time{}, false
	}
	return pod.Status.Conditions[i].LastTransitionTime.Time, true
}

// isStarting reports whether the pod is new and none of its containers has failed.
func isStarting(pod *corev1.Pod) bool {
	if pod.DeletionTimestamp != nil || pod.Status.Phase == corev1.PodFailed ||
		time.Since(pod.CreationTimestamp.Time) > startingGracePeriod {
		return false
	}
	return !slices.ContainsFunc(slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses),
		func(s corev1.ContainerStatus) bool {
			return s.RestartCount > 0 || (s.State.Terminated != nil && s.State.Terminated.ExitCode != 0)
		})
}

// isStopping reports whether the pod is being deleted and still has time to stop.
func isStopping(pod *corev1.Pod) bool {
	return pod.DeletionTimestamp != nil && time.Now().Before(pod.DeletionTimestamp.Time)
}

// askKafka reports a problem only if a second look a moment later still shows one, as leader elections and
// reconnects are short. ready lists the brokers that Kafka is expected to list.
func (c *Checker) askKafka(ctx context.Context, cluster *v1beta1.KafkaCluster, ready []int32) kafkaAnswer {
	key := client.ObjectKeyFromObject(cluster)
	c.mu.Lock()
	cached, found := c.cache[key]
	c.mu.Unlock()
	// A broker that became ready since the answer gets a new question.
	if found && time.Since(cached.at) < c.MinKafkaInterval && (cached.err != nil || !anyMissing(ready, cached.known)) {
		return cached
	}

	answer := c.queryKafka(cluster)
	if answer.err != nil || answer.leaderless > 0 || anyMissing(ready, answer.listed) {
		select {
		case <-ctx.Done():
			return answer
		case <-time.After(c.RecheckDelay):
		}
		second := c.queryKafka(cluster)
		switch {
		case second.err != nil:
		case answer.err != nil:
			answer = second
		default:
			// A problem counts only if both answers show it.
			answer.leaderless = min(answer.leaderless, second.leaderless)
			for _, id := range second.listed {
				if !slices.Contains(answer.listed, id) {
					answer.listed = append(answer.listed, id)
				}
			}
		}
	}
	if answer.err != nil {
		logr.FromContextOrDiscard(ctx).Info("could not read metadata from Kafka", "error", answer.err.Error())
	}

	answer.at, answer.known = time.Now(), slices.Concat(answer.listed, ready)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cache == nil {
		c.cache = map[client.ObjectKey]kafkaAnswer{}
	}
	c.cache[key] = answer
	return answer
}

func (c *Checker) queryKafka(cluster *v1beta1.KafkaCluster) kafkaAnswer {
	kafkaClient, closeClient, err := c.KafkaClientProvider.NewFromCluster(c.Client, cluster)
	if err != nil {
		return kafkaAnswer{err: err}
	}
	defer closeClient()
	leaderless, listed, err := kafkaClient.PartitionHealth()
	return kafkaAnswer{leaderless: leaderless, listed: listed, err: err}
}

// retryState returns the oldest failed operation of the cluster that is retrying or paused. Operations with the
// errorPolicy ignore are finished once they fail.
func (c *Checker) retryState(ctx context.Context, cluster *v1beta1.KafkaCluster) (oldest *v1beta1.CruiseControlRetryState, stuck string, err error) {
	// Every operation with the label of the cluster counts for its health, whoever created it.
	var operations v1alpha1.CruiseControlOperationList
	if err := c.Client.List(ctx, &operations, client.InNamespace(cluster.Namespace),
		client.MatchingLabels{v1beta1.KafkaCRLabelKey: cluster.Name}); err != nil {
		return nil, "", fmt.Errorf("could not list CruiseControlOperations: %w", err)
	}

	for i := range operations.Items {
		operation := &operations.Items[i]
		if operation.CurrentTaskOperation() == v1alpha1.OperationStatus {
			// A question for the state of Cruise Control. If it fails, the next one is a new operation.
			continue
		}
		failed := operation.CurrentTaskState() == v1beta1.CruiseControlTaskCompletedWithError || operation.Status.RetryCount > 0
		if operation.CurrentTask() == nil || !failed || operation.IsFinished() || operation.DeletionTimestamp != nil {
			continue
		}
		if operation.IsPaused() || operation.Status.RetryCount >= stuckRetryCount {
			stuck = max(stuck, operation.Name)
		}
		state := &v1beta1.CruiseControlRetryState{
			Operation:  string(operation.CurrentTaskOperation()),
			RetryCount: operation.Status.RetryCount,
		}
		state.OperationRef.Name = operation.Name
		tasks := append(slices.Clone(operation.Status.FailedTasks), *operation.CurrentTask())
		for _, task := range tasks {
			if task.State != v1beta1.CruiseControlTaskCompletedWithError {
				continue
			}
			if state.FirstFailedAt == nil {
				state.FirstFailedAt = task.Finished
			}
			if task.ErrorMessage != "" {
				state.LastError = task.ErrorMessage
			}
		}
		if oldest == nil || failedBefore(state, oldest) {
			oldest = state
		}
	}
	return oldest, stuck, nil
}

func failedBefore(a, b *v1beta1.CruiseControlRetryState) bool {
	switch {
	case a.FirstFailedAt == nil || b.FirstFailedAt == nil:
		return a.FirstFailedAt != nil
	case a.FirstFailedAt.Equal(b.FirstFailedAt):
		return a.OperationRef.Name < b.OperationRef.Name
	}
	return a.FirstFailedAt.Before(b.FirstFailedAt)
}
