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

package k8sutil

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/util/kafka"
)

// Every status writer always writes, without reading first. It reads again only after a conflict, and applies its
// change to what it read. It falls back to Update if the status subresource is not found.
func TestStatusWriters(t *testing.T) {
	t.Parallel()
	broker := func(c *v1beta1.KafkaCluster) v1beta1.BrokerState { return c.Status.BrokersState["0"] }
	writers := []struct {
		name  string
		write func(client.Client, *v1beta1.KafkaCluster) error
		check func(*testing.T, *v1beta1.KafkaCluster)
	}{
		{"broker", func(c client.Client, cr *v1beta1.KafkaCluster) error {
			return UpdateBrokerStatus(c, []string{"0"}, cr, SetConfigurationState(v1beta1.ConfigOutOfSync), logr.Discard())
		}, func(t *testing.T, cr *v1beta1.KafkaCluster) {
			require.Equal(t, v1beta1.ConfigOutOfSync, broker(cr).ConfigurationState)
		}},
		{"delete broker", func(c client.Client, cr *v1beta1.KafkaCluster) error {
			return DeleteBrokerStatus(c, "0", cr, logr.Discard())
		}, func(t *testing.T, cr *v1beta1.KafkaCluster) {
			require.NotContains(t, cr.Status.BrokersState, "0")
		}},
		{"delete volume", func(c client.Client, cr *v1beta1.KafkaCluster) error {
			return DeleteVolumeStatus(c, "0", "/logs", cr, logr.Discard())
		}, func(t *testing.T, cr *v1beta1.KafkaCluster) {
			require.NotContains(t, broker(cr).GracefulActionState.VolumeStates, "/logs")
		}},
		{"cluster state", func(c client.Client, cr *v1beta1.KafkaCluster) error {
			return UpdateClusterState(c, cr, v1beta1.KafkaClusterRollingUpgrading, logr.Discard())
		}, func(t *testing.T, cr *v1beta1.KafkaCluster) {
			require.Equal(t, v1beta1.KafkaClusterRollingUpgrading, cr.Status.State)
		}},
		{"listeners", func(c client.Client, cr *v1beta1.KafkaCluster) error {
			return UpdateListenerStatuses(context.Background(), c, cr,
				map[string]v1beta1.ListenerStatusList{"internal": {{Name: "a"}}}, nil)
		}, func(t *testing.T, cr *v1beta1.KafkaCluster) {
			require.Contains(t, cr.Status.ListenerStatuses.InternalListeners, "internal")
		}},
	}
	resource := schema.GroupResource{Resource: "kafkaclusters"}

	for _, writer := range writers {
		for _, tc := range []struct {
			name            string
			firstErr        error
			wantGets        int
			wantStatusCalls int
		}{
			{name: "written at once", wantStatusCalls: 1},
			{name: "conflict", firstErr: apierrors.NewConflict(resource, "c", nil), wantGets: 1, wantStatusCalls: 2},
			{name: "no status subresource", firstErr: apierrors.NewNotFound(resource, "c"), wantStatusCalls: 1},
		} {
			t.Run(writer.name+"/"+tc.name, func(t *testing.T) {
				scheme := runtime.NewScheme()
				require.NoError(t, v1beta1.AddToScheme(scheme))
				stored := &v1beta1.KafkaCluster{
					ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "kafka"},
					Status: v1beta1.KafkaClusterStatus{BrokersState: map[string]v1beta1.BrokerState{"0": {
						GracefulActionState: v1beta1.GracefulActionState{VolumeStates: map[string]v1beta1.VolumeState{"/logs": {}}},
					}}},
				}
				gets, statusCalls, updates := 0, 0, 0
				c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(stored).WithObjects(stored).
					WithInterceptorFuncs(interceptor.Funcs{
						Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							gets++
							return cl.Get(ctx, key, obj, opts...)
						},
						Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
							updates++
							return nil
						},
						SubResourceUpdate: func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
							statusCalls++
							if statusCalls == 1 && tc.firstErr != nil {
								return tc.firstErr
							}
							return cl.Status().Update(ctx, obj, opts...)
						},
					}).Build()
				cluster := &v1beta1.KafkaCluster{}
				require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(stored), cluster))
				gets = 0
				cluster.TypeMeta = metav1.TypeMeta{Kind: "KafkaCluster", APIVersion: "kafka.banzaicloud.io/v1beta1"}

				require.NoError(t, writer.write(c, cluster))
				require.Equal(t, tc.wantGets, gets)
				require.Equal(t, tc.wantStatusCalls, statusCalls)
				require.Equal(t, apierrors.IsNotFound(tc.firstErr), updates == 1)
				require.Equal(t, "KafkaCluster", cluster.Kind)
				writer.check(t, cluster)
			})
		}
	}
}

// The status is written before the broker ConfigMap: if it cannot be written, the ConfigMap stays as it is, so that
// the next reconcile tries both again.
func TestBrokerStatusIsWrittenBeforeTheConfigMap(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, v1beta1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	cluster := &v1beta1.KafkaCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "kafka", UID: "uid"}}
	configMap := func(value string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name: "c-config-0", Namespace: "kafka",
				Labels: map[string]string{v1beta1.BrokerIdLabelKey: "0", v1beta1.KafkaCRLabelKey: "c"},
			},
			Data: map[string]string{kafka.ConfigPropertyName: "log.segment.bytes=" + value},
		}
	}
	configMapWrites := 0
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(cluster, configMap("1")).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
				configMapWrites++
				return nil
			},
			SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "kafkaclusters"}, "c", nil)
			},
		}).Build()

	require.Error(t, Reconcile(logr.Discard(), c, configMap("2"), cluster))
	require.Zero(t, configMapWrites)
}

// Volume states of a disk change are merged into the recorded ones, and the recorded graceful action state is a copy.
func TestGenerateBrokerStateMergesAndCopies(t *testing.T) {
	t.Parallel()
	cluster := &v1beta1.KafkaCluster{}

	given := v1beta1.GracefulActionState{VolumeStates: map[string]v1beta1.VolumeState{"/a": {}}}
	generateBrokerState([]string{"0"}, cluster, SetGracefulActionState(given))
	generateBrokerState([]string{"0"}, cluster, SetVolumeStates(map[string]map[string]v1beta1.VolumeState{"0": {"/b": {}}}))

	require.Len(t, cluster.Status.BrokersState["0"].GracefulActionState.VolumeStates, 2)
	require.Len(t, given.VolumeStates, 1, "the change must not be modified")
}

// The error count of the rolling upgrade must survive a conflict, which reads the cluster again.
func TestRollingUpgradeErrorCountSurvivesAConflict(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, v1beta1.AddToScheme(scheme))
	stored := &v1beta1.KafkaCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "kafka"}}
	statusCalls := 0
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(stored).WithObjects(stored).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, cl client.Client, _ string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				statusCalls++
				if statusCalls == 1 {
					return apierrors.NewConflict(schema.GroupResource{Resource: "kafkaclusters"}, "c", nil)
				}
				return cl.Status().Update(ctx, obj, opts...)
			},
		}).Build()
	cluster := &v1beta1.KafkaCluster{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(stored), cluster))

	require.NoError(t, UpdateCrWithRollingUpgrade(3, cluster, c, logr.Discard()))
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(stored), stored))
	require.Equal(t, 3, stored.Status.RollingUpgrade.ErrorCount)
}

// A conflict must lead to another try with a fresh read, not to a silent success without the backup.
func TestBrokerConfigurationBackupSurvivesAConflict(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, v1beta1.AddToScheme(scheme))
	stored := &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "kafka"},
		Spec:       v1beta1.KafkaClusterSpec{Brokers: []v1beta1.Broker{{Id: 0, BrokerConfig: &v1beta1.BrokerConfig{}}}},
		Status:     v1beta1.KafkaClusterStatus{BrokersState: map[string]v1beta1.BrokerState{"0": {}}},
	}
	statusCalls := 0
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(stored).WithObjects(stored).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, cl client.Client, _ string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				statusCalls++
				if statusCalls == 1 {
					return apierrors.NewConflict(schema.GroupResource{Resource: "kafkaclusters"}, "c", nil)
				}
				return cl.Status().Update(ctx, obj, opts...)
			},
		}).Build()
	cluster := &v1beta1.KafkaCluster{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(stored), cluster))

	require.NoError(t, UpdateBrokerConfigurationBackup(c, cluster))
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(stored), stored))
	require.NotEmpty(t, stored.Status.BrokersState["0"].ConfigurationBackup)

	require.NoError(t, UpdateBrokerConfigurationBackup(c, cluster))
	require.Equal(t, 2, statusCalls, "the backup is the same")
}

// A time-out is not a success: the caller would go on as if the backup were stored.
func TestBrokerConfigurationBackupReportsTimeOut(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, v1beta1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return context.DeadlineExceeded
		},
	}).Build()
	cluster := &v1beta1.KafkaCluster{Spec: v1beta1.KafkaClusterSpec{Brokers: []v1beta1.Broker{{Id: 0}}}}

	require.ErrorIs(t, UpdateBrokerConfigurationBackup(c, cluster), context.DeadlineExceeded)
}

// The caller decides again on the latest status after a conflict, and nothing is written if nothing changes.
func TestUpdateClusterStatus(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, v1beta1.AddToScheme(scheme))
	stored := &v1beta1.KafkaCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "kafka"}}
	writes := 0
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(stored).WithObjects(stored).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, cl client.Client, _ string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				writes++
				return cl.Status().Update(ctx, obj, opts...)
			},
		}).Build()
	cluster := &v1beta1.KafkaCluster{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(stored), cluster))
	// Somebody else writes in the meantime.
	latest := cluster.DeepCopy()
	latest.Status.State = v1beta1.KafkaClusterRollingUpgrading
	require.NoError(t, c.Status().Update(t.Context(), latest))
	writes = 0

	var seen []v1beta1.ClusterState
	degraded := func(cluster *v1beta1.KafkaCluster) {
		seen = append(seen, cluster.Status.State)
		cluster.Status.State = v1beta1.KafkaClusterDegraded
	}
	require.NoError(t, UpdateClusterStatus(t.Context(), c, cluster, degraded))
	require.Equal(t, []v1beta1.ClusterState{"", v1beta1.KafkaClusterRollingUpgrading}, seen)
	require.Equal(t, 2, writes)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(stored), stored))
	require.Equal(t, v1beta1.KafkaClusterDegraded, stored.Status.State)

	require.NoError(t, UpdateClusterStatus(t.Context(), c, cluster, degraded))
	require.Equal(t, 2, writes, "the status is the same")
}
