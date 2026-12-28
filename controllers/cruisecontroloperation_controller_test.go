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
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/handler"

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
			testName:      "an empty parameter names no log dir",
			params:        map[string]string{scale.ParamBrokerIDAndLogDirs: ""},
			expectedValid: true,
		},
		{
			testName:      "a broker ID without a log dir is skipped",
			params:        map[string]string{scale.ParamBrokerIDAndLogDirs: "0"},
			expectedValid: true,
		},
		{
			testName: "a log dir that contains a dash",
			params:   map[string]string{scale.ParamBrokerIDAndLogDirs: "0-/kafka-logs-2/kafka"},
			logDirsByBroker: map[string]map[scale.LogDirState][]string{
				"0": {scale.LogDirStateOnline: {"/kafka-logs-2/kafka"}},
			},
			expectedValid: true,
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

	// With the bug this panics; with the fix it returns a wrapped timestamp parse error.
	_, err := r.getStatus(context.Background(), logr.Discard(), kafkaCluster,
		ref, v1alpha1.CruiseControlOperationList{})
	var parseErr *time.ParseError
	require.ErrorAs(t, err, &parseErr)
	require.ErrorContains(t, err, "could not parse user task start time from Cruise Control API")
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

// Otherwise, two operations of a cluster whose Cruise Control hangs can take all turns of the only worker.
func TestOperationWaitsBehindOtherClustersWhenCruiseControlHangs(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, v1beta1.AddToScheme(scheme))
	cluster := &v1beta1.KafkaCluster{ObjectMeta: v1.ObjectMeta{Name: "kafka", Namespace: "default", UID: "uid"}}
	operation := teardownCCOperation(cluster, "add-broker")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, operation).WithStatusSubresource(operation).Build()
	scaler := mocks.NewMockCruiseControlScaler(gomock.NewController(t))
	scaler.EXPECT().Status(gomock.Any()).Return(scale.StatusTaskResult{}, context.DeadlineExceeded)
	r := &CruiseControlOperationReconciler{Client: c, DirectClient: c, Scheme: scheme,
		ScaleFactory: func(context.Context, *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) { return scaler, nil }}

	result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(operation)})
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{RequeueAfter: 10 * time.Second, Priority: new(handler.LowPriority)}, result)
}

func TestCruiseControlOperationDeletingCluster(t *testing.T) {
	for _, mode := range []string{"retry", "late async status", "late sibling", "late stop", "late remove_disks retry", "api error on first lookup", "api error before submit", "not found before submit", "stale sibling"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			cluster := deletingSplitCluster()
			op := teardownCCOperation(cluster, "operation")
			scaler := mocks.NewMockCruiseControlScaler(gomock.NewController(t))
			var siblings []*v1alpha1.CruiseControlOperation
			var clusterDeleted bool
			var clusterLookupErr error
			markClusterDeleted := func(context.Context) {
				clusterDeleted = true
			}
			switch mode {
			case "retry":
				op.CurrentTask().ID = "previous-attempt"
				op.CurrentTask().State = v1beta1.CruiseControlTaskCompletedWithError
				op.CurrentTask().Finished = ptrTime(time.Now().Add(-time.Hour))
			case "late async status":
				cluster.DeletionTimestamp, cluster.Finalizers = nil, nil
				op.Finalizers = []string{ccOperationFinalizerGroup, "test.example/hold"}
				op.DeletionTimestamp = ptrTime(time.Now())
				op.CurrentTask().ID = "running-id"
				op.CurrentTask().State = v1beta1.CruiseControlTaskInExecution
				scaler.EXPECT().Status(gomock.Any()).Do(markClusterDeleted).Return(scale.StatusTaskResult{TaskResult: &scale.Result{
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
				statusCall := scaler.EXPECT().Status(gomock.Any()).Return(scale.StatusTaskResult{Status: &scale.CruiseControlStatus{
					AnalyzerReady: true, MonitorReady: true, ExecutorReady: true,
				}}, nil)
				if mode == "late sibling" {
					statusCall.Do(markClusterDeleted)
				}
				scaler.EXPECT().UserTasks(gomock.Any()).Return(nil, nil)
			case "late stop":
				cluster.DeletionTimestamp, cluster.Finalizers = nil, nil
				op.Finalizers = []string{ccOperationFinalizerGroup, "test.example/hold"}
				op.DeletionTimestamp = ptrTime(time.Now())
				op.CurrentTask().ID = "running-id"
				op.CurrentTask().State = v1beta1.CruiseControlTaskInExecution
				scaler.EXPECT().Status(gomock.Any()).Do(markClusterDeleted).Return(scale.StatusTaskResult{Status: &scale.CruiseControlStatus{
					AnalyzerReady: true, MonitorReady: true, ExecutorReady: true,
				}}, nil)
				scaler.EXPECT().UserTasks(gomock.Any(), "running-id").Return([]*scale.Result{{
					TaskID: "running-id", State: v1beta1.CruiseControlTaskInExecution,
				}}, nil)
			case "late remove_disks retry":
				cluster.DeletionTimestamp, cluster.Finalizers = nil, nil
				op.CurrentTask().Operation = v1alpha1.OperationRemoveDisks
				op.CurrentTask().ID = "previous-attempt"
				op.CurrentTask().State = v1beta1.CruiseControlTaskCompletedWithError
				op.CurrentTask().Finished = ptrTime(time.Now().Add(-time.Hour))
				op.CurrentTask().Parameters = map[string]string{scale.ParamBrokerIDAndLogDirs: "1-/kafka-logs/kafka"}
				scaler.EXPECT().Status(gomock.Any()).Return(scale.StatusTaskResult{Status: &scale.CruiseControlStatus{
					AnalyzerReady: true, MonitorReady: true, ExecutorReady: true,
				}}, nil)
				scaler.EXPECT().UserTasks(gomock.Any(), "previous-attempt").Return(nil, nil)
				scaler.EXPECT().LogDirsByBroker(gomock.Any()).Do(markClusterDeleted).Return(map[string]map[scale.LogDirState][]string{
					"1": {scale.LogDirStateOnline: {"/kafka-logs/kafka"}},
				}, nil)
			case "api error on first lookup":
				cluster.DeletionTimestamp, cluster.Finalizers = nil, nil
				op.Finalizers = []string{ccOperationFinalizerGroup}
				op.DeletionTimestamp = ptrTime(time.Now())
				op.CurrentTask().ID = "running-id"
				op.CurrentTask().State = v1beta1.CruiseControlTaskInExecution
				clusterLookupErr = assert.AnError
			case "api error before submit", "not found before submit":
				cluster.DeletionTimestamp, cluster.Finalizers = nil, nil
				errBeforeSubmit := assert.AnError
				if mode == "not found before submit" {
					errBeforeSubmit = apiErrors.NewNotFound(schema.GroupResource{Group: v1beta1.GroupVersion.Group, Resource: "kafkaclusters"}, cluster.Name)
				}
				scaler.EXPECT().Status(gomock.Any()).Do(func(context.Context) {
					clusterLookupErr = errBeforeSubmit
				}).Return(scale.StatusTaskResult{Status: &scale.CruiseControlStatus{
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
			direct := interceptor.NewClient(kube, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*v1beta1.KafkaCluster); ok && clusterLookupErr != nil {
						return clusterLookupErr
					}
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if parent, ok := obj.(*v1beta1.KafkaCluster); ok && clusterDeleted {
						parent.DeletionTimestamp = ptrTime(time.Now())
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
			result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			if mode == "api error on first lookup" {
				require.ErrorIs(t, err, assert.AnError)
				require.Zero(t, factories, "must not contact Cruise Control")
				require.NoError(t, kube.Get(ctx, key, op))
				require.Contains(t, op.Finalizers, ccOperationFinalizerGroup)
				return
			}
			if mode == "api error before submit" {
				require.ErrorIs(t, err, assert.AnError)
				return
			}
			require.NoError(t, err)
			if mode == "late remove_disks retry" || mode == "not found before submit" {
				require.Positive(t, result.RequeueAfter)
			}
			if cluster.DeletionTimestamp != nil {
				require.Zero(t, factories)
				require.NoError(t, kube.Get(ctx, key, op))
				require.Empty(t, op.Finalizers)
			}
			if mode == "late stop" || mode == "late async status" {
				require.Equal(t, time.Second, result.RequeueAfter)
				require.NoError(t, kube.Get(ctx, key, op))
				require.Contains(t, op.Finalizers, ccOperationFinalizerGroup)
				_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
				require.NoError(t, err)
				require.Equal(t, 1, factories, "next pass must not contact Cruise Control")
				require.NoError(t, kube.Get(ctx, key, op))
				require.Equal(t, []string{"test.example/hold"}, op.Finalizers)
			}
			var operations v1alpha1.CruiseControlOperationList
			require.NoError(t, kube.List(ctx, &operations))
			require.Len(t, operations.Items, len(objects), "no async Status operation")
		})
	}
}

func TestCruiseControlOperationDeletingRunningOperationByClusterMode(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*v1beta1.KafkaCluster)
		wantStop  bool
	}{
		{
			name: "deleting zookeeper parent stops running task and keeps finalizer",
			configure: func(cluster *v1beta1.KafkaCluster) {
				cluster.Spec.KRaftMode = false
			},
			wantStop: true,
		},
		{
			name: "deleting kraft parent with zkAddresses stops running task and keeps finalizer",
			configure: func(cluster *v1beta1.KafkaCluster) {
				cluster.Spec.KRaftMode = true
				cluster.Spec.ZKAddresses = []string{"zk:2181"}
			},
			wantStop: true,
		},
		{
			name: "deleting kraft parent removes finalizer without contacting cruise control",
			configure: func(cluster *v1beta1.KafkaCluster) {
				cluster.Spec.KRaftMode = true
			},
			wantStop: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cluster := deletingSplitCluster()
			tc.configure(cluster)

			op := teardownCCOperation(cluster, "operation")
			op.Finalizers = []string{ccOperationFinalizerGroup, "test.example/hold"}
			op.DeletionTimestamp = ptrTime(time.Now())
			op.CurrentTask().ID = "running-id"
			op.CurrentTask().State = v1beta1.CruiseControlTaskInExecution

			scaler := mocks.NewMockCruiseControlScaler(gomock.NewController(t))
			if tc.wantStop {
				scaler.EXPECT().Status(gomock.Any()).Return(scale.StatusTaskResult{Status: &scale.CruiseControlStatus{
					AnalyzerReady: true, MonitorReady: true, ExecutorReady: true,
				}}, nil)
				scaler.EXPECT().UserTasks(gomock.Any(), "running-id").Return([]*scale.Result{{
					TaskID: "running-id", State: v1beta1.CruiseControlTaskInExecution,
				}}, nil)
				scaler.EXPECT().StopExecution(gomock.Any()).Return(&scale.Result{
					TaskID: "stop-id", State: v1beta1.CruiseControlTaskCompleted, StartedAt: "Mon, 02 Jan 2006 15:04:05 GMT",
				}, nil)
			}

			factories := 0
			kube := teardownClient(t, cluster, interceptor.Funcs{}, op)
			r := CruiseControlOperationReconciler{
				Client: kube, DirectClient: kube, Scheme: kube.Scheme(),
				ScaleFactory: func(context.Context, *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
					factories++
					return scaler, nil
				},
			}

			key := client.ObjectKeyFromObject(op)
			result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			require.NoError(t, kube.Get(ctx, key, op))
			if tc.wantStop {
				require.Equal(t, 1, factories)
				require.Positive(t, result.RequeueAfter)
				require.Contains(t, op.Finalizers, ccOperationFinalizerGroup)
			} else {
				require.Zero(t, factories)
				require.Equal(t, []string{"test.example/hold"}, op.Finalizers)
			}
		})
	}
}

func TestStaleRemoveDisksRetryDoesNotBlockOtherOperations(t *testing.T) {
	now := time.Now()
	readyFinished := v1.Time{Time: now.Add(-time.Hour)}
	notReadyFinished := v1.Time{Time: now}
	startedAt := "Mon, 02 Jan 2006 15:04:05 GMT"

	newCluster := func() *v1beta1.KafkaCluster {
		return &v1beta1.KafkaCluster{
			ObjectMeta: v1.ObjectMeta{Name: "kafka", Namespace: "default"},
		}
	}

	newRetryOp := func(name, taskID string, created time.Time, finished v1.Time, op v1alpha1.CruiseControlTaskOperation, params map[string]string) *v1alpha1.CruiseControlOperation {
		return &v1alpha1.CruiseControlOperation{
			ObjectMeta: v1.ObjectMeta{
				Name:              name,
				Namespace:         "default",
				CreationTimestamp: v1.Time{Time: created},
				Labels:            map[string]string{v1beta1.KafkaCRLabelKey: "kafka"},
			},
			Spec: v1alpha1.CruiseControlOperationSpec{
				ErrorPolicy: v1alpha1.ErrorPolicyRetry,
			},
			Status: v1alpha1.CruiseControlOperationStatus{
				ErrorPolicy: v1alpha1.ErrorPolicyRetry,
				CurrentTask: &v1alpha1.CruiseControlTask{
					ID:         taskID,
					Operation:  op,
					State:      v1beta1.CruiseControlTaskCompletedWithError,
					Finished:   &finished,
					Parameters: params,
				},
			},
		}
	}

	newFirstExecOp := func(name string, created time.Time, op v1alpha1.CruiseControlTaskOperation, params map[string]string) *v1alpha1.CruiseControlOperation {
		return &v1alpha1.CruiseControlOperation{
			ObjectMeta: v1.ObjectMeta{
				Name:              name,
				Namespace:         "default",
				CreationTimestamp: v1.Time{Time: created},
				Labels:            map[string]string{v1beta1.KafkaCRLabelKey: "kafka"},
			},
			Spec: v1alpha1.CruiseControlOperationSpec{
				ErrorPolicy: v1alpha1.ErrorPolicyRetry,
			},
			Status: v1alpha1.CruiseControlOperationStatus{
				ErrorPolicy: v1alpha1.ErrorPolicyRetry,
				CurrentTask: &v1alpha1.CruiseControlTask{
					Operation:  op,
					Parameters: params,
				},
			},
		}
	}

	newReconciler := func(t *testing.T, mockScaler *mocks.MockCruiseControlScaler, objs ...client.Object) (*CruiseControlOperationReconciler, client.Client) {
		t.Helper()
		scheme := runtime.NewScheme()
		require.NoError(t, v1alpha1.AddToScheme(scheme))
		require.NoError(t, v1beta1.AddToScheme(scheme))

		c := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(objs...).
			WithStatusSubresource(&v1alpha1.CruiseControlOperation{}).
			Build()

		return &CruiseControlOperationReconciler{
			Client:       c,
			DirectClient: c,
			Scheme:       scheme,
			ScaleFactory: func(context.Context, *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
				return mockScaler, nil
			},
		}, c
	}

	t.Run("stale remove_disks retry passes to waiting remove_broker", func(t *testing.T) {
		ctrlMock := gomock.NewController(t)
		mockScaler := mocks.NewMockCruiseControlScaler(ctrlMock)

		staleDiskOp := newRetryOp("remove-disks-stale", "disk-task-1", now.Add(-2*time.Minute), readyFinished,
			v1alpha1.OperationRemoveDisks, map[string]string{scale.ParamBrokerIDAndLogDirs: "0-/kafka-logs2/kafka"})
		removeBrokerOp := newFirstExecOp("remove-broker-1", now.Add(-time.Minute),
			v1alpha1.OperationRemoveBroker, map[string]string{"brokerid": "1"})

		r, c := newReconciler(t, mockScaler, newCluster(), staleDiskOp, removeBrokerOp)

		mockScaler.EXPECT().Status(gomock.Any()).Return(scale.StatusTaskResult{
			Status: &scale.CruiseControlStatus{AnalyzerReady: true, MonitorReady: true, ExecutorReady: true},
		}, nil)
		mockScaler.EXPECT().UserTasks(gomock.Any(), "disk-task-1").Return([]*scale.Result{
			{TaskID: "disk-task-1", State: v1beta1.CruiseControlTaskCompletedWithError},
		}, nil)
		mockScaler.EXPECT().LogDirsByBroker(gomock.Any()).Return(map[string]map[scale.LogDirState][]string{
			"0": {scale.LogDirStateOffline: {"/kafka-logs2/kafka"}},
		}, nil)
		mockScaler.EXPECT().RemoveBrokersWithParams(gomock.Any(), removeBrokerOp.CurrentTaskParameters()).Return(&scale.Result{
			TaskID:    "remove-broker-task-1",
			State:     v1beta1.CruiseControlTaskInExecution,
			StartedAt: startedAt,
		}, nil)

		res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(removeBrokerOp)})
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, res)

		var updated v1alpha1.CruiseControlOperation
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(removeBrokerOp), &updated))
		require.Equal(t, "remove-broker-task-1", updated.CurrentTaskID())
		require.Equal(t, v1beta1.CruiseControlTaskInExecution, updated.CurrentTaskState())
	})

	t.Run("stale remove_disks retry passes to ready second retry behind it", func(t *testing.T) {
		ctrlMock := gomock.NewController(t)
		mockScaler := mocks.NewMockCruiseControlScaler(ctrlMock)

		staleDiskOp := newRetryOp("remove-disks-stale", "disk-task-1", now.Add(-3*time.Minute), readyFinished,
			v1alpha1.OperationRemoveDisks, map[string]string{scale.ParamBrokerIDAndLogDirs: "0-/kafka-logs2/kafka"})
		rebalanceRetryOp := newRetryOp("rebalance-retry", "rebalance-task-1", now.Add(-2*time.Minute), readyFinished,
			v1alpha1.OperationRebalance, map[string]string{"dryrun": "false"})
		removeBrokerOp := newFirstExecOp("remove-broker-1", now.Add(-time.Minute),
			v1alpha1.OperationRemoveBroker, map[string]string{"brokerid": "1"})

		r, c := newReconciler(t, mockScaler, newCluster(), staleDiskOp, rebalanceRetryOp, removeBrokerOp)

		mockScaler.EXPECT().Status(gomock.Any()).Return(scale.StatusTaskResult{
			Status: &scale.CruiseControlStatus{AnalyzerReady: true, MonitorReady: true, ExecutorReady: true},
		}, nil)
		mockScaler.EXPECT().UserTasks(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*scale.Result{
			{TaskID: "disk-task-1", State: v1beta1.CruiseControlTaskCompletedWithError},
			{TaskID: "rebalance-task-1", State: v1beta1.CruiseControlTaskCompletedWithError},
		}, nil)
		mockScaler.EXPECT().LogDirsByBroker(gomock.Any()).Return(map[string]map[scale.LogDirState][]string{
			"0": {scale.LogDirStateOffline: {"/kafka-logs2/kafka"}},
		}, nil)
		mockScaler.EXPECT().RebalanceWithParams(gomock.Any(), rebalanceRetryOp.CurrentTaskParameters()).Return(&scale.Result{
			TaskID:    "rebalance-task-2",
			State:     v1beta1.CruiseControlTaskInExecution,
			StartedAt: startedAt,
		}, nil)

		res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(staleDiskOp)})
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, res)

		var updated v1alpha1.CruiseControlOperation
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(rebalanceRetryOp), &updated))
		require.Equal(t, "rebalance-task-2", updated.CurrentTaskID())
		require.Equal(t, v1beta1.CruiseControlTaskInExecution, updated.CurrentTaskState())
	})

	t.Run("stops scanning retry queue at first unready retry after stale remove_disks", func(t *testing.T) {
		ctrlMock := gomock.NewController(t)
		mockScaler := mocks.NewMockCruiseControlScaler(ctrlMock)

		staleDiskOp := newRetryOp("remove-disks-stale", "disk-task-1", now.Add(-4*time.Minute), readyFinished,
			v1alpha1.OperationRemoveDisks, map[string]string{scale.ParamBrokerIDAndLogDirs: "0-/kafka-logs2/kafka"})
		unreadyDiskOp := newRetryOp("remove-disks-unready", "disk-task-2", now.Add(-3*time.Minute), notReadyFinished,
			v1alpha1.OperationRemoveDisks, map[string]string{scale.ParamBrokerIDAndLogDirs: "1-/kafka-logs2/kafka"})
		readyRebalanceOp := newRetryOp("rebalance-ready", "rebalance-task-1", now.Add(-2*time.Minute), readyFinished,
			v1alpha1.OperationRebalance, map[string]string{"dryrun": "false"})
		removeBrokerOp := newFirstExecOp("remove-broker-1", now.Add(-time.Minute),
			v1alpha1.OperationRemoveBroker, map[string]string{"brokerid": "2"})

		r, c := newReconciler(t, mockScaler, newCluster(), staleDiskOp, unreadyDiskOp, readyRebalanceOp, removeBrokerOp)

		mockScaler.EXPECT().Status(gomock.Any()).Return(scale.StatusTaskResult{
			Status: &scale.CruiseControlStatus{AnalyzerReady: true, MonitorReady: true, ExecutorReady: true},
		}, nil)
		mockScaler.EXPECT().UserTasks(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]*scale.Result{
			{TaskID: "disk-task-1", State: v1beta1.CruiseControlTaskCompletedWithError},
			{TaskID: "disk-task-2", State: v1beta1.CruiseControlTaskCompletedWithError},
			{TaskID: "rebalance-task-1", State: v1beta1.CruiseControlTaskCompletedWithError},
		}, nil)
		mockScaler.EXPECT().LogDirsByBroker(gomock.Any()).Return(map[string]map[scale.LogDirState][]string{
			"0": {scale.LogDirStateOffline: {"/kafka-logs2/kafka"}},
			"1": {scale.LogDirStateOnline: {"/kafka-logs2/kafka"}},
		}, nil)
		// Must not skip over unreadyDiskOp to run readyRebalanceOp; falls through to first-execution remove_broker.
		mockScaler.EXPECT().RemoveBrokersWithParams(gomock.Any(), removeBrokerOp.CurrentTaskParameters()).Return(&scale.Result{
			TaskID:    "remove-broker-task-2",
			State:     v1beta1.CruiseControlTaskInExecution,
			StartedAt: startedAt,
		}, nil)

		res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(staleDiskOp)})
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, res)

		var updated v1alpha1.CruiseControlOperation
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(removeBrokerOp), &updated))
		require.Equal(t, "remove-broker-task-2", updated.CurrentTaskID())
	})

	t.Run("only stale remove_disks retry requeues without executing", func(t *testing.T) {
		ctrlMock := gomock.NewController(t)
		mockScaler := mocks.NewMockCruiseControlScaler(ctrlMock)

		staleDiskOp := newRetryOp("remove-disks-stale", "disk-task-1", now.Add(-2*time.Minute), readyFinished,
			v1alpha1.OperationRemoveDisks, map[string]string{scale.ParamBrokerIDAndLogDirs: "0-/kafka-logs2/kafka"})

		r, _ := newReconciler(t, mockScaler, newCluster(), staleDiskOp)

		mockScaler.EXPECT().Status(gomock.Any()).Return(scale.StatusTaskResult{
			Status: &scale.CruiseControlStatus{AnalyzerReady: true, MonitorReady: true, ExecutorReady: true},
		}, nil)
		mockScaler.EXPECT().UserTasks(gomock.Any(), "disk-task-1").Return([]*scale.Result{
			{TaskID: "disk-task-1", State: v1beta1.CruiseControlTaskCompletedWithError},
		}, nil)
		mockScaler.EXPECT().LogDirsByBroker(gomock.Any()).Return(map[string]map[scale.LogDirState][]string{
			"0": {scale.LogDirStateOffline: {"/kafka-logs2/kafka"}},
		}, nil)

		res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(staleDiskOp)})
		require.NoError(t, err)
		require.Equal(t, time.Duration(defaultRequeueIntervalInSeconds)*time.Second, res.RequeueAfter)
	})
}

func TestCruiseControlOperationOnlyOwnerStopsDeletingOperation(t *testing.T) {
	ctx := t.Context()
	cluster := deletingSplitCluster()
	cluster.DeletionTimestamp, cluster.Finalizers = nil, nil

	deletingOp := teardownCCOperation(cluster, "deleting-op")
	deletingOp.Finalizers = []string{ccOperationFinalizerGroup, "test.example/hold"}
	deletingOp.DeletionTimestamp = ptrTime(time.Now())
	deletingOp.CurrentTask().ID = "running-id"
	deletingOp.CurrentTask().State = v1beta1.CruiseControlTaskInExecution

	otherOp := teardownCCOperation(cluster, "other-op")
	otherOp.CurrentTask().Operation = v1alpha1.OperationAddBroker
	otherOp.CurrentTask().State = ""

	scaler := mocks.NewMockCruiseControlScaler(gomock.NewController(t))
	scaler.EXPECT().Status(gomock.Any()).Return(scale.StatusTaskResult{Status: &scale.CruiseControlStatus{
		AnalyzerReady: true, MonitorReady: true, ExecutorReady: true,
	}}, nil)
	scaler.EXPECT().UserTasks(gomock.Any(), "running-id").Return([]*scale.Result{{
		TaskID: "running-id", State: v1beta1.CruiseControlTaskInExecution,
	}}, nil)

	kube := teardownClient(t, cluster, interceptor.Funcs{}, deletingOp, otherOp)
	r := CruiseControlOperationReconciler{
		Client: kube, DirectClient: kube, Scheme: kube.Scheme(),
		ScaleFactory: mocks.NewMockScaleFactory(scaler),
	}

	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(otherOp)})
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
}

func TestCruiseControlOperationCleanupWithoutOriginalCluster(t *testing.T) {
	for _, mode := range []string{"deleting", "replaced", "missing"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			cluster := deletingSplitCluster()
			op := teardownCCOperation(cluster, "operation")
			op.Finalizers = []string{ccOperationFinalizerGroup, "test.example/hold"}
			op.DeletionTimestamp = ptrTime(time.Now())
			op.CurrentTask().State = v1beta1.CruiseControlTaskInExecution
			op.CurrentTask().ID = "running-id"
			switch mode {
			case "replaced":
				cluster.UID = "replacement"
				cluster.DeletionTimestamp, cluster.Finalizers = nil, nil
			case "missing":
				cluster.Name = "unrelated"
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
			result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			require.Zero(t, result.RequeueAfter)
			require.NoError(t, kube.Get(ctx, key, op))
			require.Equal(t, []string{"test.example/hold"}, op.Finalizers)
		})
	}
}

func TestGetStatusIgnoresRunningAsyncStatusOfOldClusterUID(t *testing.T) {
	ctx := t.Context()
	cluster := deletingSplitCluster()
	cluster.DeletionTimestamp, cluster.Finalizers = nil, nil

	oldCluster := cluster.DeepCopy()
	oldCluster.UID = "previous-cluster"
	staleStatusOp := teardownCCOperation(oldCluster, "old-status-op")
	staleStatusOp.CurrentTask().Operation = v1alpha1.OperationStatus
	staleStatusOp.CurrentTask().ID = "old-status-task-id"
	staleStatusOp.CurrentTask().State = v1beta1.CruiseControlTaskInExecution

	scaler := mocks.NewMockCruiseControlScaler(gomock.NewController(t))
	wantStatus := &scale.CruiseControlStatus{AnalyzerReady: true, MonitorReady: true, ExecutorReady: true}
	// If getStatus erroneously matched staleStatusOp, it would call StatusTask("old-status-task-id") instead of Status().
	scaler.EXPECT().Status(gomock.Any()).Return(scale.StatusTaskResult{Status: wantStatus}, nil)

	kube := teardownClient(t, cluster, interceptor.Funcs{}, staleStatusOp)
	r := &CruiseControlOperationReconciler{Client: kube, DirectClient: kube, Scheme: kube.Scheme(), scaler: scaler}
	got, err := r.getStatus(ctx, logr.Discard(), cluster, client.ObjectKeyFromObject(cluster),
		v1alpha1.CruiseControlOperationList{Items: []v1alpha1.CruiseControlOperation{*staleStatusOp}})
	require.NoError(t, err)
	require.Equal(t, *wantStatus, got)
}
