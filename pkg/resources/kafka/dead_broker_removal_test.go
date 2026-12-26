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
	"slices"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/internal/testutil/scalemocks"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	"github.com/banzaicloud/koperator/pkg/scale"
)

// TestBrokerRemovedWhileDead removes broker 1, which is not serving, from a cluster of broker 0.
func TestBrokerRemovedWhileDead(t *testing.T) {
	t.Parallel()

	assignsIt := dataKafka{assignments: assigned(0)}
	empty := dataKafka{assignments: kafkaclient.ReplicaAssignments{Live: []int32{0}}}
	unreachable := dataKafka{assignments: assigned(0), err: errors.New("unreachable")}

	testCases := []struct {
		name         string
		state        v1beta1.CruiseControlState
		podPhase     corev1.PodPhase // empty: no pod
		ready        bool
		dead         bool // Cruise Control lists the broker as dead
		ccDown       bool
		kafka        dataKafka
		wantState    v1beta1.CruiseControlState
		wantDeleted  bool
		wantRetained string
	}{
		{name: "pending pod, listed as dead", state: v1beta1.GracefulUpscaleSucceeded, podPhase: corev1.PodPending,
			dead: true, kafka: assignsIt, wantState: v1beta1.GracefulDownscaleRequired},
		{name: "crash looping pod, listed as dead", state: v1beta1.GracefulUpscaleSucceeded, podPhase: corev1.PodRunning,
			dead: true, kafka: assignsIt, wantState: v1beta1.GracefulDownscaleRequired},
		{name: "no pod, listed as dead", state: v1beta1.GracefulUpscaleSucceeded,
			dead: true, kafka: assignsIt, wantState: v1beta1.GracefulDownscaleRequired},
		{name: "no pod, waiting for its add, listed as dead", state: v1beta1.GracefulUpscaleRequired,
			dead: true, kafka: assignsIt, wantState: v1beta1.GracefulDownscaleRequired},
		{name: "not listed, Kafka assigns replicas", state: v1beta1.GracefulUpscaleSucceeded, podPhase: corev1.PodPending,
			kafka: assignsIt, wantState: v1beta1.GracefulUpscaleSucceeded, wantRetained: "Kafka still assigns replicas"},
		{name: "not listed, no pod, Kafka assigns replicas", state: v1beta1.GracefulUpscaleSucceeded,
			kafka: assignsIt, wantState: v1beta1.GracefulUpscaleSucceeded, wantRetained: "Kafka still assigns replicas"},
		{name: "not listed, Kafka cannot tell", state: v1beta1.GracefulUpscaleSucceeded, podPhase: corev1.PodPending,
			kafka: unreachable, wantState: v1beta1.GracefulUpscaleSucceeded, wantRetained: "unreachable"},
		{name: "not listed and proven empty", state: v1beta1.GracefulUpscaleSucceeded, podPhase: corev1.PodPending,
			kafka: empty, wantDeleted: true},
		{name: "not listed but serving", state: v1beta1.GracefulUpscaleSucceeded, podPhase: corev1.PodRunning, ready: true,
			kafka: assignsIt, wantState: v1beta1.GracefulUpscaleSucceeded},
		{name: "Cruise Control is down", state: v1beta1.GracefulUpscaleSucceeded, podPhase: corev1.PodPending,
			ccDown: true, kafka: empty, wantState: v1beta1.GracefulUpscaleSucceeded},
		{name: "the drain of the only copy failed", state: v1beta1.GracefulDownscaleCompletedWithError,
			podPhase: corev1.PodPending, dead: true, kafka: assignsIt, wantState: v1beta1.GracefulDownscaleCompletedWithError},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newRecoveryTestCluster(0)
			cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
				GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: tc.state},
			}
			pvc := makeBoundTestPVC(t, cluster, "storage-1", "1", "/kafka-logs")
			setClusterControllerOwnerRef(pvc, cluster)
			objects := []client.Object{cluster, pvc}
			if tc.podPhase != "" {
				status := corev1.ConditionFalse
				if tc.ready {
					status = corev1.ConditionTrue
				}
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: "broker-1", Namespace: cluster.Namespace, Labels: brokerTestLabels(cluster.Name, "1")},
					Status: corev1.PodStatus{
						Phase:      tc.podPhase,
						Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}},
					},
				}
				setClusterControllerOwnerRef(pod, cluster)
				objects = append(objects, pod)
			}
			c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithStatusSubresource(cluster).
				WithObjects(objects...).Build()
			require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(cluster), cluster))

			kafka := tc.kafka
			r := New(c, c, cluster, &kafka)
			scaler := scalemocks.NewMockCruiseControlScaler(gomock.NewController(t))
			scaler.EXPECT().BrokersWithState(gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ context.Context, states ...scale.KafkaBrokerState) ([]string, error) {
					if tc.ccDown {
						return nil, errors.New("down")
					}
					if tc.dead && slices.Contains(states, scale.KafkaBrokerDead) {
						return []string{"0", "1"}, nil
					}
					return []string{"0"}, nil
				}).AnyTimes()
			r.CruiseControlScalerFactory = func(context.Context, *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
				return scaler, nil
			}

			err := r.reconcileKafkaPodDelete(context.Background(), logr.Discard())
			require.Equal(t, tc.ccDown, err != nil, "%v", err)

			latest := &v1beta1.KafkaCluster{}
			require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(cluster), latest))
			state, kept := latest.Status.BrokersState["1"]
			require.Equal(t, !tc.wantDeleted, kept)
			require.Equal(t, tc.wantState, state.GracefulActionState.CruiseControlState)
			require.Equal(t, !tc.wantDeleted, c.Get(context.Background(), client.ObjectKeyFromObject(pvc), &corev1.PersistentVolumeClaim{}) == nil)
			if tc.wantRetained == "" {
				require.Empty(t, r.pass.retained)
				return
			}
			require.Len(t, r.pass.retained, 1)
			require.Contains(t, r.pass.retained[0].Reason, tc.wantRetained)
		})
	}
}
