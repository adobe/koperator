// Copyright © 2022 Cisco Systems, Inc. and/or its affiliates
// Copyright 2025 Adobe. All rights reserved.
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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	mocks "github.com/banzaicloud/koperator/internal/testutil/scalemocks"
	"github.com/banzaicloud/koperator/pkg/scale"
)

func createCCRetryExecutionOperation(createTime time.Time, id string, operation v1alpha1.CruiseControlTaskOperation) *v1alpha1.CruiseControlOperation {
	return &v1alpha1.CruiseControlOperation{
		ObjectMeta: v1.ObjectMeta{
			CreationTimestamp: v1.Time{
				Time: createTime,
			},
		},
		Spec: v1alpha1.CruiseControlOperationSpec{
			ErrorPolicy: v1alpha1.ErrorPolicyRetry,
		},
		Status: v1alpha1.CruiseControlOperationStatus{
			CurrentTask: &v1alpha1.CruiseControlTask{
				ID:        id,
				Operation: operation,
				State:     v1beta1.CruiseControlTaskCompletedWithError,
			},
		},
	}
}

func TestSortOperations(t *testing.T) {
	timeNow := time.Now()
	testCases := []struct {
		testName       string
		ccOperations   []*v1alpha1.CruiseControlOperation
		expectedOutput []*v1alpha1.CruiseControlOperation
	}{
		{
			testName: "creation time",
			ccOperations: []*v1alpha1.CruiseControlOperation{
				createCCRetryExecutionOperation(timeNow.Add(3*time.Second), "1", v1alpha1.OperationAddBroker),
				createCCRetryExecutionOperation(timeNow, "2", v1alpha1.OperationAddBroker),
				createCCRetryExecutionOperation(timeNow.Add(time.Second), "3", v1alpha1.OperationAddBroker),
				createCCRetryExecutionOperation(timeNow.Add(2*time.Second), "4", v1alpha1.OperationAddBroker),
			},
			expectedOutput: []*v1alpha1.CruiseControlOperation{
				createCCRetryExecutionOperation(timeNow, "2", v1alpha1.OperationAddBroker),
				createCCRetryExecutionOperation(timeNow.Add(time.Second), "3", v1alpha1.OperationAddBroker),
				createCCRetryExecutionOperation(timeNow.Add(2*time.Second), "4", v1alpha1.OperationAddBroker),
				createCCRetryExecutionOperation(timeNow.Add(3*time.Second), "1", v1alpha1.OperationAddBroker),
			},
		},
		{
			testName: "mixed",
			ccOperations: []*v1alpha1.CruiseControlOperation{
				createCCRetryExecutionOperation(timeNow.Add(time.Second), "1", v1alpha1.OperationAddBroker),
				createCCRetryExecutionOperation(timeNow.Add(time.Second), "2", v1alpha1.OperationRemoveBroker),
				createCCRetryExecutionOperation(timeNow, "3", v1alpha1.OperationRebalance),
				createCCRetryExecutionOperation(timeNow, "4", v1alpha1.OperationAddBroker),
				createCCRetryExecutionOperation(timeNow, "5", v1alpha1.OperationRemoveBroker),
			},
			expectedOutput: []*v1alpha1.CruiseControlOperation{
				createCCRetryExecutionOperation(timeNow, "4", v1alpha1.OperationAddBroker),
				createCCRetryExecutionOperation(timeNow.Add(time.Second), "1", v1alpha1.OperationAddBroker),
				createCCRetryExecutionOperation(timeNow, "5", v1alpha1.OperationRemoveBroker),
				createCCRetryExecutionOperation(timeNow.Add(time.Second), "2", v1alpha1.OperationRemoveBroker),
				createCCRetryExecutionOperation(timeNow, "3", v1alpha1.OperationRebalance),
			},
		},
		{
			testName: "mixed with remove disks",
			ccOperations: []*v1alpha1.CruiseControlOperation{
				createCCRetryExecutionOperation(timeNow, "1", v1alpha1.OperationAddBroker),
				createCCRetryExecutionOperation(timeNow, "4", v1alpha1.OperationRebalance),
				createCCRetryExecutionOperation(timeNow.Add(2*time.Second), "3", v1alpha1.OperationRemoveDisks),
				createCCRetryExecutionOperation(timeNow.Add(time.Second), "2", v1alpha1.OperationRemoveBroker),
			},
			expectedOutput: []*v1alpha1.CruiseControlOperation{
				createCCRetryExecutionOperation(timeNow, "1", v1alpha1.OperationAddBroker),
				createCCRetryExecutionOperation(timeNow.Add(time.Second), "2", v1alpha1.OperationRemoveBroker),
				createCCRetryExecutionOperation(timeNow.Add(2*time.Second), "3", v1alpha1.OperationRemoveDisks),
				createCCRetryExecutionOperation(timeNow, "4", v1alpha1.OperationRebalance),
			},
		},
	}
	for _, testCase := range testCases {
		sortedCCOperations := sortOperations(testCase.ccOperations)
		sortedRetryOutput := sortedCCOperations[ccOperationRetryExecution]
		assert.Equal(t, sortedRetryOutput, testCase.expectedOutput, "test", testCase.testName)
	}
}

// TestRemoveDisksParamsCurrentlyOnline exercises the re-validation predicate used before retrying a
// stalled OperationRemoveDisks task. The task's brokerid_and_logdirs parameter is a snapshot frozen at
// operation-creation time and replayed unchanged on every retry; if Cruise Control's own view of a
// broker's online log dirs has since diverged from that snapshot (e.g. because Cruise Control restarted
// and rebuilt its state while the request was created), blindly resubmitting the frozen snapshot repeats
// the same permanent rejection forever. This predicate re-checks the snapshot against a freshly fetched
// LogDirsByBroker result so a retry can tell whether Cruise Control's current state still agrees with it.
func TestRemoveDisksParamsCurrentlyOnline(t *testing.T) {
	testCases := []struct {
		testName        string
		params          map[string]string
		logDirsByBroker map[string]map[scale.LogDirState][]string
		expectedValid   bool
	}{
		{
			testName: "all requested log dirs are still online for their broker",
			params: map[string]string{
				scale.ParamBrokerIDAndLogDirs: "0-/kafka-logs2/kafka,1-/kafka-logs2/kafka",
			},
			logDirsByBroker: map[string]map[scale.LogDirState][]string{
				"0": {scale.LogDirStateOnline: {"/kafka-logs1/kafka", "/kafka-logs2/kafka"}},
				"1": {scale.LogDirStateOnline: {"/kafka-logs2/kafka"}},
			},
			expectedValid: true,
		},
		{
			testName: "a requested log dir is no longer online for its broker",
			params: map[string]string{
				scale.ParamBrokerIDAndLogDirs: "0-/kafka-logs2/kafka,1-/kafka-logs2/kafka",
			},
			logDirsByBroker: map[string]map[scale.LogDirState][]string{
				// Broker 0 no longer reports this log dir online (e.g. after a Cruise Control restart
				// reset its view) even though it was online when this snapshot was originally taken.
				"0": {scale.LogDirStateOnline: {"/kafka-logs1/kafka"}},
				"1": {scale.LogDirStateOnline: {"/kafka-logs2/kafka"}},
			},
			expectedValid: false,
		},
		{
			testName: "the broker is entirely absent from Cruise Control's current view",
			params: map[string]string{
				scale.ParamBrokerIDAndLogDirs: "0-/kafka-logs2/kafka",
			},
			logDirsByBroker: map[string]map[scale.LogDirState][]string{},
			expectedValid:   false,
		},
		{
			testName: "a requested log dir is reported offline rather than online",
			params: map[string]string{
				scale.ParamBrokerIDAndLogDirs: "0-/kafka-logs2/kafka",
			},
			logDirsByBroker: map[string]map[scale.LogDirState][]string{
				"0": {scale.LogDirStateOffline: {"/kafka-logs2/kafka"}},
			},
			expectedValid: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.testName, func(t *testing.T) {
			assert.Equal(t, tc.expectedValid, removeDisksParamsCurrentlyOnline(tc.params, tc.logDirsByBroker))
		})
	}
}

// TestGetStatusDoesNotPanicWhenStatusNil exercises the res.Status==nil branch of
// getStatus. On that path statusOperation is always nil (it is only assigned in the
// early-returning statusOperation!=nil branch), so the error-wraps must reference the
// freshly-created operation, not statusOperation. With the bug present this panics with
// a nil-pointer dereference; with the fix it returns a wrapped error.
//
// The scaler returns Status==nil with an empty TaskResult, so updateResult fails parsing
// the (empty) start time and we deterministically reach the buggy error-wrap. createCCOperation
// must succeed first, hence the registered status subresource on a plain fake client.
func TestGetStatusDoesNotPanicWhenStatusNil(t *testing.T) {
	ctrlMock := gomock.NewController(t)
	defer ctrlMock.Finish()

	mockScaler := mocks.NewMockCruiseControlScaler(ctrlMock)
	mockScaler.EXPECT().Status(gomock.Any()).
		Return(scale.StatusTaskResult{Status: nil, TaskResult: &scale.Result{}}, nil)

	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	kafkaCluster := &v1beta1.KafkaCluster{
		ObjectMeta: v1.ObjectMeta{Name: "kafka", Namespace: "default"},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.CruiseControlOperation{}).
		WithObjects(kafkaCluster).Build()
	r := &CruiseControlOperationReconciler{Client: fakeClient, DirectClient: fakeClient, Scheme: scheme, scaler: mockScaler}
	ref := client.ObjectKey{Name: "kafka", Namespace: "default"}

	// With the bug this panics; with the fix it returns a wrapped error.
	_, err := r.getStatus(context.Background(), logr.Discard(), kafkaCluster,
		ref, v1alpha1.CruiseControlOperationList{})
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
}

func teardownCCOperation(cluster *v1beta1.KafkaCluster, name string) *v1alpha1.CruiseControlOperation {
	return &v1alpha1.CruiseControlOperation{
		ObjectMeta: v1.ObjectMeta{
			Name: name, Namespace: cluster.Namespace, Labels: map[string]string{v1beta1.KafkaCRLabelKey: cluster.Name},
			OwnerReferences: []v1.OwnerReference{*v1.NewControllerRef(cluster, v1beta1.GroupVersion.WithKind("KafkaCluster"))},
		},
		Spec: v1alpha1.CruiseControlOperationSpec{ErrorPolicy: v1alpha1.ErrorPolicyRetry},
		Status: v1alpha1.CruiseControlOperationStatus{CurrentTask: &v1alpha1.CruiseControlTask{
			Operation: v1alpha1.OperationAddBroker, Parameters: map[string]string{scale.ParamBrokerID: "1"},
		}},
	}
}

func TestCruiseControlOperationDeletingCluster(t *testing.T) {
	for _, mode := range []string{"retry", "late async status", "late sibling", "stale sibling"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			cluster := deletingSplitCluster()
			op := teardownCCOperation(cluster, "operation")
			scaler := mocks.NewMockCruiseControlScaler(gomock.NewController(t))
			var siblings []*v1alpha1.CruiseControlOperation
			switch mode {
			case "retry":
				op.CurrentTask().ID = "previous-attempt"
				op.CurrentTask().State = v1beta1.CruiseControlTaskCompletedWithError
				op.CurrentTask().Finished = ptrTime(time.Now().Add(-time.Hour))
			case "late async status":
				cluster.DeletionTimestamp, cluster.Finalizers = nil, nil
				scaler.EXPECT().Status(gomock.Any()).Return(scale.StatusTaskResult{TaskResult: &scale.Result{
					TaskID: "status-id", State: v1beta1.CruiseControlTaskInExecution, StartedAt: "Mon, 02 Jan 2006 15:04:05 GMT",
				}}, nil)
			case "late sibling", "stale sibling":
				cluster.DeletionTimestamp, cluster.Finalizers = nil, nil
				op.CurrentTask().Operation = v1alpha1.OperationRebalance
				sibling := teardownCCOperation(cluster, "add-broker")
				if mode == "stale sibling" {
					sibling.OwnerReferences[0].UID = "previous-cluster"
					scaler.EXPECT().RebalanceWithParams(gomock.Any(), op.CurrentTask().Parameters).
						Return(&scale.Result{TaskID: "current-cluster-task", State: v1beta1.CruiseControlTaskInExecution, StartedAt: "Mon, 02 Jan 2006 15:04:05 GMT"}, nil)
				}
				siblings = append(siblings, sibling)
				scaler.EXPECT().Status(gomock.Any()).Return(scale.StatusTaskResult{Status: &scale.CruiseControlStatus{
					AnalyzerReady: true, MonitorReady: true, ExecutorReady: true,
				}}, nil)
				scaler.EXPECT().UserTasks(gomock.Any()).Return(nil, nil)
			}
			objects := []client.Object{op}
			for _, sibling := range siblings {
				objects = append(objects, sibling)
			}
			kube := teardownClient(t, cluster, interceptor.Funcs{}, objects...)
			active := cluster.DeepCopy()
			active.DeletionTimestamp = nil
			cached := interceptor.NewClient(kube, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if got, ok := obj.(*v1beta1.KafkaCluster); ok {
						active.DeepCopyInto(got)
						return nil
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			parentReads := 0
			direct := interceptor.NewClient(kube, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if parent, ok := obj.(*v1beta1.KafkaCluster); ok {
						parentReads++
						if (mode == "late sibling" || mode == "late async status") && parentReads >= 3 {
							parent.DeletionTimestamp = ptrTime(time.Now())
						}
					}
					return nil
				},
			})
			factories := 0
			r := CruiseControlOperationReconciler{
				Client: cached, DirectClient: direct, Scheme: kube.Scheme(),
				ScaleFactory: func(context.Context, *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
					factories++
					return scaler, nil
				},
			}
			key := client.ObjectKeyFromObject(op)
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			if cluster.DeletionTimestamp != nil {
				require.Zero(t, factories)
				require.NoError(t, kube.Get(ctx, key, op))
				require.Empty(t, op.Finalizers)
			}
			var operations v1alpha1.CruiseControlOperationList
			require.NoError(t, kube.List(ctx, &operations))
			require.Len(t, operations.Items, len(objects), "no async Status operation")
		})
	}
}

func TestCruiseControlOperationCleanupWithoutOriginalCluster(t *testing.T) {
	for _, mode := range []string{"deleting", "replaced"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			cluster := deletingSplitCluster()
			op := teardownCCOperation(cluster, "operation")
			op.Finalizers = []string{ccOperationFinalizerGroup, "test.example/hold"}
			op.DeletionTimestamp = ptrTime(time.Now())
			op.CurrentTask().State = v1beta1.CruiseControlTaskInExecution
			op.CurrentTask().ID = "running-id"
			if mode == "replaced" {
				cluster.UID = "replacement"
				cluster.DeletionTimestamp, cluster.Finalizers = nil, nil
			}

			kube := teardownClient(t, cluster, interceptor.Funcs{}, op)
			r := CruiseControlOperationReconciler{
				Client: kube, DirectClient: kube, Scheme: kube.Scheme(),
				ScaleFactory: func(context.Context, *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
					t.Error("must not contact Cruise Control without the original live KafkaCluster")
					return nil, assert.AnError
				},
			}
			key := client.ObjectKeyFromObject(op)
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			require.NoError(t, kube.Get(ctx, key, op))
			require.Equal(t, []string{"test.example/hold"}, op.Finalizers)
		})
	}
}
