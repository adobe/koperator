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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	apiutil "github.com/banzaicloud/koperator/api/util"
	banzaiv1alpha1 "github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/internal/testutil/scalemocks"
	"github.com/banzaicloud/koperator/pkg/scale"
	"github.com/banzaicloud/koperator/pkg/util"
)

func TestBrokersWithoutJBOD(t *testing.T) {
	testCases := []struct {
		testName               string
		capacityConfig         string
		brokerIDs              []string
		expectedBrokersNotJBOD []string
	}{
		{
			testName:               "All JBOD because there is no custom config",
			brokerIDs:              []string{"0", "1", "2"},
			capacityConfig:         "",
			expectedBrokersNotJBOD: []string(nil),
		},
		{
			testName:  "All JBOD",
			brokerIDs: []string{"0", "1"},
			capacityConfig: `
			{
			"brokerCapacities":[
			  {
				"brokerId": "0",
				"capacity": {
				  "DISK": {"/tmp/kafka-logs": "500000"},
				  "CPU": "100",
				  "NW_IN": "50000",
				  "NW_OUT": "50000"
				}
			  },
			  {
				"brokerId": "1",
				"capacity": {
				  "DISK": {"/tmp/kafka-logs-1": "250000", "/tmp/kafka-logs-2": "250000"},
				  "CPU": "100",
				  "NW_IN": "50000",
				  "NW_OUT": "50000"
				}
			  }
			]
		  }`,
			expectedBrokersNotJBOD: []string(nil),
		},
		{
			testName:  "All JBOD and brokerID selection",
			brokerIDs: []string{"1"},
			capacityConfig: `
			{
			"brokerCapacities":[
			  {
				"brokerId": "0",
				"capacity": {
				  "DISK": {"/tmp/kafka-logs": "500000"},
				  "CPU": "100",
				  "NW_IN": "50000",
				  "NW_OUT": "50000"
				}
			  },
			  {
				"brokerId": "1",
				"capacity": {
				  "DISK": {"/tmp/kafka-logs-1": "250000", "/tmp/kafka-logs-2": "250000"},
				  "CPU": "100",
				  "NW_IN": "50000",
				  "NW_OUT": "50000"
				}
			  }
			]
		  }`,
			expectedBrokersNotJBOD: []string(nil),
		},
		{
			testName:  "All JBOD and more brokerID selection",
			brokerIDs: []string{"1", "3"},
			capacityConfig: `
			{
			"brokerCapacities":[
			  {
				"brokerId": "0",
				"capacity": {
				  "DISK": {"/tmp/kafka-logs": "500000"},
				  "CPU": "100",
				  "NW_IN": "50000",
				  "NW_OUT": "50000"
				}
			  },
			  {
				"brokerId": "1",
				"capacity": {
				  "DISK": {"/tmp/kafka-logs-1": "250000", "/tmp/kafka-logs-2": "250000"},
				  "CPU": "100",
				  "NW_IN": "50000",
				  "NW_OUT": "50000"
				}
			  }
			]
		  }`,
			expectedBrokersNotJBOD: []string(nil),
		},
		{
			testName:  "All JBOD and more brokerID selection v2",
			brokerIDs: []string{"3", "4"},
			capacityConfig: `
			{
			"brokerCapacities":[
			  {
				"brokerId": "0",
				"capacity": {
				  "DISK": {"/tmp/kafka-logs": "500000"},
				  "CPU": "100",
				  "NW_IN": "50000",
				  "NW_OUT": "50000"
				}
			  },
			  {
				"brokerId": "1",
				"capacity": {
				  "DISK": {"/tmp/kafka-logs-1": "250000", "/tmp/kafka-logs-2": "250000"},
				  "CPU": "100",
				  "NW_IN": "50000",
				  "NW_OUT": "50000"
				}
			  }
			]
		  }`,
			expectedBrokersNotJBOD: []string(nil),
		},
		{
			testName:  "JBOD and not JBOD",
			brokerIDs: []string{"0", "1", "2"},
			capacityConfig: `
			{
			"brokerCapacities":[
			  {
				"brokerId": "0",
				"capacity": {
				  "DISK": {"/tmp/kafka-logs": "500000"},
				  "CPU": "100",
				  "NW_IN": "50000",
				  "NW_OUT": "50000"
				}
			  },
			  {
				"brokerId": "1",
				"capacity": {
				  "DISK": {"/tmp/kafka-logs-1": "250000", "/tmp/kafka-logs-2": "250000"},
				  "CPU": "100",
				  "NW_IN": "50000",
				  "NW_OUT": "50000"
				}
			  },
			  {
				"brokerId": "2",
				"capacity": {
				  "DISK": "5000",
				  "CPU": "100",
				  "NW_IN": "50000",
				  "NW_OUT": "50000"
				}
			  }
			]
		  }`,
			expectedBrokersNotJBOD: []string{"2"},
		},
		{
			testName:  "All JBOD with -1 default",
			brokerIDs: []string{"0", "1", "2"},
			capacityConfig: `
			{
			"brokerCapacities":[
			  {
				"brokerId": "-1",
				"capacity": {
				  "DISK": {"/tmp/kafka-logs": "500000"},
				  "CPU": "100",
				  "NW_IN": "50000",
				  "NW_OUT": "50000"
				}
			  }
			]
		  }`,
			expectedBrokersNotJBOD: []string(nil),
		},
		{
			testName:  "All not JBOD with -1 default",
			brokerIDs: []string{"0", "1", "2"},
			capacityConfig: `
			{
			"brokerCapacities":[
			  {
				"brokerId": "-1",
				"capacity": {
				  "DISK": "54343",
				  "CPU": "100",
				  "NW_IN": "50000",
				  "NW_OUT": "50000"
				}
			  }
			]
		  }`,
			expectedBrokersNotJBOD: []string{"0", "1", "2"},
		},
		{
			testName:  "not JBOD with -1 default but there is one JBOD overwrite default ",
			brokerIDs: []string{"0", "1", "2"},
			capacityConfig: `
			{
			"brokerCapacities":[
			  {
				"brokerId": "-1",
				"capacity": {
				  "DISK": "54343",
				  "CPU": "100",
				  "NW_IN": "50000",
				  "NW_OUT": "50000"
				}
			  },
			  {
				"brokerId": "1",
				"capacity": {
				  "DISK": {"/tmp/kafka-logs": "500000"},
				  "CPU": "100",
				  "NW_IN": "50000",
				  "NW_OUT": "50000"
				}
			  }
			]
		  }`,
			expectedBrokersNotJBOD: []string{"0", "2"},
		},
		{
			testName:  "JBOD with -1 default but there is one not JBOD overwrite default ",
			brokerIDs: []string{"0", "1", "2"},
			capacityConfig: `
			{
			"brokerCapacities":[
			  {
				"brokerId": "-1",
				"capacity": {
				  "DISK": {"/tmp/kafka-logs": "500000"},
				  "CPU": "100",
				  "NW_IN": "50000",
				  "NW_OUT": "50000"
				}
			  },
			  {
				"brokerId": "1",
				"capacity": {
				  "DISK": "5000",
				  "CPU": "100",
				  "NW_IN": "50000",
				  "NW_OUT": "50000"
				}
			  }
			]
		  }`,
			expectedBrokersNotJBOD: []string{"1"},
		},
	}
	for _, testCase := range testCases {
		brokersNotJBOD, err := brokersWithoutJBOD(testCase.brokerIDs, testCase.capacityConfig)
		assert.NoError(t, err)
		assert.ElementsMatch(t, testCase.expectedBrokersNotJBOD, brokersNotJBOD, "testName", testCase.testName)
	}
}

func TestCreateOperation(t *testing.T) {
	brokerState := func(state v1beta1.CruiseControlState) v1beta1.BrokerState {
		return v1beta1.BrokerState{GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: state}}
	}
	volumeState := func(state v1beta1.CruiseControlVolumeState, mountPaths ...string) v1beta1.BrokerState {
		volumes := make(map[string]v1beta1.VolumeState)
		for _, mountPath := range mountPaths {
			volumes[mountPath] = v1beta1.VolumeState{CruiseControlVolumeState: state}
		}
		return v1beta1.BrokerState{GracefulActionState: v1beta1.GracefulActionState{VolumeStates: volumes}}
	}
	notJBOD := `{"brokerCapacities": [{"brokerId": "-1", "capacity": {"DISK": "100"}}]}`

	for name, tc := range map[string]struct {
		brokers        map[string]v1beta1.BrokerState
		capacityConfig string
		operation      banzaiv1alpha1.CruiseControlTaskOperation
		targetsParam   string
		targets        []string
		otherParams    map[string]string
	}{
		"add brokers": {
			brokers: map[string]v1beta1.BrokerState{
				"1": brokerState(v1beta1.GracefulUpscaleRequired), "2": brokerState(v1beta1.GracefulUpscaleRequired),
			},
			operation: banzaiv1alpha1.OperationAddBroker, targetsParam: scale.ParamBrokerID, targets: []string{"1", "2"},
			otherParams: map[string]string{scale.ParamExcludeDemoted: "true", scale.ParamExcludeRemoved: "true"},
		},
		"remove brokers": {
			brokers: map[string]v1beta1.BrokerState{
				"3": brokerState(v1beta1.GracefulDownscaleRequired), "4": brokerState(v1beta1.GracefulDownscaleRequired),
			},
			operation: banzaiv1alpha1.OperationRemoveBroker, targetsParam: scale.ParamBrokerID, targets: []string{"3", "4"},
			otherParams: map[string]string{scale.ParamExcludeDemoted: "true", scale.ParamExcludeRemoved: "true"},
		},
		"remove disks": {
			brokers: map[string]v1beta1.BrokerState{
				"1": volumeState(v1beta1.GracefulDiskRemovalRequired, "/a", "/b"), "2": volumeState(v1beta1.GracefulDiskRemovalRequired, "/a"),
			},
			operation: banzaiv1alpha1.OperationRemoveDisks, targetsParam: scale.ParamBrokerIDAndLogDirs,
			targets: []string{"1-/a/kafka", "1-/b/kafka", "2-/a/kafka"},
		},
		"rebalance disks": {
			brokers: map[string]v1beta1.BrokerState{
				"1": volumeState(v1beta1.GracefulDiskRebalanceRequired, "/a"), "2": volumeState(v1beta1.GracefulDiskRebalanceRequired, "/a"),
			},
			operation: banzaiv1alpha1.OperationRebalance, targetsParam: scale.ParamDestbrokerIDs, targets: []string{"1", "2"},
			otherParams: map[string]string{
				scale.ParamExcludeDemoted: "true", scale.ParamExcludeRemoved: "true", scale.ParamRebalanceDisk: "true",
			},
		},
		"rebalance brokers without JBOD": {
			brokers:        map[string]v1beta1.BrokerState{"1": volumeState(v1beta1.GracefulDiskRebalanceRequired, "/a")},
			capacityConfig: notJBOD,
			operation:      banzaiv1alpha1.OperationRebalance, targetsParam: scale.ParamDestbrokerIDs, targets: []string{"1"},
			otherParams: map[string]string{scale.ParamExcludeDemoted: "true", scale.ParamExcludeRemoved: "true"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			scheme := runtime.NewScheme()
			require.NoError(t, v1beta1.AddToScheme(scheme))
			require.NoError(t, banzaiv1alpha1.AddToScheme(scheme))
			ttl := 60
			cluster := &v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka", UID: "cluster-uid"},
				Spec: v1beta1.KafkaClusterSpec{
					Brokers: []v1beta1.Broker{{Id: 1}, {Id: 2}},
					CruiseControlConfig: v1beta1.CruiseControlConfig{
						CapacityConfig:             tc.capacityConfig,
						CruiseControlOperationSpec: &v1beta1.CruiseControlOperationSpec{TTLSecondsAfterFinished: &ttl},
					},
				},
				Status: v1beta1.KafkaClusterStatus{BrokersState: tc.brokers},
			}
			kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).
				WithStatusSubresource(cluster, &banzaiv1alpha1.CruiseControlOperation{}).Build()
			scaler := scalemocks.NewMockCruiseControlScaler(gomock.NewController(t))
			scaler.EXPECT().Status(gomock.Any()).Return(scale.StatusTaskResult{}, nil).AnyTimes()
			scaler.EXPECT().BrokersWithState(gomock.Any(), gomock.Any()).Return([]string{"1", "2"}, nil).AnyTimes()
			online := map[scale.LogDirState][]string{scale.LogDirStateOnline: {"/a/kafka", "/b/kafka"}}
			scaler.EXPECT().LogDirsByBroker(gomock.Any()).Return(map[string]map[scale.LogDirState][]string{"1": online, "2": online}, nil).AnyTimes()
			r := &CruiseControlTaskReconciler{
				Client: kube, DirectClient: kube, ScaleFactory: scalemocks.NewMockScaleFactory(scaler),
			}

			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
			require.NoError(t, err)

			operations := &banzaiv1alpha1.CruiseControlOperationList{}
			require.NoError(t, kube.List(ctx, operations, client.InNamespace("kafka"), client.MatchingLabels(apiutil.LabelsForKafka("kafka"))))
			require.Len(t, operations.Items, 1)
			operation := &operations.Items[0]
			assert.True(t, metav1.IsControlledBy(operation, cluster))
			assert.Equal(t, "kafka-"+strings.ReplaceAll(string(tc.operation), "_", "")+"-", operation.GenerateName)
			assert.Equal(t, banzaiv1alpha1.CruiseControlOperationSpec{
				ErrorPolicy: banzaiv1alpha1.ErrorPolicyRetry, TTLSecondsAfterFinished: &ttl,
			}, operation.Spec)
			assert.Equal(t, tc.operation, operation.CurrentTaskOperation())
			params := operation.CurrentTaskParameters()
			assert.ElementsMatch(t, tc.targets, strings.Split(params[tc.targetsParam], ","))
			delete(params, tc.targetsParam)
			assert.Equal(t, len(tc.otherParams), len(params))
			for param, value := range tc.otherParams {
				assert.Equal(t, value, params[param], param)
			}
		})
	}
}

func TestCruiseControlTaskDeletingCluster(t *testing.T) {
	for _, mode := range []string{"deleting", "deleting zookeeper", "deletion before create", "replacement before create", "not found before create", "api error before create"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			cluster := deletingSplitCluster()
			if mode == "deleting zookeeper" {
				cluster.Spec.KRaftMode = false
			}
			if mode != "deleting" && mode != "deleting zookeeper" {
				cluster.Finalizers, cluster.DeletionTimestamp = nil, nil
			}
			const path = "/kafka-logs"
			cluster.Spec.Brokers = []v1beta1.Broker{{Id: 1}}
			cluster.Status.BrokersState = map[string]v1beta1.BrokerState{
				"1": {GracefulActionState: v1beta1.GracefulActionState{VolumeStates: map[string]v1beta1.VolumeState{
					path: {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRequired},
				}}},
			}
			kube := teardownClient(t, cluster, interceptor.Funcs{})
			scaler := scalemocks.NewMockCruiseControlScaler(gomock.NewController(t))
			if mode != "deleting" {
				scaler.EXPECT().LogDirsByBroker(ctx).Return(map[string]map[scale.LogDirState][]string{
					"1": {scale.LogDirStateOnline: {"/kafka-logs/kafka"}},
				}, nil)
			}
			gets := 0
			direct := interceptor.NewClient(kube, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, object, opts...); err != nil {
						return err
					}
					if parent, ok := object.(*v1beta1.KafkaCluster); ok {
						gets++
						if gets > 1 {
							switch mode {
							case "deletion before create":
								parent.DeletionTimestamp = ptrTime(time.Now())
							case "replacement before create":
								parent.UID = "replacement"
							case "not found before create":
								return apiErrors.NewNotFound(schema.GroupResource{Group: v1beta1.GroupVersion.Group, Resource: "kafkaclusters"}, parent.Name)
							case "api error before create":
								return assert.AnError
							}
						}
					}
					return nil
				},
			})
			factories := 0
			r := CruiseControlTaskReconciler{
				Client: kube, DirectClient: direct,
				ScaleFactory: func(context.Context, *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
					factories++
					return scaler, nil
				},
			}
			key := client.ObjectKeyFromObject(cluster)
			before := cluster.Status.DeepCopy()
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			if mode == "api error before create" {
				require.ErrorIs(t, err, assert.AnError)
			} else {
				require.NoError(t, err)
			}
			operations := &banzaiv1alpha1.CruiseControlOperationList{}
			require.NoError(t, kube.List(ctx, operations))
			require.NoError(t, kube.Get(ctx, key, cluster))
			if mode == "deleting zookeeper" {
				require.Equal(t, 1, factories)
				require.Len(t, operations.Items, 1)
				return
			}
			require.Empty(t, operations.Items)
			require.Equal(t, before.BrokersState, cluster.Status.BrokersState)
			if mode == "deleting" {
				require.Zero(t, factories)
			}
		})
	}
}

func TestReconcileDiskRemovalMatchesExactLogDir(t *testing.T) {
	const brokerID = "1"
	testCases := []struct {
		name       string
		mountPath  string
		onlineDirs []string
		wantTarget string
	}{
		{
			name:       "sibling path reported first",
			mountPath:  "/kafka-logs1",
			onlineDirs: []string{"/kafka-logs10/kafka", "/kafka-logs1/kafka"},
			wantTarget: "1-/kafka-logs1/kafka",
		},
		{
			name:       "Kafka normalizes a trailing separator",
			mountPath:  "/kafka-logs1/",
			onlineDirs: []string{"/kafka-logs10/kafka", "/kafka-logs1/kafka"},
			wantTarget: "1-/kafka-logs1/kafka",
		},
		{
			name:       "requested path not online on this broker",
			mountPath:  "/kafka-logs1",
			onlineDirs: []string{"/kafka-logs10/kafka"},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, v1beta1.AddToScheme(scheme))
			require.NoError(t, banzaiv1alpha1.AddToScheme(scheme))
			cluster := &v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka"},
				Spec:       v1beta1.KafkaClusterSpec{Brokers: []v1beta1.Broker{{Id: 1}}},
				Status: v1beta1.KafkaClusterStatus{BrokersState: map[string]v1beta1.BrokerState{
					brokerID: {GracefulActionState: v1beta1.GracefulActionState{VolumeStates: map[string]v1beta1.VolumeState{
						tc.mountPath: {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRequired},
					}}},
				}},
			}
			kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).
				WithStatusSubresource(cluster, &banzaiv1alpha1.CruiseControlOperation{}).Build()
			scaler := scalemocks.NewMockCruiseControlScaler(gomock.NewController(t))
			scaler.EXPECT().Status(gomock.Any()).Return(scale.StatusTaskResult{}, nil).AnyTimes()
			scaler.EXPECT().LogDirsByBroker(ctx).Return(map[string]map[scale.LogDirState][]string{
				brokerID: {scale.LogDirStateOnline: tc.onlineDirs},
				"2":      {scale.LogDirStateOnline: {"/kafka-logs1/kafka"}},
			}, nil)
			r := &CruiseControlTaskReconciler{
				Client: kube, DirectClient: kube, ScaleFactory: scalemocks.NewMockScaleFactory(scaler),
			}

			key := client.ObjectKeyFromObject(cluster)
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			operations := &banzaiv1alpha1.CruiseControlOperationList{}
			require.NoError(t, kube.List(ctx, operations, client.InNamespace(cluster.Namespace)))
			require.NoError(t, kube.Get(ctx, key, cluster))
			state := cluster.Status.BrokersState[brokerID].GracefulActionState.VolumeStates[tc.mountPath]
			if tc.wantTarget == "" {
				assert.Error(t, err)
				assert.Empty(t, operations.Items)
				assert.Equal(t, v1beta1.GracefulDiskRemovalRequired, state.CruiseControlVolumeState)
				assert.Nil(t, state.CruiseControlOperationReference)
				return
			}
			require.NoError(t, err)
			require.Len(t, operations.Items, 1)
			operation := &operations.Items[0]
			assert.Equal(t, banzaiv1alpha1.OperationRemoveDisks, operation.CurrentTaskOperation())
			assert.Equal(t, tc.wantTarget, operation.CurrentTaskParameters()[scale.ParamBrokerIDAndLogDirs])
			assert.Equal(t, v1beta1.GracefulDiskRemovalScheduled, state.CruiseControlVolumeState)
			require.NotNil(t, state.CruiseControlOperationReference)
			assert.Equal(t, operation.Name, state.CruiseControlOperationReference.Name)
		})
	}
}

// A rebalance before the new disk is online leaves that disk empty.
func TestReconcileDiskRebalanceWaitsForExactLogDir(t *testing.T) {
	const mountPath = "/kafka-logs1"
	for _, tc := range []struct {
		name           string
		onlineDirs     []string
		wantOperations int
	}{
		{name: "only a sibling path is online", onlineDirs: []string{"/kafka-logs10/kafka"}},
		{name: "online", onlineDirs: []string{"/kafka-logs10/kafka", "/kafka-logs1/kafka"}, wantOperations: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, v1beta1.AddToScheme(scheme))
			require.NoError(t, banzaiv1alpha1.AddToScheme(scheme))
			cluster := &v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka"},
				Spec: v1beta1.KafkaClusterSpec{Brokers: []v1beta1.Broker{{
					Id: 1, BrokerConfig: &v1beta1.BrokerConfig{StorageConfigs: []v1beta1.StorageConfig{{MountPath: mountPath}}},
				}}},
				Status: v1beta1.KafkaClusterStatus{BrokersState: map[string]v1beta1.BrokerState{
					"1": {GracefulActionState: v1beta1.GracefulActionState{VolumeStates: map[string]v1beta1.VolumeState{
						mountPath: {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceRequired},
					}}},
				}},
			}
			kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).
				WithStatusSubresource(cluster, &banzaiv1alpha1.CruiseControlOperation{}).Build()
			scaler := scalemocks.NewMockCruiseControlScaler(gomock.NewController(t))
			scaler.EXPECT().Status(gomock.Any()).Return(scale.StatusTaskResult{}, nil).AnyTimes()
			scaler.EXPECT().LogDirsByBroker(gomock.Any()).Return(map[string]map[scale.LogDirState][]string{
				"1": {scale.LogDirStateOnline: tc.onlineDirs},
			}, nil)
			r := &CruiseControlTaskReconciler{
				Client: kube, DirectClient: kube, ScaleFactory: scalemocks.NewMockScaleFactory(scaler),
			}

			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
			require.NoError(t, err)
			operations := &banzaiv1alpha1.CruiseControlOperationList{}
			require.NoError(t, kube.List(t.Context(), operations))
			require.Len(t, operations.Items, tc.wantOperations)
		})
	}
}

func TestGetActiveTasksFromClusterSkipsDiskTasksForBrokersOutsideSpec(t *testing.T) {
	t.Parallel()

	cluster := &v1beta1.KafkaCluster{
		Spec: v1beta1.KafkaClusterSpec{
			Brokers: []v1beta1.Broker{{Id: 0}},
		},
		Status: v1beta1.KafkaClusterStatus{
			BrokersState: map[string]v1beta1.BrokerState{
				"0": {
					GracefulActionState: v1beta1.GracefulActionState{
						CruiseControlState: v1beta1.GracefulUpscaleSucceeded,
						VolumeStates: map[string]v1beta1.VolumeState{
							"/kafka-logs-1": {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRequired},
							"/kafka-logs-2": {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceRequired},
						},
					},
				},
				"1": {
					GracefulActionState: v1beta1.GracefulActionState{
						CruiseControlState: v1beta1.GracefulDownscaleRequired,
						VolumeStates: map[string]v1beta1.VolumeState{
							"/kafka-logs-1": {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRequired},
							"/kafka-logs-2": {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceRequired},
						},
					},
				},
			},
		},
	}

	tasks := getActiveTasksFromCluster(cluster)
	require.Len(t, tasks.GetActiveTasksByOp(banzaiv1alpha1.OperationRemoveBroker), 1)
	assert.Equal(t, "1", tasks.GetActiveTasksByOp(banzaiv1alpha1.OperationRemoveBroker)[0].BrokerID)

	removeDiskTasks := tasks.GetActiveTasksByOp(banzaiv1alpha1.OperationRemoveDisks)
	require.Len(t, removeDiskTasks, 1, "must not create disk removal task for broker outside spec")
	assert.Equal(t, "0", removeDiskTasks[0].BrokerID)

	rebalanceTasks := tasks.GetActiveTasksByOp(banzaiv1alpha1.OperationRebalance)
	require.Len(t, rebalanceTasks, 1, "must not create disk rebalance task for broker outside spec")
	assert.Equal(t, "0", rebalanceTasks[0].BrokerID)

	// Re-adding broker 1 to the spec resumes its disk tasks.
	cluster.Spec.Brokers = append(cluster.Spec.Brokers, v1beta1.Broker{Id: 1})
	resumed := getActiveTasksFromCluster(cluster)
	assert.Len(t, resumed.GetActiveTasksByOp(banzaiv1alpha1.OperationRemoveDisks), 2)
	assert.Len(t, resumed.GetActiveTasksByOp(banzaiv1alpha1.OperationRebalance), 2)
}

func TestCreateRemoveBrokerOperationWithRemovedBrokerConfigGroup(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, v1beta1.AddToScheme(scheme))
	require.NoError(t, banzaiv1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	backup, err := util.GzipAndBase64BrokerConfiguration(&v1beta1.Broker{
		Id:                1,
		BrokerConfigGroup: "removed-group",
	})
	require.NoError(t, err)

	cluster := &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka"},
		Spec: v1beta1.KafkaClusterSpec{
			KRaftMode: true,
			Brokers:   []v1beta1.Broker{{Id: 0, BrokerConfig: &v1beta1.BrokerConfig{Roles: []string{"broker"}}}},
		},
		Status: v1beta1.KafkaClusterStatus{
			BrokersState: map[string]v1beta1.BrokerState{
				"0": {GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleSucceeded}},
				"1": {
					ConfigurationBackup: backup,
					GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleRequired},
				},
			},
		},
	}

	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).
		WithStatusSubresource(cluster, &banzaiv1alpha1.CruiseControlOperation{}).Build()
	scaler := scalemocks.NewMockCruiseControlScaler(gomock.NewController(t))
	scaler.EXPECT().Status(gomock.Any()).Return(scale.StatusTaskResult{}, nil).AnyTimes()
	r := &CruiseControlTaskReconciler{
		Client:       kube,
		DirectClient: kube,
		ScaleFactory: scalemocks.NewMockScaleFactory(scaler),
	}

	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
	require.NoError(t, err)

	operations := &banzaiv1alpha1.CruiseControlOperationList{}
	require.NoError(t, kube.List(ctx, operations, client.InNamespace(cluster.Namespace)))
	require.Len(t, operations.Items, 1)
	require.NotNil(t, operations.Items[0].Status.CurrentTask)
	require.Equal(t, banzaiv1alpha1.OperationRemoveBroker, operations.Items[0].Status.CurrentTask.Operation)
	require.Equal(t, "1", operations.Items[0].Status.CurrentTask.Parameters[scale.ParamBrokerID])
}

// A deleted CruiseControlOperation says nothing about the data, so the removal starts again.
func TestReconcileRestartsRemovalWhoseOperationIsMissing(t *testing.T) {
	missing := &corev1.LocalObjectReference{Name: "deleted-operation"}
	drain := func(state v1beta1.CruiseControlState) v1beta1.BrokerState {
		return v1beta1.BrokerState{GracefulActionState: v1beta1.GracefulActionState{
			CruiseControlState: state, CruiseControlOperationReference: missing,
		}}
	}

	reconcile := func(t *testing.T, brokers map[string]v1beta1.BrokerState) (map[string]v1beta1.BrokerState, []banzaiv1alpha1.CruiseControlOperation) {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		require.NoError(t, v1beta1.AddToScheme(scheme))
		require.NoError(t, banzaiv1alpha1.AddToScheme(scheme))
		cluster := &v1beta1.KafkaCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka"},
			Spec:       v1beta1.KafkaClusterSpec{Brokers: []v1beta1.Broker{{Id: 0}}},
			Status:     v1beta1.KafkaClusterStatus{BrokersState: brokers},
		}
		kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).
			WithStatusSubresource(cluster, &banzaiv1alpha1.CruiseControlOperation{}).Build()
		scaler := scalemocks.NewMockCruiseControlScaler(gomock.NewController(t))
		scaler.EXPECT().Status(gomock.Any()).Return(scale.StatusTaskResult{}, nil).AnyTimes()
		scaler.EXPECT().LogDirsByBroker(ctx).Return(map[string]map[scale.LogDirState][]string{
			"0": {scale.LogDirStateOnline: {"/kafka-logs1/kafka"}},
		}, nil).AnyTimes()
		r := &CruiseControlTaskReconciler{
			Client: kube, DirectClient: kube, ScaleFactory: scalemocks.NewMockScaleFactory(scaler),
		}
		key := client.ObjectKeyFromObject(cluster)
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		require.NoError(t, err)
		require.NoError(t, kube.Get(ctx, key, cluster))
		operations := &banzaiv1alpha1.CruiseControlOperationList{}
		require.NoError(t, kube.List(ctx, operations, client.InNamespace(cluster.Namespace)))
		return cluster.Status.BrokersState, operations.Items
	}

	t.Run("brokers share one new operation", func(t *testing.T) {
		brokers, operations := reconcile(t, map[string]v1beta1.BrokerState{
			"1": drain(v1beta1.GracefulDownscaleScheduled),
			"2": drain(v1beta1.GracefulDownscaleRunning),
		})
		require.Len(t, operations, 1)
		assert.ElementsMatch(t, []string{"1", "2"}, strings.Split(operations[0].CurrentTaskParameters()[scale.ParamBrokerID], ","))
		for _, id := range []string{"1", "2"} {
			state := brokers[id].GracefulActionState
			assert.Equal(t, v1beta1.GracefulDownscaleScheduled, state.CruiseControlState, id)
			require.NotNil(t, state.CruiseControlOperationReference, id)
			assert.Equal(t, operations[0].Name, state.CruiseControlOperationReference.Name, id)
		}
	})

	t.Run("no removal for a broker that is in the spec", func(t *testing.T) {
		brokers, operations := reconcile(t, map[string]v1beta1.BrokerState{"0": drain(v1beta1.GracefulDownscaleRunning)})
		assert.Empty(t, operations)
		// The KafkaCluster reconciler cancels the removal. The task controller leaves it alone.
		assert.Equal(t, drain(v1beta1.GracefulDownscaleRunning), brokers["0"])
	})

	t.Run("disk removal", func(t *testing.T) {
		brokers, operations := reconcile(t, map[string]v1beta1.BrokerState{"0": {GracefulActionState: v1beta1.GracefulActionState{
			VolumeStates: map[string]v1beta1.VolumeState{"/kafka-logs1": {
				CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRunning, CruiseControlOperationReference: missing,
			}},
		}}})
		require.Len(t, operations, 1)
		state := brokers["0"].GracefulActionState.VolumeStates["/kafka-logs1"]
		assert.Equal(t, v1beta1.GracefulDiskRemovalScheduled, state.CruiseControlVolumeState)
		require.NotNil(t, state.CruiseControlOperationReference)
		assert.Equal(t, operations[0].Name, state.CruiseControlOperationReference.Name)
	})
}

// Nothing that is in the spec is removed, whatever its recorded state.
func TestGetActiveTasksFromClusterSkipsRemovalOfWhatIsInSpec(t *testing.T) {
	t.Parallel()
	volumes := map[string]v1beta1.VolumeState{}
	for _, mountPath := range []string{"/kept", "/kept-without-pvc-spec", "/now-emptydir", "/removed"} {
		volumes[mountPath] = v1beta1.VolumeState{CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRunning}
	}
	cluster := &v1beta1.KafkaCluster{
		Spec: v1beta1.KafkaClusterSpec{
			BrokerConfigGroups: map[string]v1beta1.BrokerConfig{"default": {StorageConfigs: []v1beta1.StorageConfig{
				{MountPath: "/kept", PvcSpec: &corev1.PersistentVolumeClaimSpec{}},
				{MountPath: "/kept-without-pvc-spec"},
				{MountPath: "/now-emptydir", EmptyDir: &corev1.EmptyDirVolumeSource{}},
			}}},
			Brokers: []v1beta1.Broker{{Id: 0, BrokerConfigGroup: "default"}},
		},
		Status: v1beta1.KafkaClusterStatus{BrokersState: map[string]v1beta1.BrokerState{"0": {
			GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleRequired, VolumeStates: volumes},
		}}},
	}

	tasks := getActiveTasksFromCluster(cluster)
	assert.Empty(t, tasks.GetActiveTasksByOp(banzaiv1alpha1.OperationRemoveBroker))
	var removed []string
	for _, task := range tasks.tasksByOp[banzaiv1alpha1.OperationRemoveDisks] {
		removed = append(removed, task.Volume)
	}
	assert.ElementsMatch(t, []string{"/now-emptydir", "/removed"}, removed)
}

// Without a broker config it is unknown which disks are in the spec, so none is removed.
func TestGetActiveTasksFromClusterRemovesNoDiskOfAnUnknownConfig(t *testing.T) {
	t.Parallel()
	cluster := &v1beta1.KafkaCluster{
		Spec: v1beta1.KafkaClusterSpec{Brokers: []v1beta1.Broker{{Id: 0, BrokerConfigGroup: "missing"}}},
		Status: v1beta1.KafkaClusterStatus{BrokersState: map[string]v1beta1.BrokerState{"0": {
			GracefulActionState: v1beta1.GracefulActionState{VolumeStates: map[string]v1beta1.VolumeState{
				"/kafka-logs": {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRequired},
			}},
		}}},
	}
	assert.Zero(t, getActiveTasksFromCluster(cluster).NumActiveTasksByOp(banzaiv1alpha1.OperationRemoveDisks))
}

// A broker that left the spec is not added.
func TestGetActiveTasksFromClusterAddsNoBrokerOutsideSpec(t *testing.T) {
	t.Parallel()
	required := v1beta1.BrokerState{GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleRequired}}
	cluster := &v1beta1.KafkaCluster{
		Spec:   v1beta1.KafkaClusterSpec{Brokers: []v1beta1.Broker{{Id: 0}}},
		Status: v1beta1.KafkaClusterStatus{BrokersState: map[string]v1beta1.BrokerState{"0": required, "1": required}},
	}
	tasks := getActiveTasksFromCluster(cluster).GetActiveTasksByOp(banzaiv1alpha1.OperationAddBroker)
	require.Len(t, tasks, 1)
	require.Equal(t, "0", tasks[0].BrokerID)
}

// A drain that did not succeed must never be recorded as succeeded: then the broker or disk would be deleted with its data.
func TestCruiseControlTaskFromResult(t *testing.T) {
	t.Parallel()
	operation := func(state v1beta1.CruiseControlUserTaskState, policy banzaiv1alpha1.ErrorPolicyType, paused bool) *banzaiv1alpha1.CruiseControlOperation {
		return &banzaiv1alpha1.CruiseControlOperation{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{banzaiv1alpha1.PauseLabel: strconv.FormatBool(paused)}},
			Spec:       banzaiv1alpha1.CruiseControlOperationSpec{ErrorPolicy: policy},
			Status:     banzaiv1alpha1.CruiseControlOperationStatus{CurrentTask: &banzaiv1alpha1.CruiseControlTask{State: state}},
		}
	}
	const (
		retry  = banzaiv1alpha1.ErrorPolicyRetry
		ignore = banzaiv1alpha1.ErrorPolicyIgnore
	)
	for state, missing := range map[string]struct {
		operation banzaiv1alpha1.CruiseControlTaskOperation
		want      string
	}{
		"GracefulUpscale":       {banzaiv1alpha1.OperationAddBroker, "Succeeded"},
		"GracefulDownscale":     {banzaiv1alpha1.OperationRemoveBroker, "Required"},
		"GracefulDiskRemoval":   {banzaiv1alpha1.OperationRemoveDisks, "Required"},
		"GracefulDiskRebalance": {banzaiv1alpha1.OperationRebalance, "Succeeded"},
	} {
		for _, tc := range []struct {
			operation *banzaiv1alpha1.CruiseControlOperation
			want      string
		}{
			{nil, missing.want},
			{operation("", retry, false), "Scheduled"},
			{operation(v1beta1.CruiseControlTaskActive, retry, false), "Running"},
			{operation(v1beta1.CruiseControlTaskInExecution, retry, false), "Running"},
			{operation(v1beta1.CruiseControlTaskCompleted, retry, false), "Succeeded"},
			{operation(v1beta1.CruiseControlTaskCompletedWithError, retry, false), "CompletedWithError"},
			{operation(v1beta1.CruiseControlTaskCompletedWithError, retry, true), "Paused"},
			{operation(v1beta1.CruiseControlTaskCompletedWithError, ignore, false), "Succeeded"},
		} {
			task := &CruiseControlTask{Operation: missing.operation, CruiseControlOperationReference: &corev1.LocalObjectReference{Name: "operation"}}
			task.FromResult(tc.operation)
			require.Equal(t, state+tc.want, string(task.BrokerState)+string(task.VolumeState))
			// The next pass creates a new operation for what is required.
			require.Equal(t, tc.want == "Required", task.CruiseControlOperationReference == nil)
			require.Equal(t, tc.want == "Required", task.IsRequired())
		}
	}
}
