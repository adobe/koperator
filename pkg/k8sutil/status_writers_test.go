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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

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
}
