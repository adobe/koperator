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
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	apiutil "github.com/banzaicloud/koperator/api/util"
	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/health"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
)

// healthFixture is a cluster with one ready controller node, which Kafka need not list, so its health depends only on
// the operations and the kept data.
func healthFixture(t *testing.T, state v1beta1.ClusterState, funcs interceptor.Funcs, objects ...client.Object) (client.Client, *v1beta1.KafkaCluster) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, v1beta1.AddToScheme(scheme))
	cluster := &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "ns"},
		Spec: v1beta1.KafkaClusterSpec{KRaftMode: true, Brokers: []v1beta1.Broker{
			{Id: 0, BrokerConfig: &v1beta1.BrokerConfig{Roles: []string{"controller"}}},
		}},
		Status: v1beta1.KafkaClusterStatus{State: state},
	}
	labels := apiutil.LabelsForKafka("kafka")
	labels[v1beta1.BrokerIdLabelKey] = "0"
	objects = append(objects, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "kafka-0", Namespace: "ns", Labels: labels},
		Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	})
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).
		WithObjects(append(objects, cluster)...).WithInterceptorFuncs(funcs).Build()
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(cluster), cluster))
	return c, cluster
}

func pausedOperation(failedAt time.Time) *v1alpha1.CruiseControlOperation {
	finished := metav1.NewTime(failedAt.Truncate(time.Second))
	return &v1alpha1.CruiseControlOperation{
		ObjectMeta: metav1.ObjectMeta{Name: "failing", Namespace: "ns",
			Labels: map[string]string{v1beta1.KafkaCRLabelKey: "kafka", v1alpha1.PauseLabel: v1alpha1.True}},
		Status: v1alpha1.CruiseControlOperationStatus{CurrentTask: &v1alpha1.CruiseControlTask{
			Operation: v1alpha1.OperationRebalance, State: v1beta1.CruiseControlTaskCompletedWithError, Finished: &finished,
		}},
	}
}

var healthRequest = ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "kafka"}}

func healthReconciler(c client.Client, nudge chan event.GenericEvent) *KafkaClusterHealthReconciler {
	return &KafkaClusterHealthReconciler{Client: c, Nudge: nudge,
		Checker: &health.Checker{Client: c, KafkaClientProvider: kafkaclient.NewMockProvider()}}
}

func countStatusUpdates(updates *int) interceptor.Funcs {
	return interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string,
		obj client.Object, opts ...client.SubResourceUpdateOption) error {
		if _, ok := obj.(*v1beta1.KafkaCluster); ok {
			*updates++
		}
		return c.SubResource(subResource).Update(ctx, obj, opts...)
	}}
}

func TestHealthReconcile(t *testing.T) {
	ctx := context.Background()
	updates := 0
	operation := pausedOperation(time.Now().Add(-time.Hour))
	c, cluster := healthFixture(t, v1beta1.KafkaClusterRunning, countStatusUpdates(&updates), operation)
	nudge := make(chan event.GenericEvent, 10)
	r := healthReconciler(c, nudge)
	reconcile := func() {
		result, err := r.Reconcile(ctx, healthRequest)
		require.NoError(t, err)
		require.Equal(t, healthCheckInterval, result.RequeueAfter)
		require.NoError(t, c.Get(ctx, healthRequest.NamespacedName, cluster))
	}

	for range 3 {
		reconcile()
	}
	require.Equal(t, v1beta1.KafkaClusterDegraded, cluster.Status.State)
	require.Equal(t, "failing", cluster.Status.CruiseControlRetryState.OperationRef.Name)
	require.Equal(t, 1, updates, "an unchanged cluster must not be written again")
	firstFailedAt := cluster.Status.CruiseControlRetryState.FirstFailedAt

	// A later failure of the same operation keeps the first time.
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(operation), operation))
	later := metav1.NewTime(time.Now().Truncate(time.Second))
	operation.Status.CurrentTask.Finished = &later
	operation.Status.RetryCount = 1
	require.NoError(t, c.Update(ctx, operation))
	reconcile()
	require.Equal(t, 1, cluster.Status.CruiseControlRetryState.RetryCount)
	require.True(t, firstFailedAt.Equal(cluster.Status.CruiseControlRetryState.FirstFailedAt))
	require.Empty(t, nudge)

	// Healthy again: not Running, which only a reconcile sets.
	require.NoError(t, c.Delete(ctx, operation))
	reconcile()
	require.Equal(t, v1beta1.KafkaClusterReconciling, cluster.Status.State)
	require.Nil(t, cluster.Status.CruiseControlRetryState)
	require.Len(t, nudge, 1)
}

func TestHealthReconcileLeavesARollingUpgradeThatStartedMeanwhile(t *testing.T) {
	ctx := context.Background()
	raced := false
	funcs := interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string,
		obj client.Object, opts ...client.SubResourceUpdateOption) error {
		if !raced {
			raced = true
			// The KafkaCluster reconciler starts a rolling upgrade before the health check writes.
			latest := &v1beta1.KafkaCluster{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(obj), latest); err != nil {
				return err
			}
			latest.Status.State = v1beta1.KafkaClusterRollingUpgrading
			if err := c.Status().Update(ctx, latest); err != nil {
				return err
			}
		}
		return c.SubResource(subResource).Update(ctx, obj, opts...)
	}}
	c, cluster := healthFixture(t, v1beta1.KafkaClusterRunning, funcs, pausedOperation(time.Now()))

	_, err := healthReconciler(c, nil).Reconcile(ctx, healthRequest)
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, healthRequest.NamespacedName, cluster))
	require.Equal(t, v1beta1.KafkaClusterRollingUpgrading, cluster.Status.State)
	require.NotNil(t, cluster.Status.CruiseControlRetryState, "the reason is still recorded")
}

type fixedHealth health.Report

func (f fixedHealth) Evaluate(context.Context, *v1beta1.KafkaCluster) (health.Report, error) {
	return health.Report(f), nil
}

// Every state that a restarted operator can find ends in Running once the cluster is healthy, and a reconcile that
// sets neither Running nor Degraded comes back.
func TestConcludeReconcile(t *testing.T) {
	ctx := logr.NewContext(context.Background(), logr.Discard())
	states := []v1beta1.ClusterState{"", v1beta1.KafkaClusterRunning, v1beta1.KafkaClusterReconciling,
		v1beta1.KafkaClusterRollingUpgrading, v1beta1.KafkaClusterDegraded}
	for _, state := range states {
		t.Run(string(state), func(t *testing.T) {
			updates := 0
			c, cluster := healthFixture(t, state, countStatusUpdates(&updates))
			r := &KafkaClusterReconciler{Client: c, Health: fixedHealth{}}
			for range 3 {
				result, err := r.concludeReconcile(ctx, cluster)
				require.NoError(t, err)
				require.Zero(t, result.RequeueAfter)
			}
			require.Equal(t, v1beta1.KafkaClusterRunning, cluster.Status.State)
			require.LessOrEqual(t, updates, 1)
			require.Equal(t, state == v1beta1.KafkaClusterRollingUpgrading, cluster.Status.RollingUpgrade.LastSuccess != "")

			r.Health = fixedHealth{Starting: true}
			c, cluster = healthFixture(t, state, interceptor.Funcs{})
			r.Client = c
			result, err := r.concludeReconcile(ctx, cluster)
			require.NoError(t, err)
			if cluster.Status.State != v1beta1.KafkaClusterRunning {
				require.Equal(t, reconcilePendingRequeue, result.RequeueAfter)
			}
			require.Empty(t, cluster.Status.RollingUpgrade.LastSuccess, "the last pod is not ready yet")
		})
	}
}

// The end of a reconcile writes the reasons with the state, so that they agree.
func TestConcludeReconcileWritesTheReasons(t *testing.T) {
	ctx := logr.NewContext(context.Background(), logr.Discard())
	c, cluster := healthFixture(t, v1beta1.KafkaClusterReconciling, interceptor.Funcs{})
	found := health.Report{Degraded: &v1beta1.DegradedState{OfflinePartitionCount: 2}}
	r := &KafkaClusterReconciler{Client: c, Health: fixedHealth(found)}

	_, err := r.concludeReconcile(ctx, cluster)
	require.NoError(t, err)
	require.Equal(t, v1beta1.KafkaClusterDegraded, cluster.Status.State)
	require.Equal(t, found.Degraded, cluster.Status.Degraded)

	r.Health = fixedHealth{}
	_, err = r.concludeReconcile(ctx, cluster)
	require.NoError(t, err)
	require.Equal(t, v1beta1.KafkaClusterRunning, cluster.Status.State)
	require.Nil(t, cluster.Status.Degraded)
}

func TestKafkaClusterUpdateAfterRecoveryIsRelevant(t *testing.T) {
	cluster := func(state v1beta1.ClusterState) *v1beta1.KafkaCluster {
		return &v1beta1.KafkaCluster{Status: v1beta1.KafkaClusterStatus{State: state}}
	}
	relevant := func(from, to v1beta1.ClusterState) bool {
		return kafkaClusterUpdateRelevant(logr.Discard(), event.UpdateEvent{ObjectOld: cluster(from), ObjectNew: cluster(to)})
	}
	require.True(t, relevant(v1beta1.KafkaClusterDegraded, v1beta1.KafkaClusterReconciling))
	// The reconciler writes these itself, and must not trigger itself with them.
	require.False(t, relevant(v1beta1.KafkaClusterRunning, v1beta1.KafkaClusterReconciling))
	require.False(t, relevant(v1beta1.KafkaClusterReconciling, v1beta1.KafkaClusterRunning))
	require.False(t, relevant(v1beta1.KafkaClusterReconciling, v1beta1.KafkaClusterDegraded))
}

func TestEventsAreEmittedWhenAProblemStarts(t *testing.T) {
	ctx := context.Background()
	operation := pausedOperation(time.Now())
	c, cluster := healthFixture(t, v1beta1.KafkaClusterRunning, interceptor.Funcs{}, operation)
	recorder := record.NewFakeRecorder(10)
	r := healthReconciler(c, nil)
	r.Recorder = recorder
	for range 3 {
		_, err := r.Reconcile(ctx, healthRequest)
		require.NoError(t, err)
	}
	require.Len(t, recorder.Events, 1)
	require.Equal(t, "Warning "+eventOperationStuck+" "+eventOperationStuckMessage, <-recorder.Events)

	// The problem ends and starts again.
	require.NoError(t, c.Delete(ctx, operation))
	_, err := r.Reconcile(ctx, healthRequest)
	require.NoError(t, err)
	r.events.set(recorder, cluster, eventOperationStuck, eventOperationStuckMessage, "failing")
	require.Len(t, recorder.Events, 1)

	data := []v1beta1.RetainedData{{BrokerID: "1", Reason: "a"}}
	require.True(t, keptMoreData(nil, data))
	require.False(t, keptMoreData(data, []v1beta1.RetainedData{{BrokerID: "1", Reason: "b"}}))
	require.False(t, keptMoreData(data, nil))
}

// Nothing else reconciles when a broker has been ready for long enough.
func TestReconcilesComeBackForARecoveringBroker(t *testing.T) {
	ctx := logr.NewContext(context.Background(), logr.Discard())
	c, cluster := healthFixture(t, v1beta1.KafkaClusterDegraded, interceptor.Funcs{})
	r := &KafkaClusterReconciler{Client: c, Health: fixedHealth{
		Degraded: &v1beta1.DegradedState{BrokersDown: []int32{0}}, RecoversIn: 20 * time.Second}}
	result, err := r.concludeReconcile(ctx, cluster)
	require.NoError(t, err)
	require.Equal(t, 20*time.Second, result.RequeueAfter)

	cluster.Spec.Brokers = []v1beta1.Broker{{Id: 0}}
	require.NoError(t, c.Update(ctx, cluster))
	cluster.Status.Degraded = &v1beta1.DegradedState{BrokersDown: []int32{0}}
	require.NoError(t, c.Status().Update(ctx, cluster))
	labels := apiutil.LabelsForKafka("kafka")
	labels[v1beta1.BrokerIdLabelKey] = "0"
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "kafka-0", Namespace: "ns", Labels: labels},
		Status: corev1.PodStatus{Conditions: []corev1.PodCondition{
			{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}},
	}
	require.NoError(t, client.IgnoreNotFound(c.Delete(ctx, pod.DeepCopy())))
	require.NoError(t, c.Create(ctx, pod))

	health := healthReconciler(c, nil)
	health.Checker.KafkaClientProvider = listsBrokerZero{}
	result, err = health.Reconcile(ctx, healthRequest)
	require.NoError(t, err)
	require.LessOrEqual(t, result.RequeueAfter, 30*time.Second)
	require.Positive(t, result.RequeueAfter)
}

type listsBrokerZero struct{ kafkaclient.KafkaClient }

func (l listsBrokerZero) NewFromCluster(client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
	return l, func() {}, nil
}

func (listsBrokerZero) PartitionHealth() (int, []int32, error) { return 0, []int32{0}, nil }
