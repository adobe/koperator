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
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apiutil "github.com/banzaicloud/koperator/api/util"
	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/internal/testutil/scalemocks"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	"github.com/banzaicloud/koperator/pkg/scale"
)

// TestRepeatedDrainsDoNotPileUp removes brokers 1 and 2, which keep replicas after every drain.
func TestRepeatedDrainsDoNotPileUp(t *testing.T) {
	t.Parallel()

	for name, ready := range map[string]bool{"broker serving": true, "broker away": false} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			cluster := newRecoveryTestCluster(0)
			var objects []client.Object
			status := corev1.ConditionFalse
			if ready {
				status = corev1.ConditionTrue
			}
			for _, id := range []string{"1", "2"} {
				cluster.Status.BrokersState[id] = v1beta1.BrokerState{
					GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleSucceeded},
				}
				pvc := makeBoundTestPVC(t, cluster, "storage-"+id, id, "/kafka-logs")
				setClusterControllerOwnerRef(pvc, cluster)
				pod := newTestPod(cluster, id, "broker-"+id, corev1.PodStatus{Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}})
				objects = append(objects, pvc, pod)
			}
			c := newTestClient(t, cluster, objects...)

			now := time.Now()
			reconcile := func() {
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
				kafka := &dataKafka{assignments: kafkaclient.ReplicaAssignments{Live: []int32{0, 1, 2}, Assigned: map[int32]bool{1: true, 2: true}},
					logDirs: oneLogDir(3)}
				r := New(c, c, cluster, kafka)
				r.now = func() time.Time { return now }
				scaler := scalemocks.NewMockCruiseControlScaler(gomock.NewController(t))
				scaler.EXPECT().BrokersWithState(gomock.Any(), gomock.Any()).Return([]string{"0", "1", "2"}, nil).AnyTimes()
				r.CruiseControlScalerFactory = func(context.Context, *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
					return scaler, nil
				}
				require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))
				require.NoError(t, r.recordRetainedData(ctx, false))
			}
			operations := func() int {
				list := &v1alpha1.CruiseControlOperationList{}
				require.NoError(t, c.List(ctx, list))
				return len(list.Items)
			}
			// finishDrain does what the other controllers do with a drain that Cruise Control reports as completed.
			finishDrain := func(round int) {
				operation := &v1alpha1.CruiseControlOperation{
					ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("drain-%d", round), Namespace: cluster.Namespace,
						Labels: apiutil.LabelsForKafka(cluster.Name)},
					Status: v1alpha1.CruiseControlOperationStatus{CurrentTask: &v1alpha1.CruiseControlTask{
						Operation: v1alpha1.OperationRemoveBroker, State: v1beta1.CruiseControlTaskCompleted,
						Finished:   &metav1.Time{Time: now},
						Parameters: map[string]string{scale.ParamBrokerID: "1,2"},
					}},
				}
				setClusterControllerOwnerRef(operation, cluster)
				require.NoError(t, c.Create(ctx, operation))
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
				for _, id := range []string{"1", "2"} {
					state := cluster.Status.BrokersState[id]
					state.GracefulActionState = v1beta1.GracefulActionState{
						CruiseControlState:              v1beta1.GracefulDownscaleSucceeded,
						CruiseControlOperationReference: &corev1.LocalObjectReference{Name: operation.Name},
					}
					cluster.Status.BrokersState[id] = state
				}
				require.NoError(t, c.Status().Update(ctx, cluster))
			}
			state := func() v1beta1.CruiseControlState {
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
				return cluster.Status.BrokersState["1"].GracefulActionState.CruiseControlState
			}

			reconcile()
			require.Equal(t, v1beta1.GracefulDownscaleRequired, state())
			wait := drainRetryBackoff
			if !ready {
				wait = drainRepeatBackoff
			}
			for round := range 5 {
				finishDrain(round)
				now = now.Add(wait - time.Second)
				reconcile()
				require.Equal(t, v1beta1.GracefulDownscaleSucceeded, state(), "too early")
				now = now.Add(time.Second)
				reconcile()
				require.Equal(t, v1beta1.GracefulDownscaleRequired, state())
				require.Zero(t, operations(), "the replaced drain is deleted")

				// The record stays while the next drain runs.
				reconcile()
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
				require.Len(t, cluster.Status.RetainedData, 2)
			}
		})
	}
}

// A removed disk that still has replicas after its drain is kept and drained again.
func TestDiskWithReplicasIsDrainedAgain(t *testing.T) {
	t.Parallel()
	cluster := newRecoveryTestCluster(0)
	finished := &v1alpha1.CruiseControlOperation{
		ObjectMeta: metav1.ObjectMeta{Name: "finished", Namespace: cluster.Namespace, Labels: apiutil.LabelsForKafka(cluster.Name)},
		Status: v1alpha1.CruiseControlOperationStatus{CurrentTask: &v1alpha1.CruiseControlTask{
			Operation: v1alpha1.OperationRemoveDisks, State: v1beta1.CruiseControlTaskCompleted,
			Finished:   &metav1.Time{Time: time.Now().Add(-drainRetryBackoff)},
			Parameters: map[string]string{scale.ParamBrokerIDAndLogDirs: "0-/kafka-logs/kafka"},
		}},
	}
	setClusterControllerOwnerRef(finished, cluster)
	cluster.Status.BrokersState["0"] = v1beta1.BrokerState{GracefulActionState: v1beta1.GracefulActionState{
		VolumeStates: map[string]v1beta1.VolumeState{"/kafka-logs": {
			CruiseControlVolumeState:        v1beta1.GracefulDiskRemovalSucceeded,
			CruiseControlOperationReference: &corev1.LocalObjectReference{Name: finished.Name},
		}},
	}}
	kept := makeBoundTestPVC(t, cluster, "kept", "0", "/kafka-data")
	removed := makeBoundTestPVC(t, cluster, "removed", "0", "/kafka-logs")
	c := newTestClient(t, cluster, kept, removed, finished)

	// The second pass runs while the disk is drained again.
	for range 2 {
		r := New(c, c, cluster, &dataKafka{assignments: kafkaclient.ReplicaAssignments{Live: []int32{0}}, logDirs: oneLogDir(3)})
		wait, err := r.reconcileKafkaPvc(t.Context(), logr.Discard(), map[string][]*corev1.PersistentVolumeClaim{"0": {kept.DeepCopy()}})
		require.NoError(t, err)
		require.True(t, wait)
		require.NoError(t, r.recordRetainedData(t.Context(), false))

		cluster = reload(t, c, cluster)
		require.Equal(t, v1beta1.VolumeState{CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRequired},
			cluster.Status.BrokersState["0"].GracefulActionState.VolumeStates["/kafka-logs"])
		require.Len(t, cluster.Status.RetainedData, 1)
		requireGone(t, c, finished, "the new drain replaces it")
	}
}

func TestDeleteReplacedDrains(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cluster := newRecoveryTestCluster(0)
	cluster.Status.BrokersState["0"] = v1beta1.BrokerState{GracefulActionState: v1beta1.GracefulActionState{
		VolumeStates: map[string]v1beta1.VolumeState{"/logs2": {
			CruiseControlOperationReference: &corev1.LocalObjectReference{Name: "referenced"},
		}},
	}}
	operation := func(name, target string, state v1beta1.CruiseControlUserTaskState, userCreated bool) *v1alpha1.CruiseControlOperation {
		o := &v1alpha1.CruiseControlOperation{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cluster.Namespace, Labels: apiutil.LabelsForKafka(cluster.Name)},
			Status: v1alpha1.CruiseControlOperationStatus{CurrentTask: &v1alpha1.CruiseControlTask{
				Operation: v1alpha1.OperationRemoveDisks, State: state,
				Parameters: map[string]string{scale.ParamBrokerIDAndLogDirs: target},
			}},
		}
		if !userCreated {
			setClusterControllerOwnerRef(o, cluster)
		}
		return o
	}
	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithObjects(
		operation("replaced", "0-/logs/kafka", v1beta1.CruiseControlTaskCompleted, false),
		operation("referenced", "0-/logs/kafka", v1beta1.CruiseControlTaskCompleted, false),
		operation("other-disk", "0-/logs3/kafka", v1beta1.CruiseControlTaskCompleted, false),
		operation("running", "0-/logs/kafka", v1beta1.CruiseControlTaskInExecution, false),
		operation("of-a-user", "0-/logs/kafka", v1beta1.CruiseControlTaskCompleted, true),
	).Build()

	r := New(c, c, cluster, &dataKafka{})
	require.NoError(t, r.deleteReplacedDrains(ctx, v1alpha1.OperationRemoveDisks, scale.ParamBrokerIDAndLogDirs,
		[]string{"0-/logs/kafka"}))

	left := &v1alpha1.CruiseControlOperationList{}
	require.NoError(t, c.List(ctx, left))
	var names []string
	for _, o := range left.Items {
		names = append(names, o.Name)
	}
	require.ElementsMatch(t, []string{"referenced", "other-disk", "running", "of-a-user"}, names)
}
