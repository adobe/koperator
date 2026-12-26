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
	"strconv"
	"testing"

	"github.com/banzaicloud/k8s-objectmatcher/patch"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	kafkautils "github.com/banzaicloud/koperator/pkg/util/kafka"
)

// A scale-up and a configuration change in one apply: the rolling upgrade waits for the new broker, so the new
// broker must still get its ConfigMap. No other broker may be restarted in the meantime.
func TestBlockedRollingUpgradeStillConfiguresNewBroker(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cluster := newRecoveryTestCluster(0, 1, 2)
	cluster.Spec.RackAwareness = &v1beta1.RackAwareness{Labels: []string{"zone"}}
	for _, id := range []string{"0", "1"} {
		state := cluster.Status.BrokersState[id]
		state.RackAwarenessState = "broker.rack=a\n"
		cluster.Status.BrokersState[id] = state
	}
	cluster.Status.BrokersState["2"] = v1beta1.BrokerState{}
	// Its own readOnlyConfig must reach the ConfigMap, and the spec must stay as it is.
	cluster.Spec.Brokers[2].ReadOnlyConfig = "auto.create.topics.enable=false\nbroker.rack=own\n"

	objects := []client.Object{cluster}
	var running []*corev1.Pod
	for i := range 3 {
		id := strconv.Itoa(i)
		// The pods of brokers 0 and 1 are outdated. The pod of broker 2 is new and waits for its ConfigMap.
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "broker-" + id, Namespace: cluster.Namespace, Labels: brokerTestLabels(cluster.Name, id),
				CreationTimestamp: metav1.Now(),
			},
			Spec: corev1.PodSpec{
				NodeName:   "node-" + id,
				Containers: []corev1.Container{{Name: kafkaContainerName, Image: "kafka:old"}},
			},
			Status: corev1.PodStatus{Phase: corev1.PodPending},
		}
		if i < 2 {
			pod.Status = corev1.PodStatus{
				Phase:      corev1.PodRunning,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			}
			running = append(running, pod)
		}
		setClusterControllerOwnerRef(pod, cluster)
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(pod))
		objects = append(objects, pod,
			makeBoundTestPVC(t, cluster, "storage-"+id, id, "/kafka-logs-0"),
			&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-" + id, Labels: map[string]string{"zone": "a"}}})
	}
	specUpdates := 0
	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithStatusSubresource(cluster).WithObjects(objects...).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if _, ok := obj.(*v1beta1.KafkaCluster); ok {
					specUpdates++
				}
				return c.Update(ctx, obj, opts...)
			},
		}).Build()

	configMapKey := client.ObjectKey{Namespace: cluster.Namespace, Name: "test-cluster-config-2"}
	// The first pass records the rack of the new broker, a later one creates its ConfigMap.
	for range 3 {
		latest := &v1beta1.KafkaCluster{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), latest))
		err := New(c, c, latest, kafkaclient.NewMockProvider()).Reconcile(logr.Discard())
		require.ErrorAs(t, err, &errorfactory.ReconcileRollingUpgrade{})
	}

	configMap := &corev1.ConfigMap{}
	require.NoError(t, c.Get(ctx, configMapKey, configMap), "the new broker needs its ConfigMap")
	require.Contains(t, configMap.Data[kafkautils.ConfigPropertyName], "auto.create.topics.enable=false")
	require.Contains(t, configMap.Data[kafkautils.ConfigPropertyName], "broker.rack=own")
	latest := &v1beta1.KafkaCluster{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), latest))
	require.Equal(t, v1beta1.RackAwarenessState("broker.rack=own\n"), latest.Status.BrokersState["2"].RackAwarenessState)
	require.Equal(t, cluster.Spec.Brokers, latest.Spec.Brokers)
	require.Zero(t, specUpdates, "the operator must not write the spec")
	for _, pod := range running {
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{}), "no broker may be restarted")
	}
}
