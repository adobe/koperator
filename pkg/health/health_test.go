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

package health

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apiutil "github.com/banzaicloud/koperator/api/util"
	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
)

type answer struct {
	leaderless int
	listed     []int32
	err        error
}

// scriptedKafka gives one answer after the other, and repeats the last one.
type scriptedKafka struct {
	kafkaclient.KafkaClient
	answers []answer
	asked   int
	closed  int
}

func (k *scriptedKafka) NewFromCluster(client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
	return k, func() { k.closed++ }, nil
}

func (k *scriptedKafka) PartitionHealth() (int, []int32, error) {
	a := k.answers[min(k.asked, len(k.answers)-1)]
	k.asked++
	return a.leaderless, a.listed, a.err
}

var allListed = answer{listed: []int32{0, 1}}

func testCluster() *v1beta1.KafkaCluster {
	roles := func() *v1beta1.BrokerConfig { return &v1beta1.BrokerConfig{Roles: []string{"broker"}} }
	return &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "ns"},
		Spec:       v1beta1.KafkaClusterSpec{Brokers: []v1beta1.Broker{{Id: 0, BrokerConfig: roles()}, {Id: 1, BrokerConfig: roles()}}},
		Status: v1beta1.KafkaClusterStatus{
			State:        v1beta1.KafkaClusterRunning,
			BrokersState: map[string]v1beta1.BrokerState{"0": {Image: "kafka"}, "1": {Image: "kafka"}},
		},
	}
}

type podOption func(*corev1.Pod)

func young(p *corev1.Pod)    { p.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Minute)) }
func notReady(p *corev1.Pod) { p.Status.Conditions = nil }
func restarted(p *corev1.Pod) {
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{RestartCount: 1}}
}

func stopping(end time.Duration) podOption {
	return func(p *corev1.Pod) {
		at := metav1.NewTime(time.Now().Add(end))
		p.DeletionTimestamp, p.Finalizers = &at, []string{"test/kept"}
	}
}

func brokerPod(id string, options ...podOption) *corev1.Pod {
	labels := apiutil.LabelsForKafka("kafka")
	labels[v1beta1.BrokerIdLabelKey] = id
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "kafka-" + id, Namespace: "ns", Labels: labels,
			CreationTimestamp: metav1.NewTime(time.Now().Add(-time.Hour))},
		Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	for _, o := range options {
		o(pod)
	}
	return pod
}

func operation(name string, failedAt time.Time, mutate func(*v1alpha1.CruiseControlOperation)) *v1alpha1.CruiseControlOperation {
	finished := metav1.NewTime(failedAt.Truncate(time.Second))
	o := &v1alpha1.CruiseControlOperation{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", Labels: map[string]string{v1beta1.KafkaCRLabelKey: "kafka"}},
		Spec:       v1alpha1.CruiseControlOperationSpec{ErrorPolicy: v1alpha1.ErrorPolicyRetry},
		Status: v1alpha1.CruiseControlOperationStatus{CurrentTask: &v1alpha1.CruiseControlTask{
			Operation: v1alpha1.OperationRebalance, State: v1beta1.CruiseControlTaskCompletedWithError,
			Finished: &finished, ErrorMessage: "boom " + name,
		}},
	}
	if mutate != nil {
		mutate(o)
	}
	return o
}

func checker(t *testing.T, kafka *scriptedKafka, objects ...client.Object) *Checker {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, v1beta1.AddToScheme(scheme))
	return &Checker{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(), KafkaClientProvider: kafka}
}

func TestEvaluate(t *testing.T) {
	t.Parallel()
	healthy := func() []client.Object { return []client.Object{brokerPod("0"), brokerPod("1")} }
	down := errors.New("connection refused")

	type testCase struct {
		name     string
		cluster  func(*v1beta1.KafkaCluster)
		pods     []client.Object
		answers  []answer
		degraded *v1beta1.DegradedState
		starting bool
	}
	testCases := []testCase{
		{name: "healthy", pods: healthy()},
		{name: "leaderless partitions", pods: healthy(), answers: []answer{{leaderless: 3, listed: []int32{0, 1}}},
			degraded: &v1beta1.DegradedState{OfflinePartitionCount: 3}},
		{name: "leader election that ends", pods: healthy(), answers: []answer{{leaderless: 3, listed: []int32{0, 1}}, allListed}},
		{name: "Kafka unreachable", pods: healthy(), answers: []answer{{err: down}},
			degraded: &v1beta1.DegradedState{KafkaError: kafkaUnreachable}},
		{name: "Kafka unreachable once", pods: healthy(), answers: []answer{{err: down}, allListed}},
		{name: "pod not ready", pods: []client.Object{brokerPod("0"), brokerPod("1", notReady)},
			degraded: &v1beta1.DegradedState{BrokersDown: []int32{1}}},
		{name: "no pod", pods: []client.Object{brokerPod("0")}, degraded: &v1beta1.DegradedState{BrokersDown: []int32{1}}},
		{name: "not listed by Kafka", pods: healthy(), answers: []answer{{listed: []int32{0}}},
			degraded: &v1beta1.DegradedState{BrokersDown: []int32{1}}},
		{name: "a controller is not listed", pods: healthy(), answers: []answer{{listed: []int32{0}}},
			cluster: func(c *v1beta1.KafkaCluster) {
				c.Spec.KRaftMode = true
				c.Spec.Brokers[1].BrokerConfig.Roles = []string{"controller"}
			}},
		{name: "ZooKeeper broker not listed", pods: healthy(), answers: []answer{{listed: []int32{0}}},
			cluster:  func(c *v1beta1.KafkaCluster) { c.Spec.Brokers[1].BrokerConfig = nil },
			degraded: &v1beta1.DegradedState{BrokersDown: []int32{1}}},
		{name: "KRaft node without any config", pods: healthy(),
			cluster: func(c *v1beta1.KafkaCluster) {
				c.Spec.KRaftMode = true
				c.Spec.Brokers[1].BrokerConfig = nil
			}},
		{name: "new pod", pods: []client.Object{brokerPod("0"), brokerPod("1", young, notReady)}, starting: true},
		{name: "new pod that restarted", pods: []client.Object{brokerPod("0"), brokerPod("1", young, notReady, restarted)},
			degraded: &v1beta1.DegradedState{BrokersDown: []int32{1}}},
		{name: "broker that never had a pod", pods: []client.Object{brokerPod("0")}, answers: []answer{{listed: []int32{0}}},
			cluster: func(c *v1beta1.KafkaCluster) { delete(c.Status.BrokersState, "1") }, starting: true},
		{name: "cluster being created", pods: []client.Object{brokerPod("0", young, notReady), brokerPod("1", young, notReady)},
			answers: []answer{{err: down}}, starting: true},
		{name: "draining broker without a pod", pods: healthy(),
			cluster: func(c *v1beta1.KafkaCluster) {
				c.Status.BrokersState["2"] = v1beta1.BrokerState{Image: "kafka",
					GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleRunning}}
			},
			degraded: &v1beta1.DegradedState{BrokersDown: []int32{2}}},
		{name: "removed broker without a pod", pods: healthy(),
			cluster: func(c *v1beta1.KafkaCluster) {
				c.Status.BrokersState["2"] = v1beta1.BrokerState{Image: "kafka",
					GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleSucceeded}}
			}},
	}
	rolling := func(c *v1beta1.KafkaCluster) { c.Status.State = v1beta1.KafkaClusterRollingUpgrading }
	testCases = append(testCases, []testCase{
		{name: "rolling upgrade: pod that stops", cluster: rolling, starting: true,
			pods: []client.Object{brokerPod("0"), brokerPod("1", stopping(time.Minute))}},
		{name: "rolling upgrade: new pod not visible yet", cluster: rolling, starting: true, pods: []client.Object{brokerPod("0")}},
		{name: "rolling upgrade: pod that does not stop in time", cluster: rolling,
			pods:     []client.Object{brokerPod("0"), brokerPod("1", stopping(-time.Minute))},
			degraded: &v1beta1.DegradedState{BrokersDown: []int32{1}}},
		{name: "rolling upgrade: pod that crashes", cluster: rolling,
			pods:     []client.Object{brokerPod("0"), brokerPod("1", young, notReady, restarted)},
			degraded: &v1beta1.DegradedState{BrokersDown: []int32{1}}},
		{name: "rolling upgrade: draining broker without a pod", pods: healthy(),
			cluster: func(c *v1beta1.KafkaCluster) {
				rolling(c)
				c.Status.BrokersState["2"] = v1beta1.BrokerState{Image: "kafka",
					GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleRunning}}
			},
			degraded: &v1beta1.DegradedState{BrokersDown: []int32{2}}},
		{name: "pod that stops", pods: []client.Object{brokerPod("0"), brokerPod("1", stopping(time.Minute))},
			degraded: &v1beta1.DegradedState{BrokersDown: []int32{1}}},
		{name: "one controller down and one starting", starting: true, answers: []answer{{err: down}},
			pods: []client.Object{brokerPod("0", notReady), brokerPod("1", young, notReady), brokerPod("2", young, notReady)},
			cluster: func(c *v1beta1.KafkaCluster) {
				c.Spec.KRaftMode = true
				c.Spec.Brokers[0].BrokerConfig.Roles = []string{"controller"}
				c.Spec.Brokers[1].BrokerConfig.Roles = []string{"controller"}
				c.Spec.Brokers = append(c.Spec.Brokers, v1beta1.Broker{Id: 2, BrokerConfig: &v1beta1.BrokerConfig{Roles: []string{"broker"}}})
			},
			degraded: &v1beta1.DegradedState{BrokersDown: []int32{0, 1}, KafkaError: kafkaUnreachable}},
	}...)
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cluster := testCluster()
			if tc.cluster != nil {
				tc.cluster(cluster)
			}
			kafka := &scriptedKafka{answers: tc.answers}
			if kafka.answers == nil {
				kafka.answers = []answer{allListed}
			}
			report, err := checker(t, kafka, tc.pods...).Evaluate(context.Background(), cluster)
			require.NoError(t, err)
			require.Equal(t, tc.degraded, report.Degraded)
			require.Equal(t, tc.starting, report.Starting)
			require.Nil(t, report.Retry)
			require.Equal(t, kafka.asked, kafka.closed)
		})
	}
}

func TestEvaluateReportsTheOldestFailingOperation(t *testing.T) {
	t.Parallel()
	now := time.Now()
	objects := []client.Object{
		brokerPod("0"), brokerPod("1"),
		operation("newer", now.Add(-time.Minute), nil),
		operation("paused-oldest", now.Add(-time.Hour), func(o *v1alpha1.CruiseControlOperation) {
			o.Labels[v1alpha1.PauseLabel] = v1alpha1.True
		}),
		operation("ignored", now.Add(-2*time.Hour), func(o *v1alpha1.CruiseControlOperation) {
			o.Spec.ErrorPolicy = v1alpha1.ErrorPolicyIgnore
		}),
		operation("completed", now.Add(-3*time.Hour), func(o *v1alpha1.CruiseControlOperation) {
			o.Status.RetryCount = 2
			o.Status.CurrentTask.State = v1beta1.CruiseControlTaskCompleted
		}),
	}
	c := checker(t, &scriptedKafka{answers: []answer{allListed}}, objects...)

	report, err := c.Evaluate(context.Background(), testCluster())
	require.NoError(t, err)
	require.NotNil(t, report.Retry)
	require.Equal(t, "paused-oldest", report.Retry.OperationRef.Name)
	require.Equal(t, "boom paused-oldest", report.Retry.LastError)
	require.Equal(t, "rebalance", report.Retry.Operation)
	require.Equal(t, "paused-oldest", report.Stuck)
	require.True(t, report.Unhealthy(testCluster()))
}

func TestEvaluateUsesARecentKafkaAnswerAgain(t *testing.T) {
	t.Parallel()
	kafka := &scriptedKafka{answers: []answer{allListed}}
	c := checker(t, kafka, brokerPod("0"), brokerPod("1"))
	c.MinKafkaInterval = time.Hour
	for range 5 {
		_, err := c.Evaluate(context.Background(), testCluster())
		require.NoError(t, err)
	}
	require.Equal(t, 1, kafka.asked)
}

func TestStates(t *testing.T) {
	t.Parallel()
	var (
		healthy  = Report{}
		starting = Report{Starting: true}
		degraded = Report{Degraded: &v1beta1.DegradedState{OfflinePartitionCount: 1}}
	)
	const (
		running     = v1beta1.KafkaClusterRunning
		reconciling = v1beta1.KafkaClusterReconciling
		rolling     = v1beta1.KafkaClusterRollingUpgrading
		bad         = v1beta1.KafkaClusterDegraded
	)
	testCases := []struct {
		report                  Report
		current                 v1beta1.ClusterState
		observed, afterwardsSet v1beta1.ClusterState
	}{
		{healthy, running, running, running},
		{healthy, reconciling, reconciling, running},
		{healthy, rolling, rolling, running},
		{healthy, bad, reconciling, running},
		{starting, running, reconciling, reconciling},
		{starting, reconciling, reconciling, reconciling},
		{starting, rolling, rolling, rolling},
		{starting, bad, reconciling, reconciling},
		{degraded, running, bad, bad},
		{degraded, reconciling, bad, bad},
		{degraded, rolling, rolling, bad},
		{degraded, bad, bad, bad},
	}
	for _, tc := range testCases {
		cluster := &v1beta1.KafkaCluster{Status: v1beta1.KafkaClusterStatus{State: tc.current}}
		require.Equal(t, tc.observed, tc.report.ObservedState(cluster), "observed: %+v from %s", tc.report, tc.current)
		require.Equal(t, tc.afterwardsSet, tc.report.StateAfterReconcile(cluster), "after reconcile: %+v from %s", tc.report, tc.current)
	}

	kept := &v1beta1.KafkaCluster{Status: v1beta1.KafkaClusterStatus{State: running,
		RetainedData: []v1beta1.RetainedData{{BrokerID: "1", Reason: "has replicas"}}}}
	require.Equal(t, bad, healthy.ObservedState(kept))
	require.Equal(t, bad, healthy.StateAfterReconcile(kept))
}

func TestEvaluateSkipsOperationsThatAreNotRetried(t *testing.T) {
	t.Parallel()
	c := checker(t, &scriptedKafka{answers: []answer{allListed}}, brokerPod("0"), brokerPod("1"),
		operation("status", time.Now(), func(o *v1alpha1.CruiseControlOperation) {
			o.Status.CurrentTask.Operation = v1alpha1.OperationStatus
		}),
		operation("no-task", time.Now(), func(o *v1alpha1.CruiseControlOperation) {
			o.Status.CurrentTask = nil
			o.Status.RetryCount = 1
		}))
	report, err := c.Evaluate(context.Background(), testCluster())
	require.NoError(t, err)
	require.Nil(t, report.Retry)
}

func TestEvaluateDoesNotAskKafkaForAnEmptyBrokerList(t *testing.T) {
	t.Parallel()
	cluster := testCluster()
	cluster.Spec.Brokers = nil
	kafka := &scriptedKafka{answers: []answer{allListed}}
	report, err := checker(t, kafka).Evaluate(context.Background(), cluster)
	require.NoError(t, err)
	require.Equal(t, &v1beta1.DegradedState{KafkaError: "spec.brokers is empty"}, report.Degraded)
	require.Zero(t, kafka.asked)
}

// A broker that has just restarted can answer with brokers missing, so a ready broker is down only if a second
// answer does not list it either.
func TestEvaluateChecksAMissingReadyBrokerAgain(t *testing.T) {
	t.Parallel()
	missing := answer{listed: []int32{0}}

	for name, tc := range map[string]struct {
		answers   []answer
		pod       podOption
		wantDown  []int32
		wantAsked int
	}{
		"listed by the second answer": {answers: []answer{missing, allListed}, wantAsked: 2},
		"listed by neither":           {answers: []answer{missing}, wantDown: []int32{1}, wantAsked: 2},
		"second answer fails":         {answers: []answer{missing, {err: errors.New("gone")}}, wantDown: []int32{1}, wantAsked: 2},
		"a broker that is not ready":  {answers: []answer{missing}, pod: notReady, wantDown: []int32{1}, wantAsked: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var options []podOption
			if tc.pod != nil {
				options = append(options, tc.pod)
			}
			kafka := &scriptedKafka{answers: tc.answers}
			report, err := checker(t, kafka, brokerPod("0"), brokerPod("1", options...)).Evaluate(context.Background(), testCluster())
			require.NoError(t, err)
			require.Equal(t, tc.wantAsked, kafka.asked)
			if tc.wantDown == nil {
				require.Nil(t, report.Degraded)
				return
			}
			require.Equal(t, tc.wantDown, report.Degraded.BrokersDown)
		})
	}
}

func TestEvaluateAsksAgainForABrokerThatBecameReady(t *testing.T) {
	t.Parallel()
	kafka := &scriptedKafka{answers: []answer{{listed: []int32{0}}, allListed}}
	c := checker(t, kafka, brokerPod("0"), brokerPod("1", notReady))
	c.MinKafkaInterval = time.Hour
	_, err := c.Evaluate(context.Background(), testCluster())
	require.NoError(t, err)
	require.Equal(t, 1, kafka.asked)

	require.NoError(t, c.Client.Status().Update(context.Background(), brokerPod("1")))
	report, err := c.Evaluate(context.Background(), testCluster())
	require.NoError(t, err)
	require.Nil(t, report.Degraded)
	require.Equal(t, 2, kafka.asked)
}

func readyFor(d time.Duration) podOption {
	return func(p *corev1.Pod) {
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue,
			LastTransitionTime: metav1.NewTime(time.Now().Add(-d))}}
	}
}

// A broker that keeps crashing gets a new pod again and again, which is ready for a moment.
func TestEvaluateKeepsABrokerDownUntilItHasRecovered(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cluster := testCluster()
	c := checker(t, &scriptedKafka{answers: []answer{allListed}}, brokerPod("0"), brokerPod("1"))
	// step replaces the pod of broker 1, evaluates and records the result in the status.
	step := func(options ...podOption) Report {
		t.Helper()
		require.NoError(t, c.Client.Delete(ctx, brokerPod("1")))
		require.NoError(t, c.Client.Create(ctx, brokerPod("1", options...)))
		report, err := c.Evaluate(ctx, cluster)
		require.NoError(t, err)
		cluster.Status.State = report.ObservedState(cluster)
		report.SetReasons(&cluster.Status)
		return report
	}
	down := func(report Report) {
		t.Helper()
		require.NotNil(t, report.Degraded)
		require.Equal(t, []int32{1}, report.Degraded.BrokersDown)
		require.False(t, report.Starting)
		require.Equal(t, v1beta1.KafkaClusterDegraded, cluster.Status.State)
	}

	down(step(restarted, notReady))
	for range 3 {
		down(step(young, notReady)) // the new pod starts
		report := step(young, readyFor(2*time.Second))
		down(report)
		require.InDelta(t, 28*time.Second, report.RecoversIn, float64(2*time.Second))
		down(step(restarted, notReady))
	}
	report := step(young, readyFor(recoveryPeriod))
	require.Nil(t, report.Degraded)
	require.Zero(t, report.RecoversIn)
	require.Equal(t, v1beta1.KafkaClusterReconciling, cluster.Status.State)
}

func TestEvaluateDoesNotHoldABrokerDown(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		state v1beta1.ClusterState
		down  []int32
		pod   []podOption
	}{
		"in a rolling upgrade, when ready":    {state: v1beta1.KafkaClusterRollingUpgrading, down: []int32{1}, pod: []podOption{readyFor(0)}},
		"in a rolling upgrade, when starting": {state: v1beta1.KafkaClusterRollingUpgrading, down: []int32{1}, pod: []podOption{young, notReady}},
		"when it was not down":                {state: v1beta1.KafkaClusterRunning, pod: []podOption{readyFor(0)}},
		"when it is new":                      {state: v1beta1.KafkaClusterReconciling, pod: []podOption{young, notReady}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cluster := testCluster()
			cluster.Status.State = tc.state
			cluster.Status.Degraded = &v1beta1.DegradedState{BrokersDown: tc.down}
			report, err := checker(t, &scriptedKafka{answers: []answer{allListed}}, brokerPod("0"), brokerPod("1", tc.pod...)).
				Evaluate(context.Background(), cluster)
			require.NoError(t, err)
			require.Nil(t, report.Degraded)
			require.Zero(t, report.RecoversIn)
		})
	}
}
