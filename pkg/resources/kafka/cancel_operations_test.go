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
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	apiutil "github.com/banzaicloud/koperator/api/util"
	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/internal/testutil/scalemocks"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	"github.com/banzaicloud/koperator/pkg/scale"
)

const addOperation = "add-broker"

// addFixture is a cluster of brokers 0 and 2 from which broker 1 was removed while one operation added 1 and 2.
type addFixture struct {
	client  client.Client
	cluster *v1beta1.KafkaCluster
	// inCruiseControl lists the brokers that Cruise Control knows; ccErr makes it unreachable.
	inCruiseControl []string
	ccErr           error
	failDelete      bool
	statusUpdates   int
}

func newAddFixture(t *testing.T, removedState v1beta1.CruiseControlState) *addFixture {
	t.Helper()
	f := &addFixture{inCruiseControl: []string{"0", "1", "2"}}
	cluster := newRecoveryTestCluster(0)
	cluster.Spec.Brokers = append(cluster.Spec.Brokers, v1beta1.Broker{Id: 2})
	ref := &corev1.LocalObjectReference{Name: addOperation}
	adding := func(state v1beta1.CruiseControlState) v1beta1.BrokerState {
		return v1beta1.BrokerState{GracefulActionState: v1beta1.GracefulActionState{
			CruiseControlState: state, CruiseControlOperationReference: ref.DeepCopy(),
		}}
	}
	cluster.Status.BrokersState = map[string]v1beta1.BrokerState{
		"0": {GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleSucceeded}},
		"1": adding(removedState),
		"2": adding(v1beta1.GracefulUpscaleRunning),
	}
	operation := &v1alpha1.CruiseControlOperation{
		ObjectMeta: metav1.ObjectMeta{Name: addOperation, Namespace: cluster.Namespace, Labels: apiutil.LabelsForKafka(cluster.Name)},
		Status: v1alpha1.CruiseControlOperationStatus{CurrentTask: &v1alpha1.CruiseControlTask{
			Operation:  v1alpha1.OperationAddBroker,
			State:      v1beta1.CruiseControlTaskInExecution,
			Parameters: map[string]string{scale.ParamBrokerID: "1,2"},
		}},
	}
	setClusterControllerOwnerRef(operation, cluster)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "broker-1", Namespace: cluster.Namespace, Labels: brokerTestLabels(cluster.Name, "1")},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	setClusterControllerOwnerRef(pod, cluster)

	f.client = fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithStatusSubresource(cluster).
		WithObjects(cluster, operation, pod).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*v1alpha1.CruiseControlOperation); ok && f.failDelete {
				return errors.New("delete failed")
			}
			return c.Delete(ctx, obj, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string, obj client.Object,
			opts ...client.SubResourceUpdateOption) error {
			f.statusUpdates++
			return c.SubResource(subResource).Update(ctx, obj, opts...)
		},
	}).Build()
	f.cluster = cluster
	return f
}

// reconcile runs the removal of brokers that left the spec.
func (f *addFixture) reconcile(t *testing.T) error {
	t.Helper()
	require.NoError(t, f.client.Get(context.Background(), client.ObjectKeyFromObject(f.cluster), f.cluster))
	kafka := &dataKafka{assignments: kafkaclient.ReplicaAssignments{Live: []int32{0, 2}, Assigned: map[int32]bool{0: true}}}
	r := New(f.client, f.client, f.cluster, kafka)
	scaler := scalemocks.NewMockCruiseControlScaler(gomock.NewController(t))
	scaler.EXPECT().BrokersWithState(gomock.Any(), gomock.Any()).Return(f.inCruiseControl, f.ccErr).AnyTimes()
	r.CruiseControlScalerFactory = func(context.Context, *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) { return scaler, nil }
	return r.reconcileKafkaPodDelete(context.Background(), logr.Discard())
}

func (f *addFixture) state(t *testing.T, brokerID string) v1beta1.GracefulActionState {
	t.Helper()
	require.NoError(t, f.client.Get(context.Background(), client.ObjectKeyFromObject(f.cluster), f.cluster))
	return f.cluster.Status.BrokersState[brokerID].GracefulActionState
}

func (f *addFixture) exists(t *testing.T, obj client.Object, name string) bool {
	t.Helper()
	err := f.client.Get(context.Background(), client.ObjectKey{Namespace: f.cluster.Namespace, Name: name}, obj)
	require.NoError(t, client.IgnoreNotFound(err))
	return err == nil
}

func (f *addFixture) requireDrainAndNewAdd(t *testing.T) {
	t.Helper()
	require.Equal(t, v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleRequired}, f.state(t, "1"))
	require.Equal(t, v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleRequired}, f.state(t, "2"))
	require.False(t, f.exists(t, &v1alpha1.CruiseControlOperation{}, addOperation))
	require.True(t, f.exists(t, &corev1.Pod{}, "broker-1"), "the pod stays until it is drained")
}

var addingStates = []v1beta1.CruiseControlState{
	v1beta1.GracefulUpscaleScheduled, v1beta1.GracefulUpscaleRunning,
	v1beta1.GracefulUpscaleCompletedWithError, v1beta1.GracefulUpscalePaused,
}

func TestBrokerRemovedWhileBeingAddedIsDrained(t *testing.T) {
	t.Parallel()
	for _, state := range addingStates {
		t.Run(string(state), func(t *testing.T) {
			f := newAddFixture(t, state)
			require.NoError(t, f.reconcile(t))
			f.requireDrainAndNewAdd(t)

			// A second pass changes nothing.
			updates := f.statusUpdates
			require.NoError(t, f.reconcile(t))
			f.requireDrainAndNewAdd(t)
			require.Equal(t, updates, f.statusUpdates)
		})
	}
}

func TestBrokerRemovedWhileBeingAddedAfterAFailedDelete(t *testing.T) {
	t.Parallel()
	f := newAddFixture(t, v1beta1.GracefulUpscaleRunning)
	f.failDelete = true
	require.Error(t, f.reconcile(t))
	require.Equal(t, v1beta1.GracefulDownscaleRequired, f.state(t, "1").CruiseControlState)
	require.Equal(t, v1beta1.GracefulUpscaleRequired, f.state(t, "2").CruiseControlState)

	// The operation is found from the list, although no state refers to it any more.
	f.failDelete = false
	require.NoError(t, f.reconcile(t))
	f.requireDrainAndNewAdd(t)
}

func TestBrokerRemovedWhileBeingAddedWaitsForCruiseControl(t *testing.T) {
	t.Parallel()
	f := newAddFixture(t, v1beta1.GracefulUpscaleRunning)
	f.ccErr = errors.New("unreachable")
	err := f.reconcile(t)
	var notReady errorfactory.CruiseControlNotReady
	require.ErrorAs(t, err, &notReady)
	require.Equal(t, v1beta1.GracefulUpscaleRunning, f.state(t, "1").CruiseControlState)
	require.Equal(t, v1beta1.GracefulUpscaleRunning, f.state(t, "2").CruiseControlState)
	require.True(t, f.exists(t, &v1alpha1.CruiseControlOperation{}, addOperation))
	require.True(t, f.exists(t, &corev1.Pod{}, "broker-1"))

	f.ccErr = nil
	require.NoError(t, f.reconcile(t))
	f.requireDrainAndNewAdd(t)
}

// A broker that never joined has nothing to drain. The add is cancelled, and Kafka confirms that it holds no data
// before it is deleted.
func TestUnknownBrokerRemovedWhileBeingAddedIsDeleted(t *testing.T) {
	t.Parallel()
	f := newAddFixture(t, v1beta1.GracefulUpscaleRunning)
	f.inCruiseControl = []string{"0", "2"}
	require.NoError(t, f.reconcile(t))
	require.Equal(t, v1beta1.GracefulUpscaleRequired, f.state(t, "2").CruiseControlState)
	require.False(t, f.exists(t, &v1alpha1.CruiseControlOperation{}, addOperation))
	require.False(t, f.exists(t, &corev1.Pod{}, "broker-1"))
}

func TestBrokerPutBackWhileItsCancelledAddIsDrained(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newAddFixture(t, v1beta1.GracefulUpscaleRunning)
	require.NoError(t, f.reconcile(t))

	require.NoError(t, f.client.Get(ctx, client.ObjectKeyFromObject(f.cluster), f.cluster))
	f.cluster.Spec.Brokers = append(f.cluster.Spec.Brokers, v1beta1.Broker{Id: 1})
	require.NoError(t, f.client.Update(ctx, f.cluster))
	require.NoError(t, New(f.client, f.client, f.cluster, &dataKafka{}).cancelRemovalOfReturnedBrokers(ctx, logr.Discard()))
	require.Equal(t, v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleSucceeded}, f.state(t, "1"))
}

func TestDiskOperationsOfRemovedBrokersAreCancelled(t *testing.T) {
	t.Parallel()

	const opName, mount = "disk-operation", "/kafka-logs"
	testCases := []struct {
		name      string
		operation v1alpha1.CruiseControlTaskOperation
		parameter string
		targets   string
		state     v1beta1.CruiseControlVolumeState
		// The brokers in the spec and in the status. Brokers 1 and 2 had volumes in the operation.
		spec, status []string
		userCreated  bool
		finished     bool
		wantDeleted  bool
		wantState    v1beta1.CruiseControlVolumeState // of broker 2, if it stays
	}{
		{
			name: "rebalance shared with a removed broker", operation: v1alpha1.OperationRebalance,
			parameter: scale.ParamDestbrokerIDs, targets: "1,2", state: v1beta1.GracefulDiskRebalanceRunning,
			spec: []string{"0", "2"}, status: []string{"0", "1", "2"},
			wantDeleted: true, wantState: v1beta1.GracefulDiskRebalanceRequired,
		},
		{
			name: "stuck rebalance that names a broker which is gone", operation: v1alpha1.OperationRebalance,
			parameter: scale.ParamDestbrokerIDs, targets: "1,2", state: v1beta1.GracefulDiskRebalanceCompletedWithError,
			spec: []string{"0", "2"}, status: []string{"0", "2"},
			wantDeleted: true, wantState: v1beta1.GracefulDiskRebalanceRequired,
		},
		{
			name: "all brokers of the rebalance removed", operation: v1alpha1.OperationRebalance,
			parameter: scale.ParamDestbrokerIDs, targets: "1,2", state: v1beta1.GracefulDiskRebalanceRunning,
			spec: []string{"0"}, status: []string{"0"},
			wantDeleted: true,
		},
		{
			name: "rebalance of brokers that stay", operation: v1alpha1.OperationRebalance,
			parameter: scale.ParamDestbrokerIDs, targets: "1,2", state: v1beta1.GracefulDiskRebalanceRunning,
			spec: []string{"0", "1", "2"}, status: []string{"0", "1", "2"},
			wantState: v1beta1.GracefulDiskRebalanceRunning,
		},
		{
			name: "rebalance that a user created", operation: v1alpha1.OperationRebalance,
			parameter: scale.ParamDestbrokerIDs, targets: "1,2", state: v1beta1.GracefulDiskRebalanceRunning,
			spec: []string{"0", "2"}, status: []string{"0", "2"}, userCreated: true,
			wantState: v1beta1.GracefulDiskRebalanceRunning,
		},
		{
			name: "finished rebalance", operation: v1alpha1.OperationRebalance,
			parameter: scale.ParamDestbrokerIDs, targets: "1,2", state: v1beta1.GracefulDiskRebalanceSucceeded,
			spec: []string{"0", "2"}, status: []string{"0", "2"}, finished: true,
			wantState: v1beta1.GracefulDiskRebalanceSucceeded,
		},
		{
			name: "rebalance with an empty parameter", operation: v1alpha1.OperationRebalance,
			parameter: scale.ParamDestbrokerIDs, targets: "", state: v1beta1.GracefulDiskRebalanceRunning,
			spec: []string{"0", "2"}, status: []string{"0", "2"},
			wantState: v1beta1.GracefulDiskRebalanceRunning,
		},
		{
			name: "disk removal of a removed broker with a dash in the log dir", operation: v1alpha1.OperationRemoveDisks,
			parameter: scale.ParamBrokerIDAndLogDirs, targets: "1-/kafka-logs-2/kafka,2-/kafka-logs/kafka",
			state: v1beta1.GracefulDiskRemovalCompletedWithError,
			spec:  []string{"0", "2"}, status: []string{"0", "2"},
			wantDeleted: true, wantState: v1beta1.GracefulDiskRemovalRequired,
		},
		{
			name: "disk removal shared with a removed broker", operation: v1alpha1.OperationRemoveDisks,
			parameter: scale.ParamBrokerIDAndLogDirs, targets: "1-/kafka-logs/kafka,2-/kafka-logs/kafka",
			state: v1beta1.GracefulDiskRemovalCompletedWithError,
			spec:  []string{"0", "2"}, status: []string{"0", "2"},
			wantDeleted: true, wantState: v1beta1.GracefulDiskRemovalRequired,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newRecoveryTestCluster(0)
			cluster.Spec.Brokers = nil
			for _, id := range tc.spec {
				cluster.Spec.Brokers = append(cluster.Spec.Brokers, v1beta1.Broker{Id: int32(id[0] - '0')})
			}
			cluster.Status.BrokersState = map[string]v1beta1.BrokerState{}
			for _, id := range tc.status {
				state := v1beta1.BrokerState{}
				if id != "0" {
					state.GracefulActionState.VolumeStates = map[string]v1beta1.VolumeState{mount: {
						CruiseControlVolumeState:        tc.state,
						CruiseControlOperationReference: &corev1.LocalObjectReference{Name: opName},
					}}
				}
				cluster.Status.BrokersState[id] = state
			}
			taskState := v1beta1.CruiseControlTaskCompletedWithError
			if tc.finished {
				taskState = v1beta1.CruiseControlTaskCompleted
			}
			operation := &v1alpha1.CruiseControlOperation{
				ObjectMeta: metav1.ObjectMeta{Name: opName, Namespace: cluster.Namespace, Labels: apiutil.LabelsForKafka(cluster.Name)},
				Spec:       v1alpha1.CruiseControlOperationSpec{ErrorPolicy: v1alpha1.ErrorPolicyRetry},
				Status: v1alpha1.CruiseControlOperationStatus{CurrentTask: &v1alpha1.CruiseControlTask{
					Operation: tc.operation, State: taskState,
					Parameters: map[string]string{tc.parameter: tc.targets},
				}},
			}
			if !tc.userCreated {
				setClusterControllerOwnerRef(operation, cluster)
			}
			failDelete := tc.wantDeleted
			c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithStatusSubresource(cluster).
				WithObjects(cluster, operation).WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if failDelete {
						return errors.New("delete failed")
					}
					return c.Delete(ctx, obj, opts...)
				},
			}).Build()
			reconcile := func() error {
				require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(cluster), cluster))
				return New(c, c, cluster, &dataKafka{}).cancelDiskOperationsOfRemovedBrokers(context.Background(), logr.Discard())
			}

			if failDelete {
				require.Error(t, reconcile())
				failDelete = false
			}
			require.NoError(t, reconcile())
			require.NoError(t, reconcile())

			err := c.Get(context.Background(), client.ObjectKeyFromObject(operation), &v1alpha1.CruiseControlOperation{})
			require.Equal(t, tc.wantDeleted, client.IgnoreNotFound(err) == nil && err != nil, "get: %v", err)
			if tc.wantState == "" {
				return
			}
			require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(cluster), cluster))
			got := cluster.Status.BrokersState["2"].GracefulActionState.VolumeStates[mount]
			require.Equal(t, tc.wantState, got.CruiseControlVolumeState)
			require.Equal(t, tc.wantDeleted, got.CruiseControlOperationReference == nil)
		})
	}
}
