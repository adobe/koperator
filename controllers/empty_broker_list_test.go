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
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	apiutil "github.com/banzaicloud/koperator/api/util"
	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
)

// emptyFixture is a cluster whose broker list is empty, with what an earlier broker left behind.
func emptyFixture(t *testing.T, cluster *v1beta1.KafkaCluster) (*KafkaClusterReconciler, *record.FakeRecorder, *int) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, v1beta1.AddToScheme(scheme))
	meta := metav1.ObjectMeta{Name: "kafka-1", Namespace: "ns", Labels: apiutil.LabelsForKafka("kafka")}
	changes := 0
	count := func(obj client.Object) {
		if _, ok := obj.(*v1beta1.KafkaCluster); !ok {
			changes++
		}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1beta1.KafkaCluster{}).WithObjects(
		cluster, &corev1.Pod{ObjectMeta: *meta.DeepCopy()}, &corev1.PersistentVolumeClaim{ObjectMeta: *meta.DeepCopy()},
		&corev1.Service{ObjectMeta: *meta.DeepCopy()}, &corev1.ConfigMap{ObjectMeta: *meta.DeepCopy()},
	).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			count(obj)
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			count(obj)
			return c.Update(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			count(obj)
			return c.Delete(ctx, obj, opts...)
		},
	}).Build()
	recorder := record.NewFakeRecorder(10)
	return &KafkaClusterReconciler{Client: c, DirectClient: c, Namespaces: []string{"ns"},
		KafkaClientProvider: kafkaclient.NewMockProvider(), Recorder: recorder}, recorder, &changes
}

func emptyCluster(status v1beta1.KafkaClusterStatus) *v1beta1.KafkaCluster {
	return &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "ns"},
		Spec:       v1beta1.KafkaClusterSpec{Brokers: []v1beta1.Broker{}},
		Status:     status,
	}
}

func TestEmptyBrokerListStopsTheReconcile(t *testing.T) {
	ctx := logr.NewContext(context.Background(), logr.Discard())
	for name, status := range map[string]v1beta1.KafkaClusterStatus{
		"new cluster": {},
		"existing cluster": {State: v1beta1.KafkaClusterRunning, BrokersState: map[string]v1beta1.BrokerState{
			"1": {GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleSucceeded}},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r, recorder, changes := emptyFixture(t, emptyCluster(status))
			for range 3 {
				result, err := r.Reconcile(ctx, healthRequest)
				require.NoError(t, err)
				require.Equal(t, ctrl.Result{}, result)
			}
			require.Zero(t, *changes, "nothing may be changed or deleted")
			require.Len(t, recorder.Events, 1)
			require.Equal(t, "Warning "+eventEmptyBrokerList+" "+eventEmptyBrokerListMessage, <-recorder.Events)

			cluster := &v1beta1.KafkaCluster{}
			require.NoError(t, r.Get(ctx, healthRequest.NamespacedName, cluster))
			require.Equal(t, status.State, cluster.Status.State, "the health check reports the state")

			// With brokers again, the reconcile runs.
			cluster.Spec.Brokers = []v1beta1.Broker{{Id: 1, BrokerConfig: &v1beta1.BrokerConfig{}}}
			require.NoError(t, r.Update(ctx, cluster))
			_, _ = r.Reconcile(ctx, healthRequest)
			require.NoError(t, r.Get(ctx, healthRequest.NamespacedName, cluster))
			require.Equal(t, v1beta1.KafkaClusterReconciling, cluster.Status.State)
		})
	}
}

func TestIgnoredJVMOptionIsReportedOnce(t *testing.T) {
	ctx := logr.NewContext(context.Background(), logr.Discard())
	cluster := emptyCluster(v1beta1.KafkaClusterStatus{})
	cluster.Spec.Brokers = []v1beta1.Broker{
		{Id: 1, BrokerConfig: &v1beta1.BrokerConfig{KafkaJVMPerfOpts: "-Dsun.net.inetaddr.ttl=60"}}}
	r, recorder, _ := emptyFixture(t, cluster)
	for range 3 {
		_, _ = r.Reconcile(ctx, healthRequest)
	}
	require.Len(t, recorder.Events, 1)
	require.Equal(t, "Warning "+eventJVMOptionIgnored+" "+eventJVMOptionIgnoredMessage, <-recorder.Events)
}

func TestEmptyClusterCanBeDeleted(t *testing.T) {
	ctx := logr.NewContext(context.Background(), logr.Discard())
	cluster := emptyCluster(v1beta1.KafkaClusterStatus{})
	cluster.Finalizers = []string{clusterFinalizer}
	cluster.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	r, _, _ := emptyFixture(t, cluster)

	for range 3 {
		_, err := r.Reconcile(ctx, healthRequest)
		require.NoError(t, err)
	}
	err := r.Get(ctx, healthRequest.NamespacedName, &v1beta1.KafkaCluster{})
	require.True(t, client.IgnoreNotFound(err) == nil && err != nil, "the cluster is gone: %v", err)
}

// Removing all brokers is not possible, so nothing is drained.
func TestGetActiveTasksFromClusterWithoutBrokers(t *testing.T) {
	cluster := emptyCluster(v1beta1.KafkaClusterStatus{BrokersState: map[string]v1beta1.BrokerState{
		"1": {GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleRequired}},
	}})
	require.True(t, getActiveTasksFromCluster(cluster).IsEmpty())
}
