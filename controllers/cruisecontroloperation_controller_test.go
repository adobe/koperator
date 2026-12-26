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

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.CruiseControlOperation{}).
		Build()

	r := &CruiseControlOperationReconciler{Client: fakeClient, Scheme: scheme, scaler: mockScaler}

	kafkaCluster := &v1beta1.KafkaCluster{
		ObjectMeta: v1.ObjectMeta{Name: "kafka", Namespace: "default"},
	}
	ref := client.ObjectKey{Name: "kafka", Namespace: "default"}

	// With the bug this panics; with the fix it returns a wrapped error.
	_, err := r.getStatus(context.Background(), logr.Discard(), kafkaCluster,
		ref, v1alpha1.CruiseControlOperationList{})
	if err == nil {
		t.Fatal("expected an error, got nil")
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
