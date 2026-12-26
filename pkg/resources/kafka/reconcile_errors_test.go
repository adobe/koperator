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
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

// An invalid storage config ends the pass with an error. Going on without the PVCs would treat a KRaft cluster as one
// without controllers, and reset the bootstrapped flag of its quorum.
func TestInvalidStorageConfigEndsThePass(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cluster := newRecoveryTestCluster(0, 1)
	cluster.Spec.KRaftMode = true
	cluster.Spec.Brokers[0].BrokerConfig.Roles = []string{"controller"}
	cluster.Spec.Brokers[1].BrokerConfig.Roles = []string{"broker"}
	cluster.Spec.Brokers[1].BrokerConfig.StorageConfigs = append(cluster.Spec.Brokers[1].BrokerConfig.StorageConfigs,
		v1beta1.StorageConfig{MountPath: "/neither-pvc-nor-emptydir"})
	cluster.Status.ClusterID = "cluster-id"
	cluster.Status.KRaftDynamicQuorumBootstrapped = true

	var written []client.Object
	record := func(obj client.Object) {
		switch obj.(type) {
		case *corev1.Pod, *corev1.ConfigMap, *corev1.PersistentVolumeClaim:
			written = append(written, obj)
		}
	}
	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithStatusSubresource(cluster).WithObjects(cluster).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				record(obj)
				return cl.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				record(obj)
				return cl.Update(ctx, obj, opts...)
			},
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				record(obj)
				return cl.Delete(ctx, obj, opts...)
			},
		}).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	err := New(c, c, cluster, &dataKafka{}).Reconcile(logr.Discard())
	require.ErrorContains(t, err, "invalid storage config")
	require.Empty(t, written)
	latest := &v1beta1.KafkaCluster{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), latest))
	require.True(t, latest.Status.KRaftDynamicQuorumBootstrapped)
}

func TestFailedClusterIDWriteKeepsItsCause(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cluster := newRecoveryTestCluster(0)
	cluster.Spec.KRaftMode = true
	cluster.Spec.Brokers[0].BrokerConfig.Roles = []string{"controller", "broker"}
	cause := errors.New("the API server is gone")
	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithStatusSubresource(cluster).WithObjects(cluster).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, cl client.Client, subResource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if updated, ok := obj.(*v1beta1.KafkaCluster); ok && updated.Status.ClusterID != "" {
					return cause
				}
				return cl.SubResource(subResource).Update(ctx, obj, opts...)
			},
		}).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	require.ErrorIs(t, New(c, c, cluster, &dataKafka{}).Reconcile(logr.Discard()), cause)
}
