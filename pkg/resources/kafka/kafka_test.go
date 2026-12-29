// Copyright © 2020 Cisco Systems, Inc. and/or its affiliates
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

package kafka

import (
	"context"
	"reflect"
	"testing"
	"time"

	"emperror.dev/errors"
	ccTypes "github.com/banzaicloud/go-cruise-control/pkg/types"
	"github.com/banzaicloud/k8s-objectmatcher/patch"
	"github.com/go-logr/logr"
	"github.com/onsi/gomega"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	controllerMocks "github.com/banzaicloud/koperator/internal/testutil/scalemocks"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	"github.com/banzaicloud/koperator/pkg/resources"
	"github.com/banzaicloud/koperator/pkg/resources/kafka/mocks"
	"github.com/banzaicloud/koperator/pkg/scale"
	"github.com/banzaicloud/koperator/pkg/util"
)

type PvcTestCase struct {
	testName                   string
	brokersDesiredPvcs         map[string][]*corev1.PersistentVolumeClaim
	existingPvcs               []*corev1.PersistentVolumeClaim
	kafkaClusterSpec           v1beta1.KafkaClusterSpec
	kafkaClusterStatus         v1beta1.KafkaClusterStatus
	expectedDiskRemovalPending bool
	expectedError              bool
	expectedErrorMsg           string
	expectedDeletePvc          bool
	expectedCreatePvc          bool
	expectedVolumeState        map[string]v1beta1.CruiseControlVolumeState
}

func TestUpdateBrokerPodLabelsReadsLivePodViaDirectClient(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1beta1.AddToScheme(scheme))

	cluster := &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "kafka",
			UID:       types.UID("cluster-uid"),
		},
	}
	currentPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "test-cluster-0-abc",
			Namespace:       cluster.Namespace,
			UID:             types.UID("pod-uid-1"),
			ResourceVersion: "77",
			Labels: map[string]string{
				v1beta1.BrokerIdLabelKey: "0",
				"keep-me":                "same",
				"remove-me":              "gone",
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "kafka", Image: "kafka:v1"}}},
	}
	desiredPod := currentPod.DeepCopy()
	desiredPod.Labels["added"] = "v2"
	delete(desiredPod.Labels, "remove-me")

	staleCachedPod := currentPod.DeepCopy()
	liveDirectPod := currentPod.DeepCopy()
	liveDirectPod.ResourceVersion = "88"

	updateCalled := false
	cachedClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(cluster, staleCachedPod).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.UpdateOption) error {
				updateCalled = true
				return nil
			},
		}).Build()
	directClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(cluster, liveDirectPod).Build()

	r := New(cachedClient, directClient, cluster, &kafkaclient.MockedProvider{})
	err := r.updateBrokerPodLabels(logr.Discard(), desiredPod, currentPod, []byte(`{"metadata":{"labels":{"added":"v2","remove-me":null}}}`))
	require.ErrorAs(t, err, &errorfactory.ResourceNotReady{})
	require.False(t, updateCalled, "Update must not be called when DirectClient sees a newer ResourceVersion than the cached Client")
}

func TestReconcileClearsKRaftBootstrapStatus(t *testing.T) {
	brokerRoles := []string{v1beta1.BrokerNodeProcessRole}
	controllerRoles := []string{v1beta1.ControllerNodeProcessRole}
	combinedRoles := []string{v1beta1.BrokerNodeProcessRole, v1beta1.ControllerNodeProcessRole}
	testCases := []struct {
		name        string
		kraftMode   bool
		brokerGroup string
		groupRoles  []string
		inlineRoles []string
		wantReset   bool
		updateFails bool
	}{
		{name: "persists reset when KRaft is disabled", wantReset: true},
		{name: "returns status update failure", wantReset: true, updateFails: true},
		{name: "resets KRaft with no brokers", kraftMode: true, wantReset: true},
		{name: "resets KRaft without controller roles", kraftMode: true, brokerGroup: "brokerGroup", groupRoles: brokerRoles, wantReset: true},
		{name: "returns KRaft reset failure", kraftMode: true, brokerGroup: "brokerGroup", groupRoles: brokerRoles, wantReset: true, updateFails: true},
		{name: "preserves KRaft with controller group brokers", kraftMode: true, brokerGroup: "controllerGroup", groupRoles: controllerRoles},
		{name: "resets when KRaft is disabled despite controller roles", brokerGroup: "controllerGroup", groupRoles: controllerRoles, wantReset: true},
		{name: "preserves KRaft with renamed controller group", kraftMode: true, brokerGroup: "metadataNodes", groupRoles: controllerRoles},
		{name: "resets KRaft with misleading controller group name", kraftMode: true, brokerGroup: "controllerGroup", groupRoles: brokerRoles, wantReset: true},
		{name: "preserves KRaft with inline controller", kraftMode: true, inlineRoles: controllerRoles},
		{name: "preserves KRaft with inline combined node", kraftMode: true, inlineRoles: combinedRoles},
		{name: "preserves KRaft with merged controller role", kraftMode: true, brokerGroup: "brokerGroup", groupRoles: brokerRoles, inlineRoles: controllerRoles},
		{name: "resets KRaft with inline broker-only node", kraftMode: true, inlineRoles: brokerRoles, wantReset: true},
	}
	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			require.NoError(t, v1alpha1.AddToScheme(scheme))
			require.NoError(t, v1beta1.AddToScheme(scheme))
			cluster := &v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "kafka"},
				Spec: v1beta1.KafkaClusterSpec{
					KRaftMode:          tt.kraftMode,
					BrokerConfigGroups: map[string]v1beta1.BrokerConfig{},
				},
				Status: v1beta1.KafkaClusterStatus{KRaftDynamicQuorumBootstrapped: true},
			}
			if tt.brokerGroup != "" {
				cluster.Spec.BrokerConfigGroups[tt.brokerGroup] = v1beta1.BrokerConfig{Roles: tt.groupRoles}
			}
			if tt.brokerGroup != "" || tt.inlineRoles != nil {
				broker := v1beta1.Broker{Id: 0, BrokerConfigGroup: tt.brokerGroup}
				if tt.inlineRoles != nil {
					broker.BrokerConfig = &v1beta1.BrokerConfig{Roles: tt.inlineRoles}
				}
				cluster.Spec.Brokers = []v1beta1.Broker{broker}
			}
			updateErr := errors.New("status update failed")
			stopErr := errors.New("stop after status reset")
			resetAttempted := false
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithStatusSubresource(cluster).WithObjects(cluster).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if _, ok := obj.(*corev1.ConfigMap); ok {
							return stopErr
						}
						return c.Create(ctx, obj, opts...)
					},
					SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						if kc, ok := obj.(*v1beta1.KafkaCluster); ok && subResource == "status" && !kc.Status.KRaftDynamicQuorumBootstrapped {
							resetAttempted = true
							if tt.updateFails {
								return updateErr
							}
						}
						return c.SubResource(subResource).Update(ctx, obj, opts...)
					},
				}).Build()
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

			provider := &kafkaclient.MockedProvider{}
			if !tt.updateFails && len(cluster.Spec.Brokers) == 0 {
				kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(context.Background(), c, cluster)
				require.NoError(t, err)
				provider.On("NewFromCluster", mock.Anything, cluster).Return(kafkaClient, closeClient, stopErr).Once()
			}
			r := New(c, c, cluster, provider)
			err := r.Reconcile(logr.Discard())
			require.Error(t, err)
			require.Equal(t, tt.wantReset, resetAttempted)
			if tt.updateFails {
				assert.ErrorContains(t, err, "could not update KRaftDynamicQuorumBootstrapped status")
				assert.ErrorIs(t, err, updateErr)
				provider.AssertNotCalled(t, "NewFromCluster", mock.Anything, cluster)
			} else {
				assert.ErrorContains(t, err, stopErr.Error())
				provider.AssertExpectations(t)
			}

			stored := &v1beta1.KafkaCluster{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), stored))
			assert.Equal(t, !tt.wantReset || tt.updateFails, stored.Status.KRaftDynamicQuorumBootstrapped)
		})
	}
}

func TestGetBrokersWithPendingOrRunningCCTask(t *testing.T) {
	testCases := []struct {
		testName     string
		kafkaCluster v1beta1.KafkaCluster
		expectedIDs  []int32
	}{
		{
			testName: "pending and running CC rebalance tasks",
			kafkaCluster: v1beta1.KafkaCluster{
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{
						{
							Id: 0,
						},
						{
							Id: 1,
						},
						{
							Id: 2,
						},
						{
							Id: 4,
						},
					},
				},
				Status: v1beta1.KafkaClusterStatus{
					BrokersState: map[string]v1beta1.BrokerState{
						"0": {
							GracefulActionState: v1beta1.GracefulActionState{
								CruiseControlState:              v1beta1.GracefulDownscaleRunning,
								CruiseControlOperationReference: &corev1.LocalObjectReference{Name: "test-ccopref"},
							},
						},
						"1": {
							GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleSucceeded,
								VolumeStates: map[string]v1beta1.VolumeState{
									"/path1": {
										CruiseControlVolumeState:        v1beta1.GracefulDiskRebalanceRunning,
										CruiseControlOperationReference: &corev1.LocalObjectReference{Name: "test-ccopref"},
									}}},
						},
						"2": {
							GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleSucceeded,
								VolumeStates: map[string]v1beta1.VolumeState{
									"/path1": {
										CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceRequired,
									}}},
						},
						"3": {
							GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleRequired},
						},
						"4": {
							GracefulActionState: v1beta1.GracefulActionState{
								CruiseControlState: v1beta1.GracefulDownscaleRunning,
							},
						},
					},
				},
			},
			expectedIDs: []int32{0, 1, 2},
		},
		{
			testName: "no pending or running CC upscale tasks",
			kafkaCluster: v1beta1.KafkaCluster{
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{
						{
							Id: 0,
						},
						{
							Id: 1,
						},
						{
							Id: 2,
						},
					},
				},
				Status: v1beta1.KafkaClusterStatus{
					BrokersState: map[string]v1beta1.BrokerState{
						"0": {
							GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleSucceeded},
						},
						"1": {
							GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleSucceeded},
						},
						"2": {
							GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleSucceeded},
						},
						"3": {
							GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleRequired},
						},
					},
				},
			},
		},
		{
			testName: "pending and running CC upscale tasks",
			kafkaCluster: v1beta1.KafkaCluster{
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{
						{
							Id: 0,
						},
						{
							Id: 1,
						},
						{
							Id: 2,
						},
						{
							Id: 4,
						},
					},
				},
				Status: v1beta1.KafkaClusterStatus{
					BrokersState: map[string]v1beta1.BrokerState{
						"0": {
							GracefulActionState: v1beta1.GracefulActionState{
								CruiseControlState:              v1beta1.GracefulUpscaleRunning,
								CruiseControlOperationReference: &corev1.LocalObjectReference{Name: "test-ccopref"},
							},
						},
						"1": {
							GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleRunning},
						},
						"2": {
							GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleRequired},
						},
						"3": {
							GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleRequired},
						},
						"4": {
							GracefulActionState: v1beta1.GracefulActionState{
								CruiseControlState: v1beta1.GracefulUpscaleRunning,
							},
						},
					},
				},
			},
			expectedIDs: []int32{0, 2},
		},
		{
			testName: "no pending or running CC downscale tasks",
			kafkaCluster: v1beta1.KafkaCluster{
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{
						{
							Id: 0,
						},
						{
							Id: 1,
						},
						{
							Id: 2,
						},
					},
				},
				Status: v1beta1.KafkaClusterStatus{
					BrokersState: map[string]v1beta1.BrokerState{
						"0": {
							GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleSucceeded},
						},
						"1": {
							GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleSucceeded},
						},
						"2": {
							GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleSucceeded},
						},
						"3": {
							GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleRequired},
						},
					},
				},
			},
		},
		{
			testName: "pending and running CC downscale tasks",
			kafkaCluster: v1beta1.KafkaCluster{
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{
						{
							Id: 0,
						},
						{
							Id: 1,
						},
						{
							Id: 2,
						},
						{
							Id: 3,
						},
						{
							Id: 4,
						},
					},
				},
				Status: v1beta1.KafkaClusterStatus{
					BrokersState: map[string]v1beta1.BrokerState{
						"0": {
							GracefulActionState: v1beta1.GracefulActionState{
								CruiseControlState:              v1beta1.GracefulDownscaleRunning,
								CruiseControlOperationReference: &corev1.LocalObjectReference{Name: "test-ccopref"},
							},
						},
						"1": {
							GracefulActionState: v1beta1.GracefulActionState{
								CruiseControlState:              v1beta1.GracefulDownscaleRunning,
								CruiseControlOperationReference: &corev1.LocalObjectReference{Name: "test-ccopref"},
							},
						},
						"2": {
							GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleRequired},
						},
						"3": {
							GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleRequired},
						},
						"4": {
							GracefulActionState: v1beta1.GracefulActionState{
								CruiseControlState:              v1beta1.GracefulDownscaleRunning,
								CruiseControlOperationReference: &corev1.LocalObjectReference{Name: "test-ccopref"},
							},
						},
					},
				},
			},
			expectedIDs: []int32{0, 1, 2, 3, 4},
		},
		{
			testName: "no pending or running CC rebalance tasks",
			kafkaCluster: v1beta1.KafkaCluster{
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{
						{
							Id: 0,
						},
						{
							Id: 1,
						},
						{
							Id: 2,
						},
					},
				},
				Status: v1beta1.KafkaClusterStatus{
					BrokersState: map[string]v1beta1.BrokerState{
						"0": {
							GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleSucceeded,
								VolumeStates: map[string]v1beta1.VolumeState{
									"/path1": {
										CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded,
									}}},
						},
						"1": {
							GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleSucceeded},
						},
						"2": {
							GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleSucceeded},
						},
						"3": {
							GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleRequired},
						},
					},
				},
			},
		},
	}

	//t.Parallel()

	for _, test := range testCases {
		test := test

		t.Run(test.testName, func(t *testing.T) {
			actual := GetBrokersWithPendingOrRunningCCTask(&test.kafkaCluster)

			if !reflect.DeepEqual(actual, test.expectedIDs) {
				t.Error("Expected:", test.expectedIDs, ", got:", actual)
			}
		})
	}
}

//nolint:funlen
func TestReorderBrokers(t *testing.T) {
	testCases := []struct {
		testName                 string
		brokerPods               corev1.PodList
		brokersPVC               corev1.PersistentVolumeClaimList
		desiredBrokers           []v1beta1.Broker
		brokersState             map[string]v1beta1.BrokerState
		controllerBrokerID       int32
		brokerOnlyNodes          map[string]bool
		expectedReorderedBrokers []v1beta1.Broker
	}{
		{
			testName: "separate KRaft controllers: the active one is the last controller, before the brokers",
			brokerPods: corev1.PodList{
				Items: []corev1.Pod{
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "0"}}},
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "1"}}},
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "100"}}},
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "101"}}},
				},
			},
			desiredBrokers: []v1beta1.Broker{{Id: 100}, {Id: 0}, {Id: 1}, {Id: 101}, {Id: 102}},
			brokersState: map[string]v1beta1.BrokerState{
				"0": {}, "1": {}, "100": {}, "101": {}, "102": {},
			},
			controllerBrokerID: 0,
			brokerOnlyNodes:    map[string]bool{"100": true, "101": true, "102": true},
			// 102 has no pod, so it comes first.
			expectedReorderedBrokers: []v1beta1.Broker{{Id: 102}, {Id: 1}, {Id: 0}, {Id: 100}, {Id: 101}},
		},
		{
			testName: "all broker pods are up an running with no controller broker",
			brokerPods: corev1.PodList{
				Items: []corev1.Pod{
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "0"}}},
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "1"}}},
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "2"}}},
				},
			},
			desiredBrokers: []v1beta1.Broker{
				{Id: 0},
				{Id: 1},
				{Id: 2},
			},
			brokersState: map[string]v1beta1.BrokerState{
				"0": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"1": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"2": {ConfigurationState: v1beta1.ConfigOutOfSync},
			},
			controllerBrokerID: -1, // no controller broker
			expectedReorderedBrokers: []v1beta1.Broker{
				{Id: 0},
				{Id: 1},
				{Id: 2},
			},
		},
		{
			testName: "all broker pods are up an running with controller broker",
			brokerPods: corev1.PodList{
				Items: []corev1.Pod{
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "0"}}},
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "1"}}},
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "2"}}},
				},
			},
			desiredBrokers: []v1beta1.Broker{
				{Id: 0},
				{Id: 1},
				{Id: 2},
			},
			brokersState: map[string]v1beta1.BrokerState{
				"0": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"1": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"2": {ConfigurationState: v1beta1.ConfigOutOfSync},
			},
			controllerBrokerID: 1,
			expectedReorderedBrokers: []v1beta1.Broker{
				{Id: 0},
				{Id: 2},
				{Id: 1}, // controller broker should be last
			},
		},
		{
			testName: "some missing broker pods",
			brokerPods: corev1.PodList{
				Items: []corev1.Pod{
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "0"}}},
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "1"}}},
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "2"}}},
				},
			},
			desiredBrokers: []v1beta1.Broker{
				{Id: 0},
				{Id: 1},
				{Id: 2},
				{Id: 3},
				{Id: 4},
			},
			brokersState: map[string]v1beta1.BrokerState{
				"0": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"1": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"2": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"3": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"4": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"5": {
					ConfigurationState:  v1beta1.ConfigInSync,
					GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleRequired}},
			},
			controllerBrokerID: 1,
			expectedReorderedBrokers: []v1beta1.Broker{
				{Id: 3}, // broker pod 3 missing thus should have higher prio
				{Id: 4}, // broker pod 4 missing thus should have higher prio
				{Id: 0},
				{Id: 2},
				{Id: 1}, // controller broker should be last
			},
		},
		{
			testName: "some missing broker pods and newly added brokers",
			brokerPods: corev1.PodList{
				Items: []corev1.Pod{
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "0"}}},
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "1"}}},
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "2"}}},
				},
			},
			desiredBrokers: []v1beta1.Broker{
				{Id: 0},
				{Id: 1},
				{Id: 2},
				{Id: 3},
				{Id: 4},
				{Id: 6}, // Kafka cluster upscaled by adding broker 6 to it
			},
			brokersState: map[string]v1beta1.BrokerState{
				"0": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"1": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"2": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"3": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"4": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"5": {
					ConfigurationState:  v1beta1.ConfigInSync,
					GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleRequired}},
			},
			controllerBrokerID: 1,
			expectedReorderedBrokers: []v1beta1.Broker{
				{Id: 6}, // broker 6 is newly added thus should have the highest prio
				{Id: 3}, // broker pod 3 missing thus should have higher prio
				{Id: 4}, // broker pod 4 missing thus should have higher prio
				{Id: 0},
				{Id: 2},
				{Id: 1}, // controller broker should be last
			},
		},
		{
			testName: "some missing broker pods, newly added brokers, and missing bokers with pvc and incomplete downscale operation",
			brokerPods: corev1.PodList{
				Items: []corev1.Pod{
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "0"}}},
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "1"}}},
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "2"}}},
				},
			},
			brokersPVC: corev1.PersistentVolumeClaimList{
				TypeMeta: metav1.TypeMeta{},
				ListMeta: metav1.ListMeta{},
				Items: []corev1.PersistentVolumeClaim{
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "5"}},
						Status: corev1.PersistentVolumeClaimStatus{
							Phase: corev1.ClaimBound,
						},
					},
				},
			},
			desiredBrokers: []v1beta1.Broker{
				{Id: 0},
				{Id: 1},
				{Id: 2},
				{Id: 3},
				{Id: 4},
				{Id: 6}, // Kafka cluster upscaled by adding broker 6 to it
			},
			brokersState: map[string]v1beta1.BrokerState{
				"0": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"1": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"2": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"3": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"4": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"5": {
					ConfigurationState:  v1beta1.ConfigInSync,
					GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleRequired},
					ConfigurationBackup: "H4sIAAxcrGIAA6tWykxRsjKt5QIAiMWU3gkAAAA=",
				}},
			controllerBrokerID: 1,
			expectedReorderedBrokers: []v1beta1.Broker{
				{Id: 5}, // broker pod 5 missing and there is incomplete downscale operation thus should have highest prio
				{Id: 6}, // broker 6 is newly added thus should have higher prio
				{Id: 3}, // broker pod 3 missing thus should have higher prio
				{Id: 4}, // broker pod 4 missing thus should have higher prio
				{Id: 0},
				{Id: 2},
				{Id: 1}, // controller broker should be last
			},
		},
		{
			testName: "some missing broker pods, newly added brokers, and missing bokers without pvc and incomplete downscale operation",
			brokerPods: corev1.PodList{
				Items: []corev1.Pod{
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "0"}}},
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "1"}}},
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "2"}}},
				},
			},
			desiredBrokers: []v1beta1.Broker{
				{Id: 0},
				{Id: 1},
				{Id: 2},
				{Id: 3},
				{Id: 4},
				{Id: 6}, // Kafka cluster upscaled by adding broker 6 to it
			},
			brokersState: map[string]v1beta1.BrokerState{
				"0": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"1": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"2": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"3": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"4": {ConfigurationState: v1beta1.ConfigOutOfSync},
				"5": {
					ConfigurationState:  v1beta1.ConfigInSync,
					GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleRequired},
					ConfigurationBackup: "H4sIAAxcrGIAA6tWykxRsjKt5QIAiMWU3gkAAAA=",
				}},
			controllerBrokerID: 1,
			expectedReorderedBrokers: []v1beta1.Broker{
				{Id: 6}, // broker 6 is newly added thus should have higher prio
				{Id: 3}, // broker pod 3 missing thus should have higher prio
				{Id: 4}, // broker pod 4 missing thus should have higher prio
				{Id: 0},
				{Id: 2},
				{Id: 1}, // controller broker should be last
			},
		},
		{
			testName: "failed and never-started Pending pods prioritized ahead of healthy brokers",
			desiredBrokers: []v1beta1.Broker{
				{Id: 0},
				{Id: 1},
				{Id: 2},
				{Id: 3},
				{Id: 4},
			},
			controllerBrokerID: 2,
			brokersState: map[string]v1beta1.BrokerState{
				"0": {},
				"1": {},
				"2": {},
				"3": {},
				"4": {},
			},
			brokerPods: corev1.PodList{
				Items: []corev1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "0"}},
						Status:     corev1.PodStatus{Phase: corev1.PodRunning},
					},
					{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "1"}},
						Status:     corev1.PodStatus{Phase: corev1.PodPending},
					},
					{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "2"}},
						Status:     corev1.PodStatus{Phase: corev1.PodFailed},
					},
					{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "3"}},
						Status:     corev1.PodStatus{Phase: corev1.PodRunning},
					},
				},
			},
			expectedReorderedBrokers: []v1beta1.Broker{
				{Id: 4}, // missing pod first
				{Id: 1}, // never-started Pending pod before healthy brokers
				{Id: 2}, // failed controller pod before healthy brokers
				{Id: 0}, // healthy non-controller
				{Id: 3}, // healthy non-controller
			},
		},
		{
			testName: "failed pod of removed broker with incomplete downscale is restored from backup",
			brokerPods: corev1.PodList{
				Items: []corev1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "0"}},
						Status:     corev1.PodStatus{Phase: corev1.PodRunning},
					},
					{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "5"}},
						Status:     corev1.PodStatus{Phase: corev1.PodFailed},
					},
				},
			},
			brokersPVC: corev1.PersistentVolumeClaimList{
				Items: []corev1.PersistentVolumeClaim{
					{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "5"}},
						Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
					},
				},
			},
			desiredBrokers: []v1beta1.Broker{{Id: 0}},
			brokersState: map[string]v1beta1.BrokerState{
				"0": {ConfigurationState: v1beta1.ConfigInSync},
				"5": {
					ConfigurationState:  v1beta1.ConfigInSync,
					GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleRunning},
					ConfigurationBackup: "H4sIAAxcrGIAA6tWykxRsjKt5QIAiMWU3gkAAAA=",
				},
			},
			controllerBrokerID: -1,
			expectedReorderedBrokers: []v1beta1.Broker{
				{Id: 5},
				{Id: 0},
			},
		},
		{
			testName: "broker re-added to spec while GracefulDownscaleRequired with unhealthy pod appears once with spec config",
			brokerPods: corev1.PodList{
				Items: []corev1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "0"}},
						Status:     corev1.PodStatus{Phase: corev1.PodRunning},
					},
					{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "5"}},
						Status:     corev1.PodStatus{Phase: corev1.PodFailed},
					},
				},
			},
			brokersPVC: corev1.PersistentVolumeClaimList{
				Items: []corev1.PersistentVolumeClaim{
					{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "5"}},
						Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
					},
				},
			},
			desiredBrokers: []v1beta1.Broker{
				{Id: 0},
				{Id: 5, ReadOnlyConfig: "min.insync.replicas=2"},
			},
			brokersState: map[string]v1beta1.BrokerState{
				"0": {ConfigurationState: v1beta1.ConfigInSync},
				"5": {
					ConfigurationState:  v1beta1.ConfigInSync,
					GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleRequired},
					ConfigurationBackup: "H4sIAAxcrGIAA6tWykxRsjKt5QIAiMWU3gkAAAA=",
				},
			},
			controllerBrokerID: -1,
			expectedReorderedBrokers: []v1beta1.Broker{
				{Id: 5, ReadOnlyConfig: "min.insync.replicas=2"},
				{Id: 0},
			},
		},
		{
			testName: "removed broker with GracefulDownscaleScheduled is restored",
			brokerPods: corev1.PodList{
				Items: []corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "0"}}}},
			},
			brokersPVC: corev1.PersistentVolumeClaimList{
				Items: []corev1.PersistentVolumeClaim{
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "5"}}, Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound}},
				},
			},
			desiredBrokers: []v1beta1.Broker{{Id: 0}},
			brokersState: map[string]v1beta1.BrokerState{
				"0": {ConfigurationState: v1beta1.ConfigInSync},
				"5": {
					ConfigurationState:  v1beta1.ConfigInSync,
					GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleScheduled},
					ConfigurationBackup: "H4sIAAxcrGIAA6tWykxRsjKt5QIAiMWU3gkAAAA=",
				},
			},
			controllerBrokerID:       -1,
			expectedReorderedBrokers: []v1beta1.Broker{{Id: 5}, {Id: 0}},
		},
		{
			testName: "removed broker with GracefulDownscalePaused is restored",
			brokerPods: corev1.PodList{
				Items: []corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "0"}}}},
			},
			brokersPVC: corev1.PersistentVolumeClaimList{
				Items: []corev1.PersistentVolumeClaim{
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "5"}}, Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound}},
				},
			},
			desiredBrokers: []v1beta1.Broker{{Id: 0}},
			brokersState: map[string]v1beta1.BrokerState{
				"0": {ConfigurationState: v1beta1.ConfigInSync},
				"5": {
					ConfigurationState:  v1beta1.ConfigInSync,
					GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscalePaused},
					ConfigurationBackup: "H4sIAAxcrGIAA6tWykxRsjKt5QIAiMWU3gkAAAA=",
				},
			},
			controllerBrokerID:       -1,
			expectedReorderedBrokers: []v1beta1.Broker{{Id: 5}, {Id: 0}},
		},
		{
			testName: "removed broker with GracefulDownscaleCompletedWithError is restored",
			brokerPods: corev1.PodList{
				Items: []corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "0"}}}},
			},
			brokersPVC: corev1.PersistentVolumeClaimList{
				Items: []corev1.PersistentVolumeClaim{
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "5"}}, Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound}},
				},
			},
			desiredBrokers: []v1beta1.Broker{{Id: 0}},
			brokersState: map[string]v1beta1.BrokerState{
				"0": {ConfigurationState: v1beta1.ConfigInSync},
				"5": {
					ConfigurationState:  v1beta1.ConfigInSync,
					GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleCompletedWithError},
					ConfigurationBackup: "H4sIAAxcrGIAA6tWykxRsjKt5QIAiMWU3gkAAAA=",
				},
			},
			controllerBrokerID:       -1,
			expectedReorderedBrokers: []v1beta1.Broker{{Id: 5}, {Id: 0}},
		},
		{
			testName: "removed broker with GracefulDownscaleSucceeded is not restored",
			brokerPods: corev1.PodList{
				Items: []corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "0"}}}},
			},
			brokersPVC: corev1.PersistentVolumeClaimList{
				Items: []corev1.PersistentVolumeClaim{
					{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1beta1.BrokerIdLabelKey: "5"}}, Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound}},
				},
			},
			desiredBrokers: []v1beta1.Broker{{Id: 0}},
			brokersState: map[string]v1beta1.BrokerState{
				"0": {ConfigurationState: v1beta1.ConfigInSync},
				"5": {
					ConfigurationState:  v1beta1.ConfigInSync,
					GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleSucceeded},
					ConfigurationBackup: "H4sIAAxcrGIAA6tWykxRsjKt5QIAiMWU3gkAAAA=",
				},
			},
			controllerBrokerID:       -1,
			expectedReorderedBrokers: []v1beta1.Broker{{Id: 0}},
		},
	}

	t.Parallel()

	for _, test := range testCases {
		test := test

		t.Run(test.testName, func(t *testing.T) {
			g := gomega.NewWithT(t)

			runningBrokers := make(map[string]struct{})
			brokerPodsForRecoveryCheck := make(map[string]struct{})
			for i := range test.brokerPods.Items {
				pod := &test.brokerPods.Items[i]
				brokerID := pod.GetLabels()[v1beta1.BrokerIdLabelKey]
				runningBrokers[brokerID] = struct{}{}
				if isBrokerPodFailed(pod) || isNeverStartedPendingBrokerPod(pod) {
					brokerPodsForRecoveryCheck[brokerID] = struct{}{}
				}
			}
			boundPersistentVolumeClaims := make(map[string]struct{})
			for _, pvc := range test.brokersPVC.Items {
				brokerID := pvc.GetLabels()[v1beta1.BrokerIdLabelKey]
				if pvc.Status.Phase == corev1.ClaimBound {
					boundPersistentVolumeClaims[brokerID] = struct{}{}
				}
			}

			reorderedBrokers := reorderBrokers(runningBrokers, brokerPodsForRecoveryCheck, nil, boundPersistentVolumeClaims, test.desiredBrokers, test.brokersState, test.controllerBrokerID, test.brokerOnlyNodes, logr.Discard())

			g.Expect(reorderedBrokers).To(gomega.Equal(test.expectedReorderedBrokers))
		})
	}
}

func TestFirstBrokerOutsideSpec(t *testing.T) {
	testCases := []struct {
		testName         string
		runningBrokers   map[string]struct{}
		reorderedBrokers []v1beta1.Broker
		desiredBrokers   []v1beta1.Broker
		wantFound        bool
		wantID           string
	}{
		{
			testName:       "no running brokers at all",
			runningBrokers: map[string]struct{}{},
			desiredBrokers: []v1beta1.Broker{{Id: 0}, {Id: 1}},
			wantFound:      false,
		},
		{
			testName:         "every running broker is still in spec",
			runningBrokers:   map[string]struct{}{"0": {}, "1": {}, "2": {}},
			reorderedBrokers: []v1beta1.Broker{{Id: 0}, {Id: 1}, {Id: 2}},
			desiredBrokers:   []v1beta1.Broker{{Id: 0}, {Id: 1}, {Id: 2}},
			wantFound:        false,
		},
		{
			testName: "a broker dropped from spec still has a running pod",
			// Mirrors the service-transition failure mode: broker 3 was removed from spec.Brokers while its
			// pod, pending Cruise Control's data migration, is still Running.
			runningBrokers: map[string]struct{}{"0": {}, "1": {}, "2": {}, "3": {}},
			desiredBrokers: []v1beta1.Broker{{Id: 0}, {Id: 1}, {Id: 2}},
			wantFound:      true,
			wantID:         "3",
		},
		{
			testName:         "a leaving broker without a pod is returned by reorderBrokers",
			runningBrokers:   map[string]struct{}{"0": {}, "1": {}},
			reorderedBrokers: []v1beta1.Broker{{Id: 2}, {Id: 0}, {Id: 1}},
			desiredBrokers:   []v1beta1.Broker{{Id: 0}, {Id: 1}},
			wantFound:        true,
			wantID:           "2",
		},
		{
			testName:       "a desired broker has no running pod yet (scale-up in progress)",
			runningBrokers: map[string]struct{}{"0": {}},
			desiredBrokers: []v1beta1.Broker{{Id: 0}, {Id: 1}},
			wantFound:      false,
		},
	}

	for _, tt := range testCases {
		t.Run(tt.testName, func(t *testing.T) {
			id, found := firstBrokerOutsideSpec(tt.runningBrokers, tt.reorderedBrokers, tt.desiredBrokers)
			assert.Equal(t, tt.wantFound, found)
			assert.Equal(t, tt.wantID, id)
		})
	}
}

func TestGetServerPasswordKeysAndUsers(t *testing.T) { //nolint funlen
	t.Parallel()
	testCases := []struct {
		testName string
		// secrets is pairing listenerName with secret
		secrets           map[string]corev1.Secret
		internalListeners []v1beta1.InternalListenerConfig
		externalListeners []v1beta1.ExternalListenerConfig
		SSLSecrets        *v1beta1.SSLSecrets
	}{
		{
			testName: "secretmissingdatafield",
			secrets: map[string]corev1.Secret{
				"internal_auto": {

					ObjectMeta: metav1.ObjectMeta{
						Name:      "kafka-server-certificate",
						Namespace: "kafka",
					},
					Data: map[string][]byte{v1alpha1.PasswordKey: []byte("generatedpass")},
				},
			},
			internalListeners: []v1beta1.InternalListenerConfig{{
				CommonListenerSpec: v1beta1.CommonListenerSpec{
					Type:                            v1beta1.SecurityProtocol("ssl"),
					Name:                            "internal_auto",
					ContainerPort:                   9092,
					UsedForInnerBrokerCommunication: false,
				},
			},
			},
			SSLSecrets: &v1beta1.SSLSecrets{},
		},
		{
			testName: "autogenerated",
			secrets: map[string]corev1.Secret{
				"internal_auto": {

					ObjectMeta: metav1.ObjectMeta{
						Name:      "kafka-server-certificate",
						Namespace: "kafka",
					},
					Data: map[string][]byte{v1alpha1.PasswordKey: []byte("generatedpass")},
				},
				"external_auto": {

					ObjectMeta: metav1.ObjectMeta{
						Name:      "kafka-server-certificate",
						Namespace: "kafka",
					},
					Data: map[string][]byte{v1alpha1.PasswordKey: []byte("generatedpass")},
				},
			},
			externalListeners: []v1beta1.ExternalListenerConfig{
				{
					CommonListenerSpec: v1beta1.CommonListenerSpec{
						Type:          v1beta1.SecurityProtocol("ssl"),
						Name:          "external_auto",
						ContainerPort: 9092,
					},
				},
			},
			internalListeners: []v1beta1.InternalListenerConfig{{
				CommonListenerSpec: v1beta1.CommonListenerSpec{
					Type:                            v1beta1.SecurityProtocol("ssl"),
					Name:                            "internal_auto",
					ContainerPort:                   9092,
					UsedForInnerBrokerCommunication: false,
				},
			},
			},
			SSLSecrets: &v1beta1.SSLSecrets{},
		},
		{
			testName: "autogenerated-and-custom",
			secrets: map[string]corev1.Secret{
				"external_auto": {

					ObjectMeta: metav1.ObjectMeta{
						Name:      "kafka-server-certificate",
						Namespace: "kafka",
					},
					Data: map[string][]byte{v1alpha1.PasswordKey: []byte("generatedpass")},
				},
				"internal_auto_1": {

					ObjectMeta: metav1.ObjectMeta{
						Name:      "kafka-server-certificate",
						Namespace: "kafka",
					},
					Data: map[string][]byte{v1alpha1.PasswordKey: []byte("generatedpass")},
				},
				"internal_auto_2": {

					ObjectMeta: metav1.ObjectMeta{
						Name:      "kafka-server-certificate",
						Namespace: "kafka",
					},
					Data: map[string][]byte{v1alpha1.PasswordKey: []byte("generatedpass")},
				},
				"internal_auto_3": {

					ObjectMeta: metav1.ObjectMeta{
						Name:      "kafka-server-certificate",
						Namespace: "kafka",
					},
					Data: map[string][]byte{v1alpha1.PasswordKey: []byte("generatedpass")},
				},
				"internal_custom": {

					ObjectMeta: metav1.ObjectMeta{
						Name:      "customcert",
						Namespace: "kafka",
					},
					Data: map[string][]byte{v1alpha1.PasswordKey: []byte("custompass")},
				},
				"external_custom": {

					ObjectMeta: metav1.ObjectMeta{
						Name:      "customcert-external",
						Namespace: "kafka",
					},
					Data: map[string][]byte{v1alpha1.PasswordKey: []byte("custompass_external")},
				},
			},
			externalListeners: []v1beta1.ExternalListenerConfig{
				{
					CommonListenerSpec: v1beta1.CommonListenerSpec{
						Type:          v1beta1.SecurityProtocol("ssl"),
						Name:          "external_custom",
						ContainerPort: 9092,
						ServerSSLCertSecret: &corev1.LocalObjectReference{
							Name: "customcert-external",
						},
					},
				},
				{
					CommonListenerSpec: v1beta1.CommonListenerSpec{
						Type:          v1beta1.SecurityProtocol("ssl"),
						Name:          "external_auto",
						ContainerPort: 9092,
					},
				},
			},
			internalListeners: []v1beta1.InternalListenerConfig{
				{
					CommonListenerSpec: v1beta1.CommonListenerSpec{
						Type:                            v1beta1.SecurityProtocol("ssl"),
						Name:                            "internal_auto_1",
						ContainerPort:                   9092,
						UsedForInnerBrokerCommunication: false,
					},
				},
				{
					CommonListenerSpec: v1beta1.CommonListenerSpec{
						Type:                            v1beta1.SecurityProtocol("ssl"),
						Name:                            "internal_auto_2",
						ContainerPort:                   9092,
						UsedForInnerBrokerCommunication: false,
					},
				},
				{
					CommonListenerSpec: v1beta1.CommonListenerSpec{
						Type:                            v1beta1.SecurityProtocol("ssl"),
						Name:                            "internal_auto_3",
						ContainerPort:                   9092,
						UsedForInnerBrokerCommunication: false,
					},
				},
				{
					CommonListenerSpec: v1beta1.CommonListenerSpec{
						Type:          v1beta1.SecurityProtocol("ssl"),
						Name:          "internal_custom",
						ContainerPort: 9093,
						ServerSSLCertSecret: &corev1.LocalObjectReference{
							Name: "customcert",
						},
						UsedForInnerBrokerCommunication: false,
					},
				},
			},
			SSLSecrets: &v1beta1.SSLSecrets{},
		},
		{
			testName: "custom",
			secrets: map[string]corev1.Secret{
				"internal_generated": {

					ObjectMeta: metav1.ObjectMeta{
						Name:      "kafka-server-certificate",
						Namespace: "kafka",
					},
					Data: map[string][]byte{v1alpha1.PasswordKey: []byte("generatedpass")},
				},
				"internal_custom_1": {

					ObjectMeta: metav1.ObjectMeta{
						Name:      "customcert",
						Namespace: "kafka",
					},
					Data: map[string][]byte{v1alpha1.PasswordKey: []byte("custompass")},
				},
				"internal_custom_2": {

					ObjectMeta: metav1.ObjectMeta{
						Name:      "customcert",
						Namespace: "kafka",
					},
					Data: map[string][]byte{v1alpha1.PasswordKey: []byte("custompass")},
				},
				"external_custom": {

					ObjectMeta: metav1.ObjectMeta{
						Name:      "customcert-external",
						Namespace: "kafka",
					},
					Data: map[string][]byte{v1alpha1.PasswordKey: []byte("custompass_external")},
				},
			},
			externalListeners: []v1beta1.ExternalListenerConfig{
				{
					CommonListenerSpec: v1beta1.CommonListenerSpec{
						Type:          v1beta1.SecurityProtocol("ssl"),
						Name:          "external_custom",
						ContainerPort: 9092,
						ServerSSLCertSecret: &corev1.LocalObjectReference{
							Name: "customcert-external",
						},
					},
				},
			},
			internalListeners: []v1beta1.InternalListenerConfig{
				{
					CommonListenerSpec: v1beta1.CommonListenerSpec{
						Type:          v1beta1.SecurityProtocol("ssl"),
						Name:          "internal_custom_1",
						ContainerPort: 9092,
						ServerSSLCertSecret: &corev1.LocalObjectReference{
							Name: "customcert",
						},
						UsedForInnerBrokerCommunication: false,
					},
				},
				{
					CommonListenerSpec: v1beta1.CommonListenerSpec{
						Type:          v1beta1.SecurityProtocol("ssl"),
						Name:          "internal_custom_2",
						ContainerPort: 9093,
						ServerSSLCertSecret: &corev1.LocalObjectReference{
							Name: "customcert",
						},
						UsedForInnerBrokerCommunication: false,
					},
				},
			},
			SSLSecrets: &v1beta1.SSLSecrets{},
		},
		{
			testName: "missingsecret",
			secrets: map[string]corev1.Secret{
				"internal_custom_1": {

					ObjectMeta: metav1.ObjectMeta{
						Name:      "customcert",
						Namespace: "kafka",
					},
					Data: map[string][]byte{v1alpha1.PasswordKey: []byte("custompass")},
				},
			},
			internalListeners: []v1beta1.InternalListenerConfig{
				{
					CommonListenerSpec: v1beta1.CommonListenerSpec{
						Type:                            v1beta1.SecurityProtocol("ssl"),
						Name:                            "internal_custom_1",
						ContainerPort:                   9092,
						UsedForInnerBrokerCommunication: false,
					},
				},
				{
					CommonListenerSpec: v1beta1.CommonListenerSpec{
						Type:          v1beta1.SecurityProtocol("ssl"),
						Name:          "internal_custom_2",
						ContainerPort: 9093,
						ServerSSLCertSecret: &corev1.LocalObjectReference{
							Name: "customcert",
						},
						UsedForInnerBrokerCommunication: false,
					},
				},
			},
		},
	}

	mockCtrl := gomock.NewController(t)

	for _, test := range testCases {
		test := test
		t.Run(test.testName, func(t *testing.T) {
			mockClient := mocks.NewMockClient(mockCtrl)
			r := Reconciler{
				Reconciler: resources.Reconciler{
					Client: mockClient,
					KafkaCluster: &v1beta1.KafkaCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "kafka",
							Namespace: "kafka",
						},
						Spec: v1beta1.KafkaClusterSpec{
							ListenersConfig: v1beta1.ListenersConfig{
								ExternalListeners: test.externalListeners,
								InternalListeners: test.internalListeners,
								SSLSecrets:        test.SSLSecrets,
							},
							Brokers: []v1beta1.Broker{},
						},
					},
				},
			}
			expectedServerPasses := make(map[string]string)
			// expectedGetCount is counting the expected Client.Get calls
			// client.Get shouldn't be called more than once even if multiple listeners are using autogenerated SSL cert
			expectedGetCount := 0
			first := true
			for _, listener := range test.internalListeners {
				if listener.Type.IsSSL() {
					if listener.GetServerSSLCertSecretName() != "" {
						expectedGetCount++
					} else if first {
						first = false
						expectedGetCount++
					}
					// generate the expected listener-password pairs
					expectedServerPasses[listener.Name] = string(test.secrets[listener.Name].Data[v1alpha1.PasswordKey])
				}
			}

			for _, listener := range test.externalListeners {
				if listener.Type.IsSSL() {
					if listener.GetServerSSLCertSecretName() != "" {
						expectedGetCount++
					} else if first {
						first = false
						expectedGetCount++
					}

					expectedServerPasses[listener.Name] = string(test.secrets[listener.Name].Data[v1alpha1.PasswordKey])
				}
			}

			for _, secret := range test.secrets {
				secretDeepCopy := secret.DeepCopy()
				mockCall := mockClient.EXPECT().Get(gomock.Any(), types.NamespacedName{Name: secret.Name, Namespace: "kafka"}, gomock.Any()).MaxTimes(expectedGetCount)
				mockCall.DoAndReturn(func(ctx context.Context, key types.NamespacedName, obj *corev1.Secret, opts ...client.GetOption) error {
					obj.Name = secretDeepCopy.Name
					obj.Data = secretDeepCopy.Data
					if test.testName != "secretmissingdatafield" {
						obj.Data[v1alpha1.TLSJKSKeyStore] = []byte("sdf")
					}
					obj.Data[v1alpha1.TLSJKSTrustStore] = []byte("sdf")
					return nil
				})
			}

			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(errors.New("server secret not ready")).AnyTimes()

			serverPasswords, _, err := r.getServerPasswordKeysAndUsers()
			if test.testName != "missingsecret" && test.testName != "secretmissingdatafield" {
				assert.Nil(t, err, err)
				assert.NotEqual(t, len(serverPasswords), 0, "serverPasswords shouldn't be empty")
				// compare the func generated with the expected
				eq := reflect.DeepEqual(serverPasswords, expectedServerPasses)
				assert.Equal(t, eq, true, "generated serverPasswords should equal with the expected")
			} else {
				assert.Equal(t, len(serverPasswords), 0, "serverPasswords should be empty")
				assert.NotNil(t, err, err)
			}
		})
	}
}

func TestReconcileKafkaPvcDiskRemoval(t *testing.T) { //nolint:funlen
	t.Parallel()
	testCases := []PvcTestCase{
		{
			testName: "If no disk removed, do nothing",
			brokersDesiredPvcs: map[string][]*corev1.PersistentVolumeClaim{
				"0": {
					createPvc("test-pvc-1", "0", "/path/to/mount1"),
					createPvc("test-pvc-2", "0", "/path/to/mount2"),
				},
			},
			existingPvcs: []*corev1.PersistentVolumeClaim{
				createPvc("test-pvc-1", "0", "/path/to/mount1"),
				createPvc("test-pvc-2", "0", "/path/to/mount2"),
			},
			kafkaClusterStatus:  v1beta1.KafkaClusterStatus{},
			expectedError:       false,
			expectedDeletePvc:   false,
			expectedVolumeState: nil,
		},
		{
			testName: "If disk removed, mark it as GracefulDiskRemovalRequired and report pending",
			brokersDesiredPvcs: map[string][]*corev1.PersistentVolumeClaim{
				"0": {
					createPvc("test-pvc-1", "0", "/path/to/mount1"),
				},
			},
			existingPvcs: []*corev1.PersistentVolumeClaim{
				createPvc("test-pvc-1", "0", "/path/to/mount1"),
				createPvc("test-pvc-2", "0", "/path/to/mount2"),
			},
			kafkaClusterStatus: v1beta1.KafkaClusterStatus{
				BrokersState: map[string]v1beta1.BrokerState{
					"0": {
						GracefulActionState: v1beta1.GracefulActionState{
							VolumeStates: map[string]v1beta1.VolumeState{
								"/path/to/mount2": {
									CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded,
								},
							},
						},
					},
				},
			},
			expectedDiskRemovalPending: true,
			expectedError:              false,
			expectedDeletePvc:          false,
			expectedVolumeState: map[string]v1beta1.CruiseControlVolumeState{
				"/path/to/mount2": v1beta1.GracefulDiskRemovalRequired,
			},
		},
		{
			testName: "If disk is rebalancing, wait for it to finish before marking for removal",
			brokersDesiredPvcs: map[string][]*corev1.PersistentVolumeClaim{
				"0": {
					createPvc("test-pvc-1", "0", "/path/to/mount1"),
				},
			},
			existingPvcs: []*corev1.PersistentVolumeClaim{
				createPvc("test-pvc-1", "0", "/path/to/mount1"),
				createPvc("test-pvc-2", "0", "/path/to/mount2"),
			},
			kafkaClusterStatus: v1beta1.KafkaClusterStatus{
				BrokersState: map[string]v1beta1.BrokerState{
					"0": {
						GracefulActionState: v1beta1.GracefulActionState{
							VolumeStates: map[string]v1beta1.VolumeState{
								"/path/to/mount2": {
									CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceScheduled,
								},
							},
						},
					},
				},
			},
			expectedDiskRemovalPending: true,
			expectedError:              false,
			expectedDeletePvc:          false,
			expectedVolumeState: map[string]v1beta1.CruiseControlVolumeState{
				"/path/to/mount2": v1beta1.GracefulDiskRebalanceScheduled,
			},
		},
		{
			testName: "Wait for disk removal to finish",
			brokersDesiredPvcs: map[string][]*corev1.PersistentVolumeClaim{
				"0": {
					createPvc("test-pvc-1", "0", "/path/to/mount1"),
				},
			},
			existingPvcs: []*corev1.PersistentVolumeClaim{
				createPvc("test-pvc-1", "0", "/path/to/mount1"),
				createPvc("test-pvc-2", "0", "/path/to/mount2"),
			},
			kafkaClusterStatus: v1beta1.KafkaClusterStatus{
				BrokersState: map[string]v1beta1.BrokerState{
					"0": {
						GracefulActionState: v1beta1.GracefulActionState{
							VolumeStates: map[string]v1beta1.VolumeState{
								"/path/to/mount2": {
									CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRunning,
								},
							},
						},
					},
				},
			},
			expectedDiskRemovalPending: true,
			expectedError:              false,
			expectedDeletePvc:          false,
			expectedVolumeState: map[string]v1beta1.CruiseControlVolumeState{
				"/path/to/mount2": v1beta1.GracefulDiskRemovalRunning,
			},
		},
		{
			testName: "Disk removal scheduled - report pending without aborting PVC step",
			brokersDesiredPvcs: map[string][]*corev1.PersistentVolumeClaim{
				"0": {
					createPvc("test-pvc-1", "0", "/path/to/mount1"),
				},
			},
			existingPvcs: []*corev1.PersistentVolumeClaim{
				createPvc("test-pvc-1", "0", "/path/to/mount1"),
				createPvc("test-pvc-2", "0", "/path/to/mount2"),
			},
			kafkaClusterStatus: v1beta1.KafkaClusterStatus{
				BrokersState: map[string]v1beta1.BrokerState{
					"0": {
						GracefulActionState: v1beta1.GracefulActionState{
							VolumeStates: map[string]v1beta1.VolumeState{
								"/path/to/mount2": {
									CruiseControlVolumeState: v1beta1.GracefulDiskRemovalScheduled,
								},
							},
						},
					},
				},
			},
			expectedDiskRemovalPending: true,
			expectedError:              false,
			expectedDeletePvc:          false,
			expectedVolumeState: map[string]v1beta1.CruiseControlVolumeState{
				"/path/to/mount2": v1beta1.GracefulDiskRemovalScheduled,
			},
		},
		{
			testName: "If disk removal successful, do not return error and delete pvc and volume state",
			brokersDesiredPvcs: map[string][]*corev1.PersistentVolumeClaim{
				"0": {
					createPvc("test-pvc-1", "0", "/path/to/mount1"),
				},
			},
			existingPvcs: []*corev1.PersistentVolumeClaim{
				createPvc("test-pvc-1", "0", "/path/to/mount1"),
				createPvc("test-pvc-2", "0", "/path/to/mount2"),
			},
			kafkaClusterStatus: v1beta1.KafkaClusterStatus{
				BrokersState: map[string]v1beta1.BrokerState{
					"0": {
						GracefulActionState: v1beta1.GracefulActionState{
							VolumeStates: map[string]v1beta1.VolumeState{
								"/path/to/mount2": {
									CruiseControlVolumeState: v1beta1.GracefulDiskRemovalSucceeded,
								},
							},
						},
					},
				},
			},
			expectedError:       false,
			expectedDeletePvc:   true,
			expectedVolumeState: nil,
		},
		{
			testName: "If disk removal failed, and it is readded, mark the disk as rebalancing",
			brokersDesiredPvcs: map[string][]*corev1.PersistentVolumeClaim{
				"0": {
					createPvc("test-pvc-1", "0", "/path/to/mount1"),
					createPvc("test-pvc-2", "0", "/path/to/mount2"),
				},
			},
			existingPvcs: []*corev1.PersistentVolumeClaim{
				createPvc("test-pvc-1", "0", "/path/to/mount1"),
				createPvc("test-pvc-2", "0", "/path/to/mount2"),
			},
			kafkaClusterStatus: v1beta1.KafkaClusterStatus{
				BrokersState: map[string]v1beta1.BrokerState{
					"0": {
						GracefulActionState: v1beta1.GracefulActionState{
							VolumeStates: map[string]v1beta1.VolumeState{
								"/path/to/mount2": {
									CruiseControlVolumeState: v1beta1.GracefulDiskRemovalCompletedWithError,
								},
							},
						},
					},
				},
			},
			expectedError:     false,
			expectedDeletePvc: false,
			expectedVolumeState: map[string]v1beta1.CruiseControlVolumeState{
				"/path/to/mount2": v1beta1.GracefulDiskRebalanceRequired,
			},
		},
		{
			testName: "Disk removal failed (CompletedWithError) with pod present - do not block",
			brokersDesiredPvcs: map[string][]*corev1.PersistentVolumeClaim{
				"0": {
					createPvc("test-pvc-1", "0", "/path/to/mount1"),
				},
			},
			existingPvcs: []*corev1.PersistentVolumeClaim{
				createPvc("test-pvc-1", "0", "/path/to/mount1"),
				createPvc("test-pvc-2", "0", "/path/to/mount2"),
			},
			kafkaClusterStatus: v1beta1.KafkaClusterStatus{
				BrokersState: map[string]v1beta1.BrokerState{
					"0": {
						GracefulActionState: v1beta1.GracefulActionState{
							VolumeStates: map[string]v1beta1.VolumeState{
								"/path/to/mount2": {
									CruiseControlVolumeState: v1beta1.GracefulDiskRemovalCompletedWithError,
								},
							},
						},
					},
				},
			},
			expectedError:     false, // stalled task must not freeze the reconcile
			expectedDeletePvc: false,
			expectedVolumeState: map[string]v1beta1.CruiseControlVolumeState{
				"/path/to/mount2": v1beta1.GracefulDiskRemovalCompletedWithError,
			},
		},
		{
			testName: "Disk removal paused with pod present - do not block",
			brokersDesiredPvcs: map[string][]*corev1.PersistentVolumeClaim{
				"0": {
					createPvc("test-pvc-1", "0", "/path/to/mount1"),
				},
			},
			existingPvcs: []*corev1.PersistentVolumeClaim{
				createPvc("test-pvc-1", "0", "/path/to/mount1"),
				createPvc("test-pvc-2", "0", "/path/to/mount2"),
			},
			kafkaClusterStatus: v1beta1.KafkaClusterStatus{
				BrokersState: map[string]v1beta1.BrokerState{
					"0": {
						GracefulActionState: v1beta1.GracefulActionState{
							VolumeStates: map[string]v1beta1.VolumeState{
								"/path/to/mount2": {
									CruiseControlVolumeState: v1beta1.GracefulDiskRemovalPaused,
								},
							},
						},
					},
				},
			},
			expectedError:     false,
			expectedDeletePvc: false,
			expectedVolumeState: map[string]v1beta1.CruiseControlVolumeState{
				"/path/to/mount2": v1beta1.GracefulDiskRemovalPaused,
			},
		},
		{
			testName: "Disk rebalance failed (CompletedWithError) with pod present - do not block",
			brokersDesiredPvcs: map[string][]*corev1.PersistentVolumeClaim{
				"0": {
					createPvc("test-pvc-1", "0", "/path/to/mount1"),
				},
			},
			existingPvcs: []*corev1.PersistentVolumeClaim{
				createPvc("test-pvc-1", "0", "/path/to/mount1"),
				createPvc("test-pvc-2", "0", "/path/to/mount2"),
			},
			kafkaClusterStatus: v1beta1.KafkaClusterStatus{
				BrokersState: map[string]v1beta1.BrokerState{
					"0": {
						GracefulActionState: v1beta1.GracefulActionState{
							VolumeStates: map[string]v1beta1.VolumeState{
								"/path/to/mount2": {
									CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceCompletedWithError,
								},
							},
						},
					},
				},
			},
			expectedError:     false,
			expectedDeletePvc: false,
			expectedVolumeState: map[string]v1beta1.CruiseControlVolumeState{
				"/path/to/mount2": v1beta1.GracefulDiskRebalanceCompletedWithError,
			},
		},
	}

	execPvcTest(t, testCases)
}

func TestReconcileKafkaPvcDisk(t *testing.T) {
	t.Parallel()
	testCases := []PvcTestCase{
		{
			testName: "broker with multiple disks is allowed",
			brokersDesiredPvcs: map[string][]*corev1.PersistentVolumeClaim{
				"0": {
					createPvc("test-pvc-1", "0", "/path/to/mount1"),
					createPvc("test-pvc-2", "0", "/path/to/mount2"),
				},
			},
			existingPvcs: []*corev1.PersistentVolumeClaim{
				createPvc("test-pvc-1", "0", "/path/to/mount1"),
			},
			kafkaClusterSpec: v1beta1.KafkaClusterSpec{
				Brokers: []v1beta1.Broker{
					{
						Id: int32(0),
						BrokerConfig: &v1beta1.BrokerConfig{
							Roles: []string{"broker"},
						},
					},
				},
			},
			expectedCreatePvc: true,
			expectedError:     false,
		},
		{
			testName: "when a controller has more than 1 disk, it should fail",
			brokersDesiredPvcs: map[string][]*corev1.PersistentVolumeClaim{
				"0": {
					createPvc("test-pvc-1", "0", "/path/to/mount1"),
					createPvc("test-pvc-2", "0", "/path/to/mount2"),
				},
			},
			existingPvcs: []*corev1.PersistentVolumeClaim{
				createPvc("test-pvc-1", "0", "/path/to/mount1"),
			},
			kafkaClusterSpec: v1beta1.KafkaClusterSpec{
				Brokers: []v1beta1.Broker{
					{
						Id: int32(0),
						BrokerConfig: &v1beta1.BrokerConfig{
							Roles: []string{"controller"},
						},
					},
				},
			},
			expectedError:    true,
			expectedErrorMsg: "controller broker can have only one volume",
		},
		{
			testName: "when a controller changes a mount path, it should fail",
			brokersDesiredPvcs: map[string][]*corev1.PersistentVolumeClaim{
				"0": {
					createPvc("test-pvc-1", "0", "/path/to/mount1"),
				},
			},
			existingPvcs: []*corev1.PersistentVolumeClaim{
				createPvc("test-pvc-1", "0", "/path/to/mount2"),
			},
			kafkaClusterSpec: v1beta1.KafkaClusterSpec{
				Brokers: []v1beta1.Broker{
					{
						Id: int32(0),
						BrokerConfig: &v1beta1.BrokerConfig{
							Roles: []string{"controller"},
						},
					},
				},
			},
			expectedError:    true,
			expectedErrorMsg: "controller broker volume mount path cannot be changed",
		},
	}
	execPvcTest(t, testCases)
}

func execPvcTest(t *testing.T, testCases []PvcTestCase) {
	kafkaClusterSpec := v1beta1.KafkaClusterSpec{
		Brokers: []v1beta1.Broker{
			{
				Id: int32(0),
				BrokerConfig: &v1beta1.BrokerConfig{
					Roles: []string{"broker"},
				},
			},
		},
	}
	mockCtrl := gomock.NewController(t)

	for _, test := range testCases {
		if test.kafkaClusterSpec.Brokers != nil {
			kafkaClusterSpec = test.kafkaClusterSpec
		}

		mockClient := mocks.NewMockClient(mockCtrl)
		mockSubResourceClient := mocks.NewMockSubResourceClient(mockCtrl)
		t.Run(test.testName, func(t *testing.T) {
			// Kafka reports every log dir of the existing PVCs as empty.
			logDirs := make(map[string]kafkaclient.LogDir, len(test.existingPvcs))
			for _, pvc := range test.existingPvcs {
				logDirs[util.StorageConfigKafkaMountPath(pvc.Annotations["mountPath"])] = kafkaclient.LogDir{}
			}
			r := Reconciler{
				diskDrainBackoff:    NewDiskDrainBackoff(),
				kafkaClientProvider: &dataKafka{logDirs: logDirs},
				now:                 time.Now,
				Reconciler: resources.Reconciler{
					Client:       mockClient,
					DirectClient: mockClient,
					KafkaCluster: &v1beta1.KafkaCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "kafka",
							Namespace: "kafka",
							UID:       "test-cluster-uid",
						},
						Spec: kafkaClusterSpec,
					},
				},
			}

			// Set up the mockClient to return the provided test.existingPvcs
			mockClient.EXPECT().List(
				context.TODO(),
				gomock.AssignableToTypeOf(&corev1.PersistentVolumeClaimList{}),
				client.InNamespace("kafka"),
				gomock.Any(),
			).Do(func(ctx context.Context, list *corev1.PersistentVolumeClaimList, opts ...client.ListOption) {
				// Convert []*corev1.PersistentVolumeClaim to []corev1.PersistentVolumeClaim
				pvcItems := make([]corev1.PersistentVolumeClaim, len(test.existingPvcs))
				for i, pvc := range test.existingPvcs {
					item := *pvc
					if test.expectedDeletePvc && len(item.OwnerReferences) == 0 {
						item.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(r.KafkaCluster, v1beta1.GroupVersion.WithKind("KafkaCluster"))}
					}
					pvcItems[i] = item
				}

				list.Items = pvcItems
			}).Return(nil).AnyTimes()

			// No CruiseControlOperation exists.
			mockClient.EXPECT().List(context.TODO(), gomock.AssignableToTypeOf(&v1alpha1.CruiseControlOperationList{}),
				gomock.Any()).Return(nil).AnyTimes()

			// Mock the client.Delete call
			if test.expectedDeletePvc {
				mockClient.EXPECT().Delete(context.TODO(), gomock.AssignableToTypeOf(&corev1.PersistentVolumeClaim{}), gomock.Any()).Return(nil)
			}

			// Mock the client.Create call
			if test.expectedCreatePvc {
				mockClient.EXPECT().Create(context.TODO(), gomock.AssignableToTypeOf(&corev1.PersistentVolumeClaim{})).Return(nil)
			}
			// Mock the status update call
			mockClient.EXPECT().Status().Return(mockSubResourceClient).AnyTimes()
			mockSubResourceClient.EXPECT().Update(context.Background(), gomock.AssignableToTypeOf(&v1beta1.KafkaCluster{})).Do(func(ctx context.Context, kafkaCluster *v1beta1.KafkaCluster, opts ...client.SubResourceUpdateOption) {
				r.KafkaCluster.Status = kafkaCluster.Status
			}).Return(nil).AnyTimes()

			// Set up the r.KafkaCluster.Status with the provided test.kafkaClusterStatus
			r.KafkaCluster.Status = test.kafkaClusterStatus

			// Call the reconcileKafkaPvc function with the provided test.brokersDesiredPvcs
			diskRemovalPending, err := r.reconcileKafkaPvc(context.TODO(), logf.Log, test.brokersDesiredPvcs)
			assert.Equal(t, test.expectedDiskRemovalPending, diskRemovalPending, "Unexpected diskRemovalPending value")

			// Test that the expected error is returned
			if test.expectedError {
				assert.NotNil(t, err, "Expected an error but got nil")

				if test.expectedErrorMsg != "" {
					assert.Contains(t, err.Error(), test.expectedErrorMsg, "Error message does not contain expected text.\nActual:   %s\nExpected: %s", err.Error(), test.expectedErrorMsg)
				}
			} else {
				assert.Nil(t, err, "Expected no error but got an error")
			}

			// Test that the expected volume state is set
			brokerState := r.KafkaCluster.Status.BrokersState["0"]
			if test.expectedVolumeState != nil {
				for mountPath, expectedState := range test.expectedVolumeState {
					actualState, exists := brokerState.GracefulActionState.VolumeStates[mountPath]
					assert.True(t, exists, "Expected volume state not found for mount path %s", mountPath)
					assert.Equal(t, expectedState, actualState.CruiseControlVolumeState, "Volume state mismatch for mount path %s", mountPath)
				}
			}
		})
	}
}

//nolint:unparam
func createPvc(name, brokerId, mountPath string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				v1beta1.BrokerIdLabelKey: brokerId,
			},
			Annotations: map[string]string{
				"mountPath": mountPath,
			},
		},
		Status: corev1.PersistentVolumeClaimStatus{
			Phase: corev1.ClaimBound,
		},
	}
}

type replicaHealthStub struct {
	kafkaclient.KafkaClient // Any other Kafka operation is unexpected in this test.
	allOfflineReplicas      []int32
	outOfSyncReplicas       []int32
	healthyAfterFirstRead   bool
	calls                   int
}

func (s *replicaHealthStub) ReplicaHealth() ([]int32, []int32, error) {
	s.calls++
	if s.healthyAfterFirstRead && s.calls > 1 {
		return nil, nil, nil
	}
	return s.allOfflineReplicas, s.outOfSyncReplicas, nil
}

// nolint funlen
func TestReconcileConcurrentBrokerRestartsAllowed(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		testName              string
		kafkaCluster          v1beta1.KafkaCluster
		desiredPod            *corev1.Pod
		currentPod            *corev1.Pod
		pods                  []corev1.Pod
		allOfflineReplicas    []int32
		outOfSyncReplicas     []int32
		healthyAfterFirstRead bool
		ccStatus              *scale.StatusTaskResult
		errorExpected         bool
	}{
		{
			testName: "Pod is not deleted if pod list count different from spec",
			kafkaCluster: v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kafka",
					Namespace: "kafka",
				},
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{{Id: 101}, {Id: 201}, {Id: 301}},
				},
				Status: v1beta1.KafkaClusterStatus{State: v1beta1.KafkaClusterRollingUpgrading},
			},
			desiredPod:    &corev1.Pod{},
			currentPod:    &corev1.Pod{},
			pods:          []corev1.Pod{},
			errorExpected: true,
		},
		{
			testName: "Pod is not deleted if allowed concurrent restarts not specified (default=1) and another pod is restarting",
			kafkaCluster: v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kafka",
					Namespace: "kafka",
				},
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{{Id: 101}, {Id: 201}, {Id: 301}},
				},
				Status: v1beta1.KafkaClusterStatus{State: v1beta1.KafkaClusterRollingUpgrading},
			},
			desiredPod: &corev1.Pod{},
			currentPod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "kafka-201"}},
			pods: []corev1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-101", DeletionTimestamp: &metav1.Time{Time: time.Now()}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-201"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-301"}},
			},
			errorExpected: true,
		},
		{
			testName: "Pod is not deleted if allowed concurrent restarts equals pods restarting",
			kafkaCluster: v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kafka",
					Namespace: "kafka",
				},
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{{Id: 101}, {Id: 201}, {Id: 301}},
					RollingUpgradeConfig: v1beta1.RollingUpgradeConfig{
						ConcurrentBrokerRestartCountPerRack: 2,
					},
				},
				Status: v1beta1.KafkaClusterStatus{State: v1beta1.KafkaClusterRollingUpgrading},
			},
			desiredPod: &corev1.Pod{},
			currentPod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "kafka-301"}},
			pods: []corev1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-101", DeletionTimestamp: &metav1.Time{Time: time.Now()}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-201", DeletionTimestamp: &metav1.Time{Time: time.Now()}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-301"}},
			},
			errorExpected: true,
		},
		{
			testName: "Pod is not deleted if broker.rack is not set in all read-only configs, if another pod is restarting",
			kafkaCluster: v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kafka",
					Namespace: "kafka",
				},
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{{Id: 101}, {Id: 102}, {Id: 201}, {Id: 102}, {Id: 301}, {Id: 302}},
					RollingUpgradeConfig: v1beta1.RollingUpgradeConfig{
						ConcurrentBrokerRestartCountPerRack: 2,
					},
				},
				Status: v1beta1.KafkaClusterStatus{State: v1beta1.KafkaClusterRollingUpgrading},
			},
			desiredPod: &corev1.Pod{},
			currentPod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "kafka-102", Labels: map[string]string{"brokerId": "102"}}},
			pods: []corev1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-101", Labels: map[string]string{"brokerId": "101"}, DeletionTimestamp: &metav1.Time{Time: time.Now()}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-102", Labels: map[string]string{"brokerId": "102"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-201", Labels: map[string]string{"brokerId": "201"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-202", Labels: map[string]string{"brokerId": "202"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-301", Labels: map[string]string{"brokerId": "301"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-302", Labels: map[string]string{"brokerId": "302"}}},
			},
			ccStatus: &scale.StatusTaskResult{
				State: &ccTypes.StateResult{
					AnalyzerState: ccTypes.AnalyzerState{ReadyGoals: []ccTypes.Goal{ccTypes.RackAwareDistributionGoal}},
					AnomalyDetectorState: ccTypes.AnomalyDetectorState{
						RecentGoalViolations: []ccTypes.AnomalyDetails{{UnfixableViolatedGoals: []ccTypes.Goal{}, FixableViolatedGoals: []ccTypes.Goal{}}},
					},
				},
			},
			errorExpected: true,
		},
		{
			testName: "Pod is not deleted if broker.rack is not set in some read-only configs, if another pod is restarting",
			kafkaCluster: v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kafka",
					Namespace: "kafka",
				},
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{
						{Id: 101, ReadOnlyConfig: "broker.rack=az1"},
						{Id: 102, ReadOnlyConfig: ""},
						{Id: 201, ReadOnlyConfig: "broker.rack=az2"},
						{Id: 202, ReadOnlyConfig: ""},
						{Id: 301, ReadOnlyConfig: "broker.rack=az3"},
						{Id: 302, ReadOnlyConfig: ""}},
					RollingUpgradeConfig: v1beta1.RollingUpgradeConfig{
						ConcurrentBrokerRestartCountPerRack: 2,
					},
				},
				Status: v1beta1.KafkaClusterStatus{State: v1beta1.KafkaClusterRollingUpgrading},
			},
			desiredPod: &corev1.Pod{},
			currentPod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "kafka-102", Labels: map[string]string{"brokerId": "102"}}},
			pods: []corev1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-101", Labels: map[string]string{"brokerId": "101"}, DeletionTimestamp: &metav1.Time{Time: time.Now()}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-102", Labels: map[string]string{"brokerId": "102"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-201", Labels: map[string]string{"brokerId": "201"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-202", Labels: map[string]string{"brokerId": "202"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-301", Labels: map[string]string{"brokerId": "301"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-302", Labels: map[string]string{"brokerId": "302"}}},
			},
			ccStatus: &scale.StatusTaskResult{
				State: &ccTypes.StateResult{
					AnalyzerState: ccTypes.AnalyzerState{ReadyGoals: []ccTypes.Goal{ccTypes.RackAwareDistributionGoal}},
					AnomalyDetectorState: ccTypes.AnomalyDetectorState{
						RecentGoalViolations: []ccTypes.AnomalyDetails{{UnfixableViolatedGoals: []ccTypes.Goal{}, FixableViolatedGoals: []ccTypes.Goal{}}},
					},
				},
			},
			errorExpected: true,
		},
		{
			testName: "Pod is not deleted if allowed concurrent restarts is not specified and failure threshold is reached",
			kafkaCluster: v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kafka",
					Namespace: "kafka",
				},
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{
						{Id: 101, ReadOnlyConfig: "broker.rack=az1"},
						{Id: 102, ReadOnlyConfig: "broker.rack=az1"},
						{Id: 201, ReadOnlyConfig: "broker.rack=az2"},
						{Id: 202, ReadOnlyConfig: "broker.rack=az2"},
						{Id: 301, ReadOnlyConfig: "broker.rack=az3"},
						{Id: 302, ReadOnlyConfig: "broker.rack=az3"}},
					RollingUpgradeConfig: v1beta1.RollingUpgradeConfig{
						FailureThreshold: 1,
					},
				},
				Status: v1beta1.KafkaClusterStatus{State: v1beta1.KafkaClusterRollingUpgrading},
			},
			desiredPod: &corev1.Pod{},
			currentPod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "kafka-102", Labels: map[string]string{"brokerId": "102"}}},
			pods: []corev1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-101", Labels: map[string]string{"brokerId": "101"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-102", Labels: map[string]string{"brokerId": "102"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-201", Labels: map[string]string{"brokerId": "201"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-202", Labels: map[string]string{"brokerId": "202"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-301", Labels: map[string]string{"brokerId": "301"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-302", Labels: map[string]string{"brokerId": "302"}}},
			},
			errorExpected: true,
		},
		{
			testName: "Pod is not deleted when the first snapshot reports an out-of-sync replica",
			kafkaCluster: v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka"},
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{{Id: 101}, {Id: 102}},
					RollingUpgradeConfig: v1beta1.RollingUpgradeConfig{
						FailureThreshold:                    1,
						ConcurrentBrokerRestartCountPerRack: 1,
					},
				},
				Status: v1beta1.KafkaClusterStatus{State: v1beta1.KafkaClusterRollingUpgrading},
			},
			desiredPod: &corev1.Pod{},
			currentPod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "kafka-102", Labels: map[string]string{"brokerId": "102"}}},
			pods: []corev1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-101", Labels: map[string]string{"brokerId": "101"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-102", Labels: map[string]string{"brokerId": "102"}}},
			},
			allOfflineReplicas:    []int32{},
			outOfSyncReplicas:     []int32{101},
			healthyAfterFirstRead: true,
			errorExpected:         true,
		},
		{
			testName: "Pod is deleted if allowed concurrent restarts is default and failure threshold is not reached",
			kafkaCluster: v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kafka",
					Namespace: "kafka",
				},
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{
						{Id: 101, ReadOnlyConfig: "broker.rack=az1"},
						{Id: 102, ReadOnlyConfig: "broker.rack=az1"},
						{Id: 201, ReadOnlyConfig: "broker.rack=az2"},
						{Id: 202, ReadOnlyConfig: "broker.rack=az2"},
						{Id: 301, ReadOnlyConfig: "broker.rack=az3"},
						{Id: 302, ReadOnlyConfig: "broker.rack=az3"}},
					RollingUpgradeConfig: v1beta1.RollingUpgradeConfig{
						FailureThreshold:                    1,
						ConcurrentBrokerRestartCountPerRack: 1,
					},
				},
				Status: v1beta1.KafkaClusterStatus{State: v1beta1.KafkaClusterRollingUpgrading},
			},
			desiredPod: &corev1.Pod{},
			currentPod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "kafka-102", Labels: map[string]string{"brokerId": "102"}}},
			pods: []corev1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-101", Labels: map[string]string{"brokerId": "101"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-102", Labels: map[string]string{"brokerId": "102"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-201", Labels: map[string]string{"brokerId": "201"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-202", Labels: map[string]string{"brokerId": "202"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-301", Labels: map[string]string{"brokerId": "301"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-302", Labels: map[string]string{"brokerId": "302"}}},
			},
			allOfflineReplicas: []int32{},
			outOfSyncReplicas:  []int32{},
			errorExpected:      false,
		},
		{
			testName: "Pod is not deleted if pod is restarting in another AZ, even if allowed concurrent restarts is not reached",
			kafkaCluster: v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kafka",
					Namespace: "kafka",
				},
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{
						{Id: 101, ReadOnlyConfig: "broker.rack=az1"},
						{Id: 102, ReadOnlyConfig: "broker.rack=az1"},
						{Id: 201, ReadOnlyConfig: "broker.rack=az2"},
						{Id: 202, ReadOnlyConfig: "broker.rack=az2"},
						{Id: 301, ReadOnlyConfig: "broker.rack=az3"},
						{Id: 302, ReadOnlyConfig: "broker.rack=az3"}},
					RollingUpgradeConfig: v1beta1.RollingUpgradeConfig{
						FailureThreshold:                    2,
						ConcurrentBrokerRestartCountPerRack: 2,
					},
				},
				Status: v1beta1.KafkaClusterStatus{State: v1beta1.KafkaClusterRollingUpgrading},
			},
			desiredPod: &corev1.Pod{},
			currentPod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "kafka-201", Labels: map[string]string{"brokerId": "201"}}},
			pods: []corev1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-101", Labels: map[string]string{"brokerId": "101"}, DeletionTimestamp: &metav1.Time{Time: time.Now()}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-102", Labels: map[string]string{"brokerId": "102"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-201", Labels: map[string]string{"brokerId": "201"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-202", Labels: map[string]string{"brokerId": "202"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-301", Labels: map[string]string{"brokerId": "301"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-302", Labels: map[string]string{"brokerId": "302"}}},
			},
			ccStatus: &scale.StatusTaskResult{
				State: &ccTypes.StateResult{
					AnalyzerState: ccTypes.AnalyzerState{ReadyGoals: []ccTypes.Goal{ccTypes.RackAwareDistributionGoal}},
					AnomalyDetectorState: ccTypes.AnomalyDetectorState{
						RecentGoalViolations: []ccTypes.AnomalyDetails{{UnfixableViolatedGoals: []ccTypes.Goal{}, FixableViolatedGoals: []ccTypes.Goal{}}},
					},
				},
			},
			errorExpected: true,
		},
		{
			testName: "Pod is not deleted if failure is in another AZ, even if allowed concurrent restarts is not reached",
			kafkaCluster: v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kafka",
					Namespace: "kafka",
				},
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{
						{Id: 101, ReadOnlyConfig: "broker.rack=az1"},
						{Id: 102, ReadOnlyConfig: "broker.rack=az1"},
						{Id: 201, ReadOnlyConfig: "broker.rack=az2"},
						{Id: 202, ReadOnlyConfig: "broker.rack=az2"},
						{Id: 301, ReadOnlyConfig: "broker.rack=az3"},
						{Id: 302, ReadOnlyConfig: "broker.rack=az3"}},
					RollingUpgradeConfig: v1beta1.RollingUpgradeConfig{
						FailureThreshold:                    2,
						ConcurrentBrokerRestartCountPerRack: 2,
					},
				},
				Status: v1beta1.KafkaClusterStatus{State: v1beta1.KafkaClusterRollingUpgrading},
			},
			desiredPod: &corev1.Pod{},
			currentPod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "kafka-101", Labels: map[string]string{"brokerId": "101"}}},
			pods: []corev1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-101", Labels: map[string]string{"brokerId": "101"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-102", Labels: map[string]string{"brokerId": "102"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-201", Labels: map[string]string{"brokerId": "201"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-202", Labels: map[string]string{"brokerId": "202"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-301", Labels: map[string]string{"brokerId": "301"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-302", Labels: map[string]string{"brokerId": "302"}}},
			},
			allOfflineReplicas: []int32{},
			outOfSyncReplicas:  []int32{201},
			errorExpected:      true,
		},
		{
			testName: "Pod is deleted if all pods are running and CC RackAwareDistributionGoal is not ready and allowed concurrent restarts is not reached",
			kafkaCluster: v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kafka",
					Namespace: "kafka",
				},
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{
						{Id: 101, ReadOnlyConfig: "broker.rack=az1"},
						{Id: 102, ReadOnlyConfig: "broker.rack=az1"},
						{Id: 201, ReadOnlyConfig: "broker.rack=az2"},
						{Id: 202, ReadOnlyConfig: "broker.rack=az2"},
						{Id: 301, ReadOnlyConfig: "broker.rack=az3"},
						{Id: 302, ReadOnlyConfig: "broker.rack=az3"}},
					RollingUpgradeConfig: v1beta1.RollingUpgradeConfig{
						FailureThreshold:                    2,
						ConcurrentBrokerRestartCountPerRack: 2,
					},
				},
				Status: v1beta1.KafkaClusterStatus{State: v1beta1.KafkaClusterRollingUpgrading},
			},
			desiredPod: &corev1.Pod{},
			currentPod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "kafka-102", Labels: map[string]string{"brokerId": "102"}}},
			pods: []corev1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-101", Labels: map[string]string{"brokerId": "101"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-102", Labels: map[string]string{"brokerId": "102"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-201", Labels: map[string]string{"brokerId": "201"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-202", Labels: map[string]string{"brokerId": "202"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-301", Labels: map[string]string{"brokerId": "301"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-302", Labels: map[string]string{"brokerId": "302"}}},
			},
			allOfflineReplicas: []int32{},
			outOfSyncReplicas:  []int32{101},
			errorExpected:      false,
		},
		{
			testName: "Pod is deleted if failure is in same AZ and allowed concurrent restarts is not reached",
			kafkaCluster: v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kafka",
					Namespace: "kafka",
				},
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{
						{Id: 101, ReadOnlyConfig: "broker.rack=az1"},
						{Id: 102, ReadOnlyConfig: "broker.rack=az1"},
						{Id: 201, ReadOnlyConfig: "broker.rack=az2"},
						{Id: 202, ReadOnlyConfig: "broker.rack=az2"},
						{Id: 301, ReadOnlyConfig: "broker.rack=az3"},
						{Id: 302, ReadOnlyConfig: "broker.rack=az3"}},
					RollingUpgradeConfig: v1beta1.RollingUpgradeConfig{
						FailureThreshold:                    2,
						ConcurrentBrokerRestartCountPerRack: 2,
					},
				},
				Status: v1beta1.KafkaClusterStatus{State: v1beta1.KafkaClusterRollingUpgrading},
			},
			desiredPod: &corev1.Pod{},
			currentPod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "kafka-102", Labels: map[string]string{"brokerId": "102"}}},
			pods: []corev1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-101", Labels: map[string]string{"brokerId": "101"}, DeletionTimestamp: &metav1.Time{Time: time.Now()}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-102", Labels: map[string]string{"brokerId": "102"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-201", Labels: map[string]string{"brokerId": "201"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-202", Labels: map[string]string{"brokerId": "202"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-301", Labels: map[string]string{"brokerId": "301"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-302", Labels: map[string]string{"brokerId": "302"}}},
			},
			allOfflineReplicas: []int32{},
			outOfSyncReplicas:  []int32{101},
			ccStatus: &scale.StatusTaskResult{
				State: &ccTypes.StateResult{
					AnalyzerState: ccTypes.AnalyzerState{ReadyGoals: []ccTypes.Goal{ccTypes.RackAwareDistributionGoal}},
					AnomalyDetectorState: ccTypes.AnomalyDetectorState{
						RecentGoalViolations: []ccTypes.AnomalyDetails{{UnfixableViolatedGoals: []ccTypes.Goal{}, FixableViolatedGoals: []ccTypes.Goal{}}},
					},
				},
			},
			errorExpected: false,
		},
		{
			testName: "Pod is not deleted if pod is restarting in another AZ, if brokers per AZ < tolerated failures",
			kafkaCluster: v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kafka",
					Namespace: "kafka",
				},
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{
						{Id: 101, ReadOnlyConfig: "broker.rack=az1"},
						{Id: 201, ReadOnlyConfig: "broker.rack=az2"},
						{Id: 301, ReadOnlyConfig: "broker.rack=az3"},
					},
					RollingUpgradeConfig: v1beta1.RollingUpgradeConfig{
						FailureThreshold:                    2,
						ConcurrentBrokerRestartCountPerRack: 2,
					},
				},
				Status: v1beta1.KafkaClusterStatus{State: v1beta1.KafkaClusterRollingUpgrading},
			},
			desiredPod: &corev1.Pod{},
			currentPod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "kafka-201", Labels: map[string]string{"brokerId": "201"}}},
			pods: []corev1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-101", Labels: map[string]string{"brokerId": "101"}, DeletionTimestamp: &metav1.Time{Time: time.Now()}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-201", Labels: map[string]string{"brokerId": "201"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-301", Labels: map[string]string{"brokerId": "301"}}},
			},
			ccStatus: &scale.StatusTaskResult{
				State: &ccTypes.StateResult{
					AnalyzerState: ccTypes.AnalyzerState{ReadyGoals: []ccTypes.Goal{ccTypes.RackAwareDistributionGoal}},
					AnomalyDetectorState: ccTypes.AnomalyDetectorState{
						RecentGoalViolations: []ccTypes.AnomalyDetails{{UnfixableViolatedGoals: []ccTypes.Goal{}, FixableViolatedGoals: []ccTypes.Goal{}}},
					},
				},
			},
			errorExpected: true,
		},
		{
			testName: "Pod is not deleted if there are out-of-sync replicas in another AZ, if brokers per AZ < tolerated failures",
			kafkaCluster: v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kafka",
					Namespace: "kafka",
				},
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{
						{Id: 101, ReadOnlyConfig: "broker.rack=az1"},
						{Id: 201, ReadOnlyConfig: "broker.rack=az2"},
						{Id: 301, ReadOnlyConfig: "broker.rack=az3"},
					},
					RollingUpgradeConfig: v1beta1.RollingUpgradeConfig{
						FailureThreshold:                    2,
						ConcurrentBrokerRestartCountPerRack: 2,
					},
				},
				Status: v1beta1.KafkaClusterStatus{State: v1beta1.KafkaClusterRollingUpgrading},
			},
			desiredPod: &corev1.Pod{},
			currentPod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "kafka-201", Labels: map[string]string{"brokerId": "201"}}},
			pods: []corev1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-101", Labels: map[string]string{"brokerId": "101"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-201", Labels: map[string]string{"brokerId": "201"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-301", Labels: map[string]string{"brokerId": "301"}}},
			},
			allOfflineReplicas: []int32{},
			outOfSyncReplicas:  []int32{101},
			errorExpected:      true,
		},
		{
			testName: "Pod is not deleted if there are offline replicas in another AZ, if brokers per AZ < tolerated failures",
			kafkaCluster: v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kafka",
					Namespace: "kafka",
				},
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{
						{Id: 101, ReadOnlyConfig: "broker.rack=az1"},
						{Id: 201, ReadOnlyConfig: "broker.rack=az2"},
						{Id: 301, ReadOnlyConfig: "broker.rack=az3"},
					},
					RollingUpgradeConfig: v1beta1.RollingUpgradeConfig{
						FailureThreshold:                    2,
						ConcurrentBrokerRestartCountPerRack: 2,
					},
				},
				Status: v1beta1.KafkaClusterStatus{State: v1beta1.KafkaClusterRollingUpgrading},
			},
			desiredPod: &corev1.Pod{},
			currentPod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "kafka-201", Labels: map[string]string{"brokerId": "201"}}},
			pods: []corev1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-101", Labels: map[string]string{"brokerId": "101"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-201", Labels: map[string]string{"brokerId": "201"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-301", Labels: map[string]string{"brokerId": "301"}}},
			},
			allOfflineReplicas: []int32{101},
			outOfSyncReplicas:  []int32{},
			errorExpected:      true,
		},
		{
			testName: "Pod is not deleted if pod is restarting in another AZ, if broker rack value contains dashes",
			kafkaCluster: v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kafka",
					Namespace: "kafka",
				},
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{
						{Id: 101, ReadOnlyConfig: "broker.rack=az-1"},
						{Id: 201, ReadOnlyConfig: "broker.rack=az-2"},
						{Id: 301, ReadOnlyConfig: "broker.rack=az-3"},
					},
					RollingUpgradeConfig: v1beta1.RollingUpgradeConfig{
						FailureThreshold:                    2,
						ConcurrentBrokerRestartCountPerRack: 2,
					},
				},
				Status: v1beta1.KafkaClusterStatus{State: v1beta1.KafkaClusterRollingUpgrading},
			},
			desiredPod: &corev1.Pod{},
			currentPod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "kafka-201", Labels: map[string]string{"brokerId": "201"}}},
			pods: []corev1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-101", Labels: map[string]string{"brokerId": "101"}, DeletionTimestamp: &metav1.Time{Time: time.Now()}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-201", Labels: map[string]string{"brokerId": "201"}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "kafka-301", Labels: map[string]string{"brokerId": "301"}}},
			},
			ccStatus: &scale.StatusTaskResult{
				State: &ccTypes.StateResult{
					AnalyzerState: ccTypes.AnalyzerState{ReadyGoals: []ccTypes.Goal{ccTypes.RackAwareDistributionGoal}},
					AnomalyDetectorState: ccTypes.AnomalyDetectorState{
						RecentGoalViolations: []ccTypes.AnomalyDetails{{UnfixableViolatedGoals: []ccTypes.Goal{}, FixableViolatedGoals: []ccTypes.Goal{}}},
					},
				},
			},
			errorExpected: true,
		},
	}

	for _, test := range testCases {
		t.Run(test.testName, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockClient := mocks.NewMockClient(mockCtrl)
			mockKafkaClientProvider := new(kafkaclient.MockedProvider)
			setClusterControllerOwnerRef(test.currentPod, &test.kafkaCluster)
			for i := range test.pods {
				setClusterControllerOwnerRef(&test.pods[i], &test.kafkaCluster)
			}
			r := New(mockClient, mockClient, &test.kafkaCluster, mockKafkaClientProvider)

			// Mock client
			mockClient.EXPECT().List(
				context.TODO(),
				gomock.AssignableToTypeOf(&corev1.PodList{}),
				client.InNamespace("kafka"),
				gomock.Any(),
			).Do(func(ctx context.Context, list *corev1.PodList, opts ...client.ListOption) {
				list.Items = test.pods
			}).Return(nil)
			if !test.errorExpected {
				mockClient.EXPECT().Delete(context.TODO(), test.currentPod, client.Preconditions{UID: &test.currentPod.UID, ResourceVersion: &test.currentPod.ResourceVersion}).Return(nil)
			}

			health := &replicaHealthStub{
				allOfflineReplicas:    test.allOfflineReplicas,
				outOfSyncReplicas:     test.outOfSyncReplicas,
				healthyAfterFirstRead: test.healthyAfterFirstRead,
			}
			wantHealthCalls := 0
			if test.allOfflineReplicas != nil || test.outOfSyncReplicas != nil {
				wantHealthCalls = 1
			}
			mockKafkaClientProvider.On("NewFromCluster", mockClient, &test.kafkaCluster).Return(health, func() {}, nil)

			// Mock Cruise Control client
			mockCruiseControl := controllerMocks.NewMockCruiseControlScaler(mockCtrl)
			if test.ccStatus != nil {
				mockCruiseControl.EXPECT().Status(context.Background()).Return(*test.ccStatus, nil)
			}
			r.CruiseControlScalerFactory = controllerMocks.NewMockScaleFactory(mockCruiseControl)

			// Call the reconcileBrokerPodUpdate function with the provided test.desiredPod and test.currentPod
			err := r.reconcileBrokerPodUpdate(logf.Log, test.desiredPod, test.currentPod, reflect.TypeOf(test.desiredPod), false)
			assert.Equal(t, wantHealthCalls, health.calls, "Kafka health reads")

			// Test that the expected error is returned
			if test.errorExpected {
				assert.NotNil(t, err, "Expected an error but got nil")
			} else {
				assert.Nil(t, err, "Expected no error but got one")
			}
		})
	}
}

func TestGetBrokerAzMap(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		testName      string
		kafkaCluster  v1beta1.KafkaCluster
		expectedAzMap map[int32]string
	}{
		{
			testName: "Brokers have different AZs if no broker rack value is set",
			kafkaCluster: v1beta1.KafkaCluster{
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{
						{Id: 101, ReadOnlyConfig: ""},
						{Id: 201, ReadOnlyConfig: ""},
						{Id: 301, ReadOnlyConfig: ""},
					},
				},
			},
			expectedAzMap: map[int32]string{101: "101", 201: "201", 301: "301"},
		},
		{
			testName: "Brokers have different AZs if one broker has no broker rack value set",
			kafkaCluster: v1beta1.KafkaCluster{
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{
						{Id: 101, ReadOnlyConfig: "broker.rack=az1"},
						{Id: 102, ReadOnlyConfig: ""},
						{Id: 201, ReadOnlyConfig: "broker.rack=az2"},
						{Id: 202, ReadOnlyConfig: "broker.rack=az2"},
						{Id: 301, ReadOnlyConfig: "broker.rack=az3"},
						{Id: 302, ReadOnlyConfig: "broker.rack=az3"},
					},
				},
			},
			expectedAzMap: map[int32]string{101: "101", 102: "102", 201: "201", 202: "202", 301: "301", 302: "302"},
		},
		{
			testName: "Brokers have different AZs if read only configs is a corrupted string for one broker",
			kafkaCluster: v1beta1.KafkaCluster{
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{
						{Id: 101, ReadOnlyConfig: "broker.rack;az1"},
						{Id: 201, ReadOnlyConfig: "broker.rack=az2"},
						{Id: 301, ReadOnlyConfig: "broker.rack=az3"},
					},
				},
			},
			expectedAzMap: map[int32]string{101: "101", 201: "201", 301: "301"},
		},
		{
			testName: "Brokers have correct AZs if read only configs is valid for all brokers",
			kafkaCluster: v1beta1.KafkaCluster{
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{
						{Id: 101, ReadOnlyConfig: "broker.rack=az-1"},
						{Id: 102, ReadOnlyConfig: "broker.rack=az-1"},
						{Id: 201, ReadOnlyConfig: "broker.rack=az-2"},
						{Id: 202, ReadOnlyConfig: "broker.rack=az-2"},
						{Id: 301, ReadOnlyConfig: "broker.rack=az-3"},
						{Id: 302, ReadOnlyConfig: "broker.rack=az-3"},
					},
				},
			},
			expectedAzMap: map[int32]string{
				101: "az-1",
				102: "az-1",
				201: "az-2",
				202: "az-2",
				301: "az-3",
				302: "az-3",
			},
		},
	}

	for _, test := range testCases {
		t.Run(test.testName, func(t *testing.T) {
			azMap := getBrokerAzMap(&test.kafkaCluster)
			assert.Equal(t, test.expectedAzMap, azMap)
		})
	}
}

func TestBrokerNeedsVersionUpdate(t *testing.T) {
	t.Parallel()
	const clusterImage = "apache/kafka:3.4.0"
	const updatedImage = "apache/kafka:3.5.0"

	testCases := []struct {
		testName     string
		brokerID     int32
		brokerConfig v1beta1.BrokerConfig
		clusterImage string
		brokersState map[string]v1beta1.BrokerState
		expected     bool
	}{
		{
			testName:     "no existing status entry triggers update",
			brokerID:     0,
			brokerConfig: v1beta1.BrokerConfig{},
			clusterImage: clusterImage,
			brokersState: map[string]v1beta1.BrokerState{},
			expected:     true,
		},
		{
			testName:     "status entry with empty version triggers update",
			brokerID:     0,
			brokerConfig: v1beta1.BrokerConfig{},
			clusterImage: clusterImage,
			brokersState: map[string]v1beta1.BrokerState{
				"0": {Image: clusterImage, Version: ""},
			},
			expected: true,
		},
		{
			testName:     "status entry with different image triggers update",
			brokerID:     0,
			brokerConfig: v1beta1.BrokerConfig{},
			clusterImage: updatedImage,
			brokersState: map[string]v1beta1.BrokerState{
				"0": {Image: clusterImage, Version: "3.4.0"},
			},
			expected: true,
		},
		{
			testName:     "status up to date with cluster image skips update",
			brokerID:     0,
			brokerConfig: v1beta1.BrokerConfig{},
			clusterImage: clusterImage,
			brokersState: map[string]v1beta1.BrokerState{
				"0": {Image: clusterImage, Version: "3.4.0"},
			},
			expected: false,
		},
		{
			testName:     "broker-level image override used instead of cluster image",
			brokerID:     0,
			brokerConfig: v1beta1.BrokerConfig{Image: "apache/kafka:3.4.1"},
			clusterImage: clusterImage,
			brokersState: map[string]v1beta1.BrokerState{
				"0": {Image: "apache/kafka:3.4.1", Version: "3.4.1"},
			},
			expected: false,
		},
		{
			testName:     "broker-level image override differs from recorded image triggers update",
			brokerID:     0,
			brokerConfig: v1beta1.BrokerConfig{Image: "apache/kafka:3.5.0"},
			clusterImage: clusterImage,
			brokersState: map[string]v1beta1.BrokerState{
				"0": {Image: "apache/kafka:3.4.1", Version: "3.4.1"},
			},
			expected: true,
		},
		{
			testName:     "correct state for one broker does not suppress update for another",
			brokerID:     1,
			brokerConfig: v1beta1.BrokerConfig{},
			clusterImage: clusterImage,
			brokersState: map[string]v1beta1.BrokerState{
				"0": {Image: clusterImage, Version: "3.4.0"},
			},
			expected: true,
		},
	}

	for _, test := range testCases {
		test := test
		t.Run(test.testName, func(t *testing.T) {
			t.Parallel()
			r := Reconciler{
				Reconciler: resources.Reconciler{
					KafkaCluster: &v1beta1.KafkaCluster{
						Spec: v1beta1.KafkaClusterSpec{
							ClusterImage: test.clusterImage,
						},
						Status: v1beta1.KafkaClusterStatus{
							BrokersState: test.brokersState,
						},
					},
				},
			}
			assert.Equal(t, test.expected, r.brokerNeedsVersionUpdate(test.brokerID, &test.brokerConfig))
		})
	}
}

func TestControllersBlockingKRaftQuorum(t *testing.T) {
	makePod := func(brokerID, isController string, ready bool) corev1.Pod {
		readyStatus := corev1.ConditionFalse
		if ready {
			readyStatus = corev1.ConditionTrue
		}
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{
					v1beta1.BrokerIdLabelKey:    brokerID,
					v1beta1.IsControllerNodeKey: isController,
				},
			},
			Status: corev1.PodStatus{
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: readyStatus}},
			},
		}
	}

	makeStoppedHelperPod := func(brokerID string, kafkaReady bool) corev1.Pod {
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{
					v1beta1.BrokerIdLabelKey:    brokerID,
					v1beta1.IsControllerNodeKey: "true",
				},
			},
			Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				Containers:    []corev1.Container{{Name: ContainerName}, {Name: "helper"}},
			},
			Status: corev1.PodStatus{
				Phase:      corev1.PodRunning,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}},
				ContainerStatuses: []corev1.ContainerStatus{
					{Name: ContainerName, Ready: kafkaReady, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
					{Name: "helper", Ready: false, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
				},
			},
		}
	}

	makeCluster := func(kRaftMode bool, controllerIDs []int32, brokerOnlyIDs []int32) *v1beta1.KafkaCluster {
		brokers := make([]v1beta1.Broker, 0, len(controllerIDs)+len(brokerOnlyIDs))
		for _, id := range brokerOnlyIDs {
			brokers = append(brokers, v1beta1.Broker{Id: id, BrokerConfig: &v1beta1.BrokerConfig{Roles: []string{v1beta1.BrokerNodeProcessRole}}})
		}
		for _, id := range controllerIDs {
			brokers = append(brokers, v1beta1.Broker{Id: id, BrokerConfig: &v1beta1.BrokerConfig{Roles: []string{v1beta1.ControllerNodeProcessRole, v1beta1.BrokerNodeProcessRole}}})
		}
		return &v1beta1.KafkaCluster{
			Spec: v1beta1.KafkaClusterSpec{
				KRaftMode: kRaftMode,
				Brokers:   brokers,
			},
		}
	}

	tests := []struct {
		testName   string
		cluster    *v1beta1.KafkaCluster
		pods       []corev1.Pod
		currentPod *corev1.Pod
		expected   []string
	}{
		{
			testName: "not KRaft mode never gates",
			cluster:  makeCluster(false, []int32{1, 2}, []int32{0}),
			pods: []corev1.Pod{
				makePod("0", "false", true),
				makePod("1", "true", false),
				makePod("2", "true", true),
			},
			currentPod: func() *corev1.Pod { p := makePod("2", "true", true); return &p }(),
			expected:   nil,
		},
		{
			testName: "rolling a broker-only node is not gated on controller readiness",
			cluster:  makeCluster(true, []int32{1, 2}, []int32{0}),
			pods: []corev1.Pod{
				makePod("0", "false", true),
				makePod("1", "true", false),
				makePod("2", "true", true),
			},
			currentPod: func() *corev1.Pod { p := makePod("0", "false", true); return &p }(),
			expected:   nil,
		},
		{
			testName: "all controllers ready",
			cluster:  makeCluster(true, []int32{1, 2}, []int32{0}),
			pods: []corev1.Pod{
				makePod("0", "false", true),
				makePod("1", "true", true),
				makePod("2", "true", true),
			},
			currentPod: func() *corev1.Pod { p := makePod("1", "true", true); return &p }(),
			expected:   nil,
		},
		{
			testName: "other not-ready controller blocks rolling a controller",
			cluster:  makeCluster(true, []int32{1, 2}, []int32{0}),
			pods: []corev1.Pod{
				makePod("0", "false", true),
				makePod("1", "true", false),
				makePod("2", "true", true),
			},
			currentPod: func() *corev1.Pod { p := makePod("2", "true", true); return &p }(),
			expected:   []string{"1"},
		},
		{
			testName: "the controller being reconciled is excluded even when not ready",
			cluster:  makeCluster(true, []int32{1, 2}, nil),
			pods: []corev1.Pod{
				makePod("1", "true", false),
				makePod("2", "true", true),
			},
			currentPod: func() *corev1.Pod { p := makePod("1", "true", false); return &p }(),
			expected:   nil,
		},
		{
			testName: "not-ready broker-only node is ignored",
			cluster:  makeCluster(true, []int32{1}, []int32{0}),
			pods: []corev1.Pod{
				makePod("0", "false", false),
				makePod("1", "true", true),
			},
			currentPod: func() *corev1.Pod { p := makePod("1", "true", true); return &p }(),
			expected:   nil,
		},
		{
			testName: "combined node counts as a controller",
			cluster:  makeCluster(true, []int32{0, 1}, nil),
			pods: []corev1.Pod{
				makePod("0", "true", false),
				makePod("1", "true", true),
			},
			currentPod: func() *corev1.Pod { p := makePod("1", "true", true); return &p }(),
			expected:   []string{"0"},
		},
		{
			testName: "configured controller without a Pod blocks replacement",
			cluster:  makeCluster(true, []int32{0, 1, 2}, nil),
			pods: []corev1.Pod{
				makePod("0", "true", true),
				makePod("2", "true", true),
			},
			currentPod: func() *corev1.Pod { p := makePod("0", "true", true); return &p }(),
			expected:   []string{"1"},
		},
		{
			testName: "configured controller whose existing Pod is not labelled as controller yet does not block",
			cluster:  makeCluster(true, []int32{0, 1, 2}, nil),
			pods: []corev1.Pod{
				makePod("0", "true", true),
				makePod("1", "true", true),
				makePod("2", "false", true),
			},
			currentPod: func() *corev1.Pod { p := makePod("0", "true", true); return &p }(),
			expected:   nil,
		},
		{
			testName: "current controller with stopped helper and unready kafka needs no check",
			cluster:  makeCluster(true, []int32{0, 1, 2}, nil),
			pods: []corev1.Pod{
				makeStoppedHelperPod("0", false),
				makePod("1", "true", false),
				makePod("2", "true", true),
			},
			currentPod: func() *corev1.Pod { p := makeStoppedHelperPod("0", false); return &p }(),
			expected:   nil,
		},
		{
			testName: "other controller with stopped helper and ready kafka counts as ready for quorum",
			cluster:  makeCluster(true, []int32{0, 1, 2}, nil),
			pods: []corev1.Pod{
				makeStoppedHelperPod("0", true),
				makeStoppedHelperPod("1", true),
				makePod("2", "true", true),
			},
			currentPod: func() *corev1.Pod { p := makeStoppedHelperPod("0", true); return &p }(),
			expected:   nil,
		},
		{
			testName: "ordinary restart is blocked by peer controller with stopped helper and ready kafka",
			cluster:  makeCluster(true, []int32{0, 1, 2}, nil),
			pods: []corev1.Pod{
				makePod("0", "true", true),
				makeStoppedHelperPod("1", true),
				makePod("2", "true", true),
			},
			currentPod: func() *corev1.Pod { p := makePod("2", "true", true); return &p }(),
			expected:   []string{"1"},
		},
	}

	for _, test := range tests {
		t.Run(test.testName, func(t *testing.T) {
			r := &Reconciler{Reconciler: resources.Reconciler{KafkaCluster: test.cluster}}
			assert.Equal(t, test.expected, r.controllersBlockingKRaftQuorum(test.pods, test.currentPod))
		})
	}
}

func TestGetPodsInTerminatingOrPendingState(t *testing.T) {
	t.Parallel()

	now := metav1.Now()
	pods := []corev1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "unscheduled-pending"},
			Status:     corev1.PodStatus{Phase: corev1.PodPending},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "waiting-container"},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{
					{Name: "kafka", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "terminating-and-waiting", DeletionTimestamp: &now},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
				ContainerStatuses: []corev1.ContainerStatus{
					{Name: "kafka", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "running-healthy"},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{
					{Name: "kafka", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
				},
			},
		},
	}

	got := getPodsInTerminatingOrPendingState(pods)
	names := make([]string, 0, len(got))
	for _, p := range got {
		names = append(names, p.Name)
	}
	require.Equal(t, []string{"unscheduled-pending", "waiting-container", "terminating-and-waiting"}, names)
}

func TestReconcileKRaftBootstrapRequiresOwnedConfiguredController(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	boolTrue := true
	for _, tc := range []struct {
		name             string
		ownerUID         types.UID
		podBrokerID      string
		bootstrapped     bool
		wantBootstrapped bool
		wantFormatFlag   string
	}{
		{
			name:             "ignores ready controller pod owned by another cluster",
			ownerUID:         types.UID("other-cluster-uid"),
			podBrokerID:      "1",
			wantBootstrapped: false,
			wantFormatFlag:   "--standalone",
		},
		{
			name:             "ignores ready pod whose broker ID is not a configured controller",
			ownerUID:         types.UID("cluster-uid"),
			podBrokerID:      "2",
			wantBootstrapped: false,
			wantFormatFlag:   "--standalone",
		},
		{
			name:             "bootstraps when an owned configured controller pod is ready",
			ownerUID:         types.UID("cluster-uid"),
			podBrokerID:      "1",
			wantBootstrapped: true,
			wantFormatFlag:   "--no-initial-controllers",
		},
		{
			name:             "forms no second quorum when no controller pod is ready",
			ownerUID:         types.UID("cluster-uid"),
			podBrokerID:      "2",
			bootstrapped:     true,
			wantBootstrapped: true,
			wantFormatFlag:   "--no-initial-controllers",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			scheme := newKafkaTestScheme(t)

			cluster := newRecoveryTestCluster(0, 1, 2)
			cluster.Spec.KRaftMode = true
			cluster.Spec.ReadOnlyConfig = "kraft.dynamicControllerQuorum.enabled=true"
			cluster.Spec.ListenersConfig.InternalListeners = append(cluster.Spec.ListenersConfig.InternalListeners, v1beta1.InternalListenerConfig{
				CommonListenerSpec: v1beta1.CommonListenerSpec{
					Name:          "controller",
					Type:          "plaintext",
					ContainerPort: 29093,
				},
				UsedForControllerCommunication: true,
			})
			for i := range cluster.Spec.Brokers {
				cluster.Spec.Brokers[i].BrokerConfig.Image = "kafka:4.1.0"
				cluster.Spec.Brokers[i].BrokerConfig.Roles = []string{v1beta1.ControllerNodeProcessRole}
				cluster.Spec.Brokers[i].BrokerConfig.StorageConfigs = nil
			}
			cluster.Spec.Brokers[2].BrokerConfig.Roles = []string{v1beta1.BrokerNodeProcessRole}
			cluster.Status.ClusterID = "kraft-cluster-id"
			cluster.Status.KRaftDynamicQuorumBootstrapped = tc.bootstrapped

			readyPodLabels := brokerTestLabels(cluster.Name, tc.podBrokerID)
			readyPodLabels[v1beta1.IsControllerNodeKey] = configValueTrue
			readyPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster-existing-ready",
					Namespace: cluster.Namespace,
					Labels:    readyPodLabels,
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: v1beta1.GroupVersion.String(),
						Kind:       "KafkaCluster",
						Name:       cluster.Name,
						UID:        tc.ownerUID,
						Controller: &boolTrue,
					}},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{{
						Type:   corev1.PodReady,
						Status: corev1.ConditionTrue,
					}},
				},
			}

			c := fake.NewClientBuilder().WithScheme(scheme).
				WithStatusSubresource(cluster).
				WithObjects(cluster, readyPod).Build()
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

			provider := &kafkaclient.MockedProvider{}
			kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
			require.NoError(t, err)
			provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)

			r := New(c, c, cluster, provider)
			_ = r.Reconcile(logr.Discard())

			stored := &v1beta1.KafkaCluster{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), stored))
			require.Equal(t, tc.wantBootstrapped, stored.Status.KRaftDynamicQuorumBootstrapped)

			var ctrl0Pods corev1.PodList
			require.NoError(t, c.List(ctx, &ctrl0Pods, client.InNamespace(cluster.Namespace), client.MatchingLabels(brokerTestLabels(cluster.Name, "0"))))
			require.Len(t, ctrl0Pods.Items, 1)
			require.Contains(t, ctrl0Pods.Items[0].Spec.Containers[0].Env, corev1.EnvVar{
				Name:  "KRAFT_STORAGE_FORMAT_FLAG",
				Value: tc.wantFormatFlag,
			})
		})
	}
}

func TestCheckRollingUpgradeGatesOwnershipRules(t *testing.T) {
	t.Parallel()

	newCluster := func(kraftMode bool) *v1beta1.KafkaCluster {
		cluster := newRecoveryTestCluster(0, 1)
		cluster.Spec.KRaftMode = kraftMode
		if kraftMode {
			for i := range cluster.Spec.Brokers {
				cluster.Spec.Brokers[i].BrokerConfig.Roles = []string{"controller", "broker"}
			}
		}
		return cluster
	}

	makePod := func(cluster *v1beta1.KafkaCluster, name, brokerID string, phase corev1.PodPhase, ready bool, owner *v1beta1.KafkaCluster) *corev1.Pod {
		labels := brokerTestLabels(cluster.Name, brokerID)
		if cluster.Spec.KRaftMode {
			labels[v1beta1.IsControllerNodeKey] = configValueTrue
		}
		condStatus := corev1.ConditionFalse
		if ready {
			condStatus = corev1.ConditionTrue
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cluster.Namespace, Labels: labels},
			Status: corev1.PodStatus{
				Phase:      phase,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: condStatus}},
			},
		}
		if owner != nil {
			setClusterControllerOwnerRef(pod, owner)
		}
		return pod
	}

	foreignOwner := func(cluster *v1beta1.KafkaCluster) *v1beta1.KafkaCluster {
		other := cluster.DeepCopy()
		other.UID = "other-cluster-uid"
		return other
	}

	t.Run("foreign-controlled pod does not satisfy required broker pod count", func(t *testing.T) {
		t.Parallel()
		cluster := newCluster(false)
		pod0 := makePod(cluster, "test-cluster-0-ok", "0", corev1.PodRunning, true, cluster)
		foreignPod1 := makePod(cluster, "test-cluster-1-foreign", "1", corev1.PodRunning, true, foreignOwner(cluster))

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithObjects(cluster, pod0, foreignPod1).Build()
		r := New(c, c, cluster, &kafkaclient.MockedProvider{})
		err := r.checkRollingUpgradeGates(logr.Discard(), pod0)
		require.ErrorAs(t, err, &errorfactory.ReconcileRollingUpgrade{})
		require.ErrorContains(t, err, "pod count differs")
	})

	t.Run("ownerless pods satisfy required broker pod count", func(t *testing.T) {
		t.Parallel()
		cluster := newCluster(false)
		pod0 := makePod(cluster, "test-cluster-0-orphan", "0", corev1.PodRunning, true, nil)
		pod1 := makePod(cluster, "test-cluster-1-orphan", "1", corev1.PodRunning, true, nil)

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithObjects(cluster, pod0, pod1).Build()
		provider := &kafkaclient.MockedProvider{}
		provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(&replicaHealthStub{}, func() {}, nil)

		r := New(c, c, cluster, provider)
		require.NoError(t, r.checkRollingUpgradeGates(logr.Discard(), pod0))
	})

	t.Run("foreign-controlled Pending pod does not block rolling upgrade when all managed brokers are Running", func(t *testing.T) {
		t.Parallel()
		cluster := newCluster(false)
		pod0 := makePod(cluster, "test-cluster-0-ok", "0", corev1.PodRunning, true, cluster)
		pod1 := makePod(cluster, "test-cluster-1-ok", "1", corev1.PodRunning, true, cluster)
		foreignPending := makePod(cluster, "test-cluster-99-foreign", "99", corev1.PodPending, false, foreignOwner(cluster))

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithObjects(cluster, pod0, pod1, foreignPending).Build()
		provider := &kafkaclient.MockedProvider{}
		provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(&replicaHealthStub{}, func() {}, nil)

		r := New(c, c, cluster, provider)
		require.NoError(t, r.checkRollingUpgradeGates(logr.Discard(), pod0))
	})

	t.Run("foreign-controlled non-Ready KRaft controller pod does not block KRaft rolling upgrade", func(t *testing.T) {
		t.Parallel()
		cluster := newCluster(true)
		pod0 := makePod(cluster, "test-cluster-0-ok", "0", corev1.PodRunning, true, cluster)
		pod1 := makePod(cluster, "test-cluster-1-ok", "1", corev1.PodRunning, true, cluster)
		foreignController := makePod(cluster, "test-cluster-2-foreign", "2", corev1.PodRunning, false, foreignOwner(cluster))

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithObjects(cluster, pod0, pod1, foreignController).Build()
		provider := &kafkaclient.MockedProvider{}
		provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(&replicaHealthStub{}, func() {}, nil)

		r := New(c, c, cluster, provider)
		require.NoError(t, r.checkRollingUpgradeGates(logr.Discard(), pod0))
	})

	t.Run("ordinary image change of KRaft controller is blocked while another controlled controller is not Ready", func(t *testing.T) {
		t.Parallel()
		cluster := newCluster(true)
		pod0 := makePod(cluster, "test-cluster-0-ok", "0", corev1.PodRunning, true, cluster)
		pod1 := makePod(cluster, "test-cluster-1-not-ready", "1", corev1.PodRunning, false, cluster)

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithObjects(cluster, pod0, pod1).Build()
		r := New(c, c, cluster, &kafkaclient.MockedProvider{})
		err := r.checkRollingUpgradeGates(logr.Discard(), pod0)
		require.ErrorAs(t, err, &errorfactory.ReconcileRollingUpgrade{})
		require.ErrorContains(t, err, "KRaft controller quorum is not stable yet")
	})
}

func TestUpdateBrokerPodLabelsPreservesForeignLabels(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("preserves foreign labels, removes dropped spec labels, adds and updates changed spec labels", func(t *testing.T) {
		t.Parallel()
		cluster := newRecoveryTestCluster(0)
		lastApplied := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-0-pod",
				Namespace: cluster.Namespace,
				Labels: map[string]string{
					v1beta1.BrokerIdLabelKey: "0",
					"app":                    "kafka",
					"spec-keep":              "v1",
					"spec-change":            "old",
					"spec-remove":            "drop-me",
				},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
		}
		current := lastApplied.DeepCopy()
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(current))
		// Another controller added a foreign label to the live Pod.
		current.Labels["external.io/injected"] = "keep-me"
		current.UID = types.UID("uid-label-update")
		setClusterControllerOwnerRef(current, cluster)

		desired := lastApplied.DeepCopy()
		desired.Labels = map[string]string{
			v1beta1.BrokerIdLabelKey: "0",
			"app":                    "kafka",
			"spec-keep":              "v1",
			"spec-change":            "new",
			"spec-add":               "added",
		}

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, current).Build()
		r := New(c, c, cluster, &kafkaclient.MockedProvider{})
		require.NoError(t, r.reconcileBrokerPodUpdate(logr.Discard(), desired, current, reflect.TypeOf(desired), false))

		var got corev1.Pod
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(current), &got))
		require.Equal(t, current.UID, got.UID, "Pod must keep its UID after label update")
		require.Equal(t, "keep-me", got.Labels["external.io/injected"], "foreign label must survive")
		require.Equal(t, "v1", got.Labels["spec-keep"])
		require.Equal(t, "new", got.Labels["spec-change"], "changed spec label must be updated")
		require.Equal(t, "added", got.Labels["spec-add"], "added spec label must be applied")
		_, removedStillPresent := got.Labels["spec-remove"]
		require.False(t, removedStillPresent, "removed spec label must be deleted")

		// Second reconcile on the same Pod removes the previously added label; foreign label and UID must stay.
		desiredSecond := lastApplied.DeepCopy()
		desiredSecond.Labels = map[string]string{
			v1beta1.BrokerIdLabelKey: "0",
			"app":                    "kafka",
			"spec-keep":              "v1",
			"spec-change":            "new",
		}
		require.NoError(t, r.reconcileBrokerPodUpdate(logr.Discard(), desiredSecond, &got, reflect.TypeOf(desiredSecond), false))

		var gotSecond corev1.Pod
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(current), &gotSecond))
		require.Equal(t, current.UID, gotSecond.UID, "Pod must keep its UID on second label update")
		require.Equal(t, "keep-me", gotSecond.Labels["external.io/injected"], "foreign label must survive second update")
		_, addedRemoved := gotSecond.Labels["spec-add"]
		require.False(t, addedRemoved, "label added in first reconcile must be gone after second reconcile")
	})
}

func TestReconcileKafkaPodRechecksDirectClientOnEmptyCache(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cluster := newRecoveryTestCluster(0)
	desiredPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "test-cluster-0-",
			Namespace:    cluster.Namespace,
			Labels:       brokerTestLabels(cluster.Name, "0"),
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}},
		},
	}
	setClusterControllerOwnerRef(desiredPod, cluster)
	existingPod := desiredPod.DeepCopy()
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(existingPod))
	existingPod.Name = "test-cluster-0-existing"
	existingPod.UID = "uid-existing"
	existingPod.Status.Phase = corev1.PodRunning

	// Cached client has no pod (stale cache); direct client already has existingPod.
	cachedClient := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
		WithStatusSubresource(cluster).
		WithObjects(cluster).Build()
	directClient := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
		WithStatusSubresource(cluster).
		WithObjects(cluster, existingPod).Build()

	r := New(cachedClient, directClient, cluster, &kafkaclient.MockedProvider{})
	require.NoError(t, r.reconcileKafkaPod(logr.Discard(), desiredPod, cluster.Spec.Brokers[0].BrokerConfig, false))

	var createdPods corev1.PodList
	require.NoError(t, cachedClient.List(ctx, &createdPods, client.InNamespace(cluster.Namespace)))
	require.Empty(t, createdPods.Items, "must not create a second pod when DirectClient shows one already exists")
}

func TestReconcileKafkaPvcDiskSwapEqualPVCCount(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	newStorage := func(mountPath string) v1beta1.StorageConfig {
		return v1beta1.StorageConfig{
			MountPath: mountPath,
			PvcSpec: &corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
				},
			},
		}
	}

	t.Run("active removal with new disk added (equal PVC count) still reports CruiseControlTaskRunning", func(t *testing.T) {
		t.Parallel()
		cluster := newRecoveryTestCluster(0)
		cluster.Spec.Brokers[0].BrokerConfig.StorageConfigs = []v1beta1.StorageConfig{
			newStorage("/kafka-logs-0"),
			newStorage("/kafka-logs-2"),
		}
		setVolumeState(cluster, "0", "/kafka-logs-0", v1beta1.GracefulDiskRebalanceSucceeded)
		setVolumeState(cluster, "0", "/kafka-logs-1", v1beta1.GracefulDiskRemovalRunning)

		pod0 := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-0-running",
				Namespace: cluster.Namespace,
				Labels:    brokerTestLabels(cluster.Name, "0"),
			},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
		setClusterControllerOwnerRef(pod0, cluster)
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(pod0))

		// Existing PVCs: /kafka-logs-0 and /kafka-logs-1 (count 2 == len(desiredPvcs) 2).
		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(
				cluster,
				makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0"),
				makeBoundTestPVC(t, cluster, "test-cluster-0-storage-1", "0", "/kafka-logs-1"),
				pod0,
			).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		r := New(c, c, cluster, &kafkaclient.MockedProvider{})
		err := r.Reconcile(logr.Discard())
		require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{},
			"active disk removal must still be detected when PVC count equals desired PVC count")
	})

	t.Run("plain swap of one disk marks old disk for removal in first pass and keeps it in log.dirs", func(t *testing.T) {
		t.Parallel()
		cluster := newRecoveryTestCluster(0)
		// Spec swaps /kafka-logs-1 for /kafka-logs-2 (desired count = 2, existing count = 2).
		cluster.Spec.Brokers[0].BrokerConfig.StorageConfigs = []v1beta1.StorageConfig{
			newStorage("/kafka-logs-0"),
			newStorage("/kafka-logs-2"),
		}
		setVolumeState(cluster, "0", "/kafka-logs-0", v1beta1.GracefulDiskRebalanceSucceeded)
		setVolumeState(cluster, "0", "/kafka-logs-1", v1beta1.GracefulDiskRebalanceSucceeded)

		failedPod0 := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-0-failed",
				Namespace: cluster.Namespace,
				UID:       "uid-failed",
				Labels:    brokerTestLabels(cluster.Name, "0"),
			},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
			Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
		}
		setClusterControllerOwnerRef(failedPod0, cluster)
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(failedPod0))

		existingCM := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-config-0",
				Namespace: cluster.Namespace,
				Labels:    brokerTestLabels(cluster.Name, "0"),
			},
			Data: map[string]string{
				"broker-config": "log.dirs=/kafka-logs-0/kafka,/kafka-logs-1/kafka\n",
			},
		}
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(existingCM))

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(
				cluster,
				makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0"),
				makeBoundTestPVC(t, cluster, "test-cluster-0-storage-1", "0", "/kafka-logs-1"),
				existingCM,
				failedPod0,
			).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		r := New(c, c, cluster, &kafkaclient.MockedProvider{})
		err := r.Reconcile(logr.Discard())
		require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{},
			"plain disk swap must enter disk removal in the first pass")

		var latest v1beta1.KafkaCluster
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
		require.Equal(t, v1beta1.GracefulDiskRemovalRequired,
			latest.Status.BrokersState["0"].GracefulActionState.VolumeStates["/kafka-logs-1"].CruiseControlVolumeState,
			"old disk must be marked GracefulDiskRemovalRequired in the first pass")

		var gotCM corev1.ConfigMap
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(existingCM), &gotCM))
		require.Contains(t, gotCM.Data["broker-config"], "/kafka-logs-1/kafka",
			"old disk must be kept in log.dirs during swap")
	})
}

func TestReconcileKafkaPodRackAwarenessOwnershipRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runCase := func(t *testing.T, foreign bool) v1beta1.RackAwarenessState {
		cluster := newRecoveryTestCluster(0)
		cluster.Spec.RackAwareness = &v1beta1.RackAwareness{Labels: []string{"topology.kubernetes.io/zone"}}
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "node-a",
				Labels: map[string]string{"topology.kubernetes.io/zone": "us-east-1a"},
			},
		}
		desiredPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-cluster-0-",
				Namespace:    cluster.Namespace,
				Labels:       brokerTestLabels(cluster.Name, "0"),
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}},
			},
		}
		pod := desiredPod.DeepCopy()
		if foreign {
			otherCluster := cluster.DeepCopy()
			otherCluster.UID = "other-cluster-uid"
			setClusterControllerOwnerRef(pod, otherCluster)
			desiredPod.OwnerReferences = pod.OwnerReferences
		}
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(pod))
		pod.Name = "test-cluster-0-existing"
		pod.UID = "existing-uid"
		pod.Spec.NodeName = "node-a"
		pod.Status.Phase = corev1.PodRunning

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, node, pod).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		r := New(c, c, cluster, &kafkaclient.MockedProvider{})
		require.NoError(t, r.reconcileKafkaPod(logr.Discard(), desiredPod, cluster.Spec.Brokers[0].BrokerConfig, false))

		var latest v1beta1.KafkaCluster
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
		return latest.Status.BrokersState["0"].RackAwarenessState
	}

	t.Run("ignores pod controlled by another owner for rack awareness", func(t *testing.T) {
		t.Parallel()
		require.Empty(t, runCase(t, true),
			"rack awareness state must not be taken from a pod controlled by another owner")
	})

	t.Run("reads rack awareness from ownerless pod", func(t *testing.T) {
		t.Parallel()
		require.NotEmpty(t, runCase(t, false),
			"rack awareness state must be updated from an ownerless broker pod")
	})
}

func TestBrokerPVCOwnershipRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	makeOldClusterPVC := func(cluster *v1beta1.KafkaCluster, name, brokerID, mountPath string) *corev1.PersistentVolumeClaim {
		isCtrl := true
		pvc := makeBoundTestPVC(t, cluster, name, brokerID, mountPath)
		pvc.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: v1beta1.GroupVersion.String(),
			Kind:       "KafkaCluster",
			Name:       cluster.Name,
			UID:        "old-cluster-uid",
			Controller: &isCtrl,
		}}
		return pvc
	}

	makeOwnerlessPVC := func(cluster *v1beta1.KafkaCluster, name, brokerID, mountPath string) *corev1.PersistentVolumeClaim {
		pvc := makeBoundTestPVC(t, cluster, name, brokerID, mountPath)
		pvc.OwnerReferences = nil
		return pvc
	}

	t.Run("ownerless PVC is reused without creating a new PVC", func(t *testing.T) {
		t.Parallel()
		cluster := newRecoveryTestCluster(0)
		ownerless := makeOwnerlessPVC(cluster, "test-cluster-0-storage-0-restored", "0", "/kafka-logs-0")
		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, ownerless).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		r := New(c, c, cluster, &kafkaclient.MockedProvider{})
		desired, err := r.pvc(0, 0, cluster.Spec.Brokers[0].BrokerConfig.StorageConfigs[0], cluster.Spec.Brokers[0].BrokerConfig, false)
		require.NoError(t, err)
		wait, err := r.reconcileKafkaPvc(ctx, logr.Discard(), map[string][]*corev1.PersistentVolumeClaim{"0": {desired}})
		require.NoError(t, err)
		require.False(t, wait)

		var pvcs corev1.PersistentVolumeClaimList
		require.NoError(t, c.List(ctx, &pvcs, client.InNamespace(cluster.Namespace)))
		require.Len(t, pvcs.Items, 1, "ownerless PVC must be reused; no replacement PVC should be created")
		require.Equal(t, ownerless.Name, pvcs.Items[0].Name)
	})

	t.Run("PVC controlled by old cluster UID is ignored in mounts, log.dirs, disk removal, and triggers new PVC creation", func(t *testing.T) {
		t.Parallel()
		cluster := newRecoveryTestCluster(0)
		oldDesired := makeOldClusterPVC(cluster, "test-cluster-0-storage-0-old", "0", "/kafka-logs-0")
		oldExtra := makeOldClusterPVC(cluster, "test-cluster-0-storage-1-old", "0", "/kafka-logs-old-extra")
		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, oldDesired, oldExtra).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		r := New(c, c, cluster, &kafkaclient.MockedProvider{})

		// log.dirs ignores old-cluster PVCs.
		paths, err := r.getLogDirsMountPathsFromBrokerPVCs(ctx, 0, cluster.Spec.Brokers[0].BrokerConfig.StorageConfigs)
		require.NoError(t, err)
		require.Empty(t, paths, "log.dirs must ignore PVCs controlled by another cluster UID")

		// Mounts ignore old-cluster PVCs.
		_, err = getCreatedPvcForBroker(ctx, c, nil, nil, 0, cluster.Spec.Brokers[0].BrokerConfig.StorageConfigs, cluster)
		require.Error(t, err, "getCreatedPvcForBroker must ignore PVCs controlled by another cluster UID")

		// reconcileKafkaPvc ignores old-cluster PVCs for disk removal and creates a new PVC for /kafka-logs-0.
		desired, err := r.pvc(0, 0, cluster.Spec.Brokers[0].BrokerConfig.StorageConfigs[0], cluster.Spec.Brokers[0].BrokerConfig, false)
		require.NoError(t, err)
		wait, err := r.reconcileKafkaPvc(ctx, logr.Discard(), map[string][]*corev1.PersistentVolumeClaim{"0": {desired}})
		require.NoError(t, err)
		require.False(t, wait, "old-cluster PVC must not trigger disk removal")

		var pvcs corev1.PersistentVolumeClaimList
		require.NoError(t, c.List(ctx, &pvcs, client.InNamespace(cluster.Namespace)))
		require.Len(t, pvcs.Items, 3, "a new PVC must be created when only old-cluster PVCs exist")
	})

	t.Run("ownerless PVC survives disk removal while volume state is still deleted", func(t *testing.T) {
		t.Parallel()
		cluster := newRecoveryTestCluster(0)
		setVolumeState(cluster, "0", "/kafka-logs-1", v1beta1.GracefulDiskRemovalSucceeded)

		owned := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0")
		ownerlessRemoved := makeOwnerlessPVC(cluster, "test-cluster-0-storage-1-restored", "0", "/kafka-logs-1")
		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, owned, ownerlessRemoved).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		r := New(c, c, cluster, &dataKafka{logDirs: map[string]kafkaclient.LogDir{"/kafka-logs-1/kafka": {}}})
		desired, err := r.pvc(0, 0, cluster.Spec.Brokers[0].BrokerConfig.StorageConfigs[0], cluster.Spec.Brokers[0].BrokerConfig, false)
		require.NoError(t, err)
		wait, err := r.reconcileKafkaPvc(ctx, logr.Discard(), map[string][]*corev1.PersistentVolumeClaim{"0": {desired}})
		require.NoError(t, err)
		require.False(t, wait)

		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ownerlessRemoved), &corev1.PersistentVolumeClaim{}),
			"ownerless PVC must survive disk removal")
		var latest v1beta1.KafkaCluster
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
		require.NotContains(t, latest.Status.BrokersState["0"].GracefulActionState.VolumeStates, "/kafka-logs-1",
			"volume state must still be deleted after skipping ownerless PVC deletion")
	})

	t.Run("old-cluster Bound PVC is ignored by boundPersistentVolumeClaims when restoring a removed broker", func(t *testing.T) {
		t.Parallel()
		cluster := newRecoveryTestCluster(0, 1)
		removedBroker := cluster.Spec.Brokers[1]
		backup, err := util.GzipAndBase64BrokerConfiguration(&removedBroker)
		require.NoError(t, err)
		cluster.Spec.Brokers = cluster.Spec.Brokers[:1]
		cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
			ConfigurationBackup: backup,
			GracefulActionState: v1beta1.GracefulActionState{
				CruiseControlState: v1beta1.GracefulDownscaleRequired,
			},
		}

		oldPVC := makeOldClusterPVC(cluster, "test-cluster-1-storage-0-old", "1", "/kafka-logs-0")
		pod0 := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-0-running",
				Namespace: cluster.Namespace,
				UID:       "pod-0-uid",
				Labels:    brokerTestLabels(cluster.Name, "0"),
			},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		}
		setClusterControllerOwnerRef(pod0, cluster)
		pvc0 := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0")

		broker1ConfigMapGetCalled := false
		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, pod0, pvc0, oldPVC).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.ConfigMap); ok && key.Name == cluster.Name+"-config-1" {
						broker1ConfigMapGetCalled = true
					}
					return cl.Get(ctx, key, obj, opts...)
				},
			}).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		provider := &kafkaclient.MockedProvider{}
		kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
		require.NoError(t, err)
		provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)

		r := New(c, c, cluster, provider)
		require.NoError(t, r.Reconcile(logr.Discard()))

		require.False(t, broker1ConfigMapGetCalled, "removed broker with only an old-cluster Bound PVC must not be scheduled for restore")
		var pods corev1.PodList
		require.NoError(t, c.List(ctx, &pods, client.InNamespace(cluster.Namespace),
			client.MatchingLabels{v1beta1.BrokerIdLabelKey: "1"}))
		require.Empty(t, pods.Items, "removed broker with only an old-cluster Bound PVC must not be reconstructed")
	})
}
