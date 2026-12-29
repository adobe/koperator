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

	"emperror.dev/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	ccTypes "github.com/banzaicloud/go-cruise-control/pkg/types"

	apiutil "github.com/banzaicloud/koperator/api/util"
	banzaiv1alpha1 "github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/internal/testutil/scalemocks"
	"github.com/banzaicloud/koperator/pkg/scale"
)

func TestForgetRemovedBrokers(t *testing.T) {
	const (
		idle = ccTypes.ExecutorStateTypeNoTaskInProgress
		busy = ccTypes.ExecutorStateTypeStoppingExecution
	)
	drain := &banzaiv1alpha1.CruiseControlOperation{
		ObjectMeta: metav1.ObjectMeta{Name: "drain", Namespace: "kafka", Labels: apiutil.LabelsForKafka("kafka")},
		Status: banzaiv1alpha1.CruiseControlOperationStatus{CurrentTask: &banzaiv1alpha1.CruiseControlTask{
			Operation:  banzaiv1alpha1.OperationRemoveBroker,
			Parameters: map[string]string{scale.ParamBrokerID: "1"},
		}},
	}
	finishedDrain := drain.DeepCopy()
	finishedDrain.Status.CurrentTask.State = v1beta1.CruiseControlTaskCompleted
	otherOperation := drain.DeepCopy()
	otherOperation.Status.CurrentTask.Operation = banzaiv1alpha1.OperationRebalance
	testCases := []struct {
		name      string
		removed   []int32 // recently removed, according to Cruise Control
		executor  ccTypes.ExecutorStateType
		state     v1beta1.CruiseControlState // of broker 1
		operation *banzaiv1alpha1.CruiseControlOperation
		down      bool
		dropFails bool
		wantDrop  []string
		wantRetry bool
	}{
		{name: "returned broker is dropped", removed: []int32{1}, executor: idle, wantDrop: []string{"1"}},
		{name: "broker that stays removed is never dropped", removed: []int32{7}, executor: idle},
		{name: "only returned brokers are dropped", removed: []int32{1, 7}, executor: idle, wantDrop: []string{"1"}},
		{name: "not while the drain still runs", removed: []int32{1}, executor: busy, wantRetry: true},
		{name: "not while its drain can still run", removed: []int32{1}, executor: idle, operation: drain, wantRetry: true},
		{name: "a finished drain does not count", removed: []int32{1}, executor: idle, operation: finishedDrain, wantDrop: []string{"1"}},
		{name: "an operation that is no drain does not count", removed: []int32{1}, executor: idle, operation: otherOperation, wantDrop: []string{"1"}},
		{name: "not before the removal is cancelled", removed: []int32{1}, executor: idle, state: v1beta1.GracefulDownscaleRunning, wantRetry: true},
		{name: "Cruise Control down", down: true, wantRetry: true},
		{name: "drop fails", removed: []int32{1}, executor: idle, dropFails: true, wantDrop: []string{"1"}, wantRetry: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, v1beta1.AddToScheme(scheme))
			require.NoError(t, banzaiv1alpha1.AddToScheme(scheme))
			cluster := &v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka"},
				Spec:       v1beta1.KafkaClusterSpec{Brokers: []v1beta1.Broker{{Id: 0}, {Id: 1}}},
				Status: v1beta1.KafkaClusterStatus{BrokersState: map[string]v1beta1.BrokerState{
					"1": {GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: tc.state}},
				}},
			}
			objects := []client.Object{cluster}
			if tc.operation != nil {
				objects = append(objects, tc.operation.DeepCopy())
			}
			kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(cluster).Build()

			scaler := scalemocks.NewMockCruiseControlScaler(gomock.NewController(t))
			if tc.down {
				scaler.EXPECT().Status(gomock.Any()).Return(scale.StatusTaskResult{}, errors.New("connection refused"))
			} else {
				scaler.EXPECT().Status(gomock.Any()).Return(scale.StatusTaskResult{State: &ccTypes.StateResult{
					ExecutorState: ccTypes.ExecutorState{State: tc.executor, RecentlyRemovedBrokers: tc.removed},
				}}, nil)
			}
			if tc.wantDrop != nil {
				var err error
				if tc.dropFails {
					err = errors.New("unavailable")
				}
				scaler.EXPECT().DropRecentlyRemovedBrokers(gomock.Any(), tc.wantDrop).Return(err)
			}
			r := &CruiseControlTaskReconciler{
				Client: kube, DirectClient: kube, ScaleFactory: scalemocks.NewMockScaleFactory(scaler),
			}

			// The reconcile itself never fails because of Cruise Control; it only asks to be run again.
			result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
			require.NoError(t, err)
			want := ctrl.Result{}
			if tc.wantRetry {
				want.RequeueAfter = forgetRemovedBrokersRetry
			}
			require.Equal(t, want, result)
		})
	}
}
