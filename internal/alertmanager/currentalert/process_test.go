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

package currentalert

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-logr/logr"
	"github.com/onsi/gomega"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/util"

	//nolint:staticcheck
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newAlertTestScheme(t testing.TB) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(s))
	require.NoError(t, v1beta1.AddToScheme(s))
	return s
}

func TestDownScaleWithoutBrokerID(t *testing.T) {
	for _, tc := range []struct {
		name        string
		statusCode  int
		body        string
		kraft       bool
		duplicate   bool
		wantErr     bool
		wantBrokers []int32
	}{
		{
			name:        "removes only the least replicated broker",
			statusCode:  http.StatusOK,
			body:        `{"KafkaBrokerState":{"ReplicaCountByBrokerId":{"101":18,"102":9,"303":0},"LeaderCountByBrokerId":{"101":0,"102":3,"303":6}}}`,
			wantBrokers: []int32{101, 102},
		},
		{
			name:        "removes all spec entries for the selected broker ID",
			statusCode:  http.StatusOK,
			body:        `{"KafkaBrokerState":{"ReplicaCountByBrokerId":{"101":18,"102":9,"303":0}}}`,
			duplicate:   true,
			wantBrokers: []int32{101, 102},
		},
		{
			name:        "ignores stale IDs and brokers with no reported count",
			statusCode:  http.StatusOK,
			body:        `{"KafkaBrokerState":{"ReplicaCountByBrokerId":{"102":9,"999":0}}}`,
			wantBrokers: []int32{101, 303},
		},
		{
			name:        "stale-only replica map leaves brokers unchanged",
			statusCode:  http.StatusOK,
			body:        `{"KafkaBrokerState":{"ReplicaCountByBrokerId":{"999":0}}}`,
			wantErr:     true,
			wantBrokers: []int32{101, 102, 303},
		},
		{
			name:        "chooses a combined broker over a controller-only node",
			statusCode:  http.StatusOK,
			body:        `{"KafkaBrokerState":{"ReplicaCountByBrokerId":{"101":9,"102":18,"303":0}}}`,
			kraft:       true,
			wantBrokers: []int32{102, 303},
		},
		{
			name:        "accepts the largest replica count",
			statusCode:  http.StatusOK,
			body:        `{"KafkaBrokerState":{"ReplicaCountByBrokerId":{"102":2147483647}}}`,
			wantBrokers: []int32{101, 303},
		},
		{
			name:        "lookup failure leaves brokers unchanged",
			statusCode:  http.StatusInternalServerError,
			body:        `{"errorMessage":"cluster state unavailable"}`,
			wantErr:     true,
			wantBrokers: []int32{101, 102, 303},
		},
		{
			name:        "empty replica map leaves brokers unchanged",
			statusCode:  http.StatusOK,
			body:        `{"KafkaBrokerState":{"ReplicaCountByBrokerId":{}}}`,
			wantErr:     true,
			wantBrokers: []int32{101, 102, 303},
		},
		{
			name:        "missing replica map leaves brokers unchanged",
			statusCode:  http.StatusOK,
			body:        `{"KafkaBrokerState":{}}`,
			wantErr:     true,
			wantBrokers: []int32{101, 102, 303},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("GET /kafkacruisecontrol/kafka_cluster_state", func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.body))
			})
			server := httptest.NewServer(mux)
			defer server.Close()

			cluster := newDownScaleTestCluster()
			cluster.Spec.CruiseControlConfig.CruiseControlEndpoint = strings.TrimPrefix(server.URL, "http://")
			if tc.duplicate {
				cluster.Spec.Brokers = append(cluster.Spec.Brokers, v1beta1.Broker{Id: 303})
			}
			if tc.kraft {
				cluster.Spec.KRaftMode = true
				cluster.Spec.Brokers[0].BrokerConfig = &v1beta1.BrokerConfig{Roles: []string{v1beta1.BrokerNodeProcessRole, v1beta1.ControllerNodeProcessRole}}
				cluster.Spec.Brokers[1].BrokerConfig = &v1beta1.BrokerConfig{Roles: []string{v1beta1.BrokerNodeProcessRole}}
				cluster.Spec.BrokerConfigGroups = map[string]v1beta1.BrokerConfig{"controller": {Roles: []string{v1beta1.ControllerNodeProcessRole}}}
				cluster.Spec.Brokers[2].BrokerConfigGroup = "controller"
			}
			kubeClient := newDownScaleTestClient(t, cluster)

			err := downScale(context.Background(), logr.Discard(), model.LabelSet{
				"namespace":             "kafka",
				v1beta1.KafkaCRLabelKey: "kafka",
			}, kubeClient)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, int32(1), requests.Load())
			assertDownScaleBrokers(t, kubeClient, tc.wantBrokers)
		})
	}
}

func TestDownScaleWithoutBrokerIDRejectsConcurrentSpecChange(t *testing.T) {
	server := httptest.NewUnstartedServer(nil)
	defer server.Close()
	cluster := newDownScaleTestCluster()
	cluster.Spec.CruiseControlConfig.CruiseControlEndpoint = server.Listener.Addr().String()
	kubeClient := newDownScaleTestClient(t, cluster)
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		latest := &v1beta1.KafkaCluster{}
		if err := kubeClient.Get(r.Context(), client.ObjectKeyFromObject(cluster), latest); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		latest.Spec.Brokers = latest.Spec.Brokers[:2]
		if err := kubeClient.Update(r.Context(), latest); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"KafkaBrokerState":{"ReplicaCountByBrokerId":{"101":18,"102":9,"303":0}}}`))
	})
	server.Start()

	err := downScale(t.Context(), logr.Discard(), model.LabelSet{
		"namespace":             "kafka",
		v1beta1.KafkaCRLabelKey: "kafka",
	}, kubeClient)
	require.True(t, apierrors.IsConflict(err), "expected a conflict, got %v", err)
	assertDownScaleBrokers(t, kubeClient, []int32{101, 102})
}

func newDownScaleTestCluster() *v1beta1.KafkaCluster {
	return &v1beta1.KafkaCluster{
		ObjectMeta: v1.ObjectMeta{Name: "kafka", Namespace: "kafka"},
		Spec: v1beta1.KafkaClusterSpec{
			Brokers: []v1beta1.Broker{{Id: 101}, {Id: 102}, {Id: 303}},
		},
	}
}

func newDownScaleTestClient(t *testing.T, cluster *v1beta1.KafkaCluster) client.Client {
	t.Helper()
	testScheme := runtime.NewScheme()
	require.NoError(t, v1beta1.AddToScheme(testScheme))
	return fake.NewClientBuilder().WithScheme(testScheme).
		WithStatusSubresource(&v1beta1.KafkaCluster{}).WithObjects(cluster).Build()
}

func assertDownScaleBrokers(t *testing.T, kubeClient client.Client, want []int32) {
	t.Helper()
	cluster := &v1beta1.KafkaCluster{}
	require.NoError(t, kubeClient.Get(context.Background(), types.NamespacedName{Name: "kafka", Namespace: "kafka"}, cluster))
	var ids []int32
	for _, broker := range cluster.Spec.Brokers {
		ids = append(ids, broker.Id)
	}
	require.Equal(t, want, ids)
}

func Test_resizePvc(t *testing.T) {
	testClient := fake.NewClientBuilder().WithScheme(newAlertTestScheme(t)).Build()

	// Setup test kafka cluster and pvc
	setupEnvironment(t, testClient)

	testCase := []struct {
		name      string
		alertList []model.Alert
		pvc       corev1.PersistentVolumeClaim
		cluster   v1beta1.KafkaCluster
	}{
		{
			name: "Resize pvc created by default group",
			alertList: []model.Alert{
				{
					Labels: model.LabelSet{
						"namespace":             "kafka",
						"persistentvolumeclaim": "testPvc",
					},
					Annotations: model.LabelSet{
						"command":     "resizePvc",
						"incrementBy": "2G",
					},
				},
			},
			pvc: corev1.PersistentVolumeClaim{
				ObjectMeta: v1.ObjectMeta{
					Name:      "testPvc",
					Namespace: "kafka",
					Labels: map[string]string{
						v1beta1.AppLabelKey:      "kafka",
						v1beta1.BrokerIdLabelKey: "0",
						v1beta1.KafkaCRLabelKey:  "test-cluster",
					},
					Annotations: map[string]string{
						"mountPath":                          "/kafka-logs",
						"volume.kubernetes.io/selected-node": "test-node",
					},
				},
				Spec: corev1.PersistentVolumeClaimSpec{
					StorageClassName: util.StringPointer("gp2"),
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceStorage: resource.MustParse("2Gi"),
						},
					},
				},
			},
			cluster: v1beta1.KafkaCluster{
				ObjectMeta: v1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "kafka",
				},
				Spec: v1beta1.KafkaClusterSpec{
					BrokerConfigGroups: map[string]v1beta1.BrokerConfig{
						"default": {
							StorageConfigs: []v1beta1.StorageConfig{
								{
									MountPath: "/kafka-logs",
									PvcSpec: &corev1.PersistentVolumeClaimSpec{
										Resources: corev1.VolumeResourceRequirements{
											Requests: corev1.ResourceList{
												corev1.ResourceStorage: resource.MustParse("4Gi"),
											},
										},
									},
								},
							},
						},
					},
					Brokers: []v1beta1.Broker{
						{
							Id:                int32(0),
							BrokerConfigGroup: "default",
						},
					},
				},
			},
		},
		{
			name: "Resize pvc from broker specific config",
			alertList: []model.Alert{
				{
					Labels: model.LabelSet{
						"namespace":             "kafka",
						"persistentvolumeclaim": "testPvc",
					},
					Annotations: model.LabelSet{
						"command":     "resizePvc",
						"incrementBy": "2G",
					},
				},
			},
			pvc: corev1.PersistentVolumeClaim{
				ObjectMeta: v1.ObjectMeta{
					Name:      "testPvc",
					Namespace: "kafka",
					Labels: map[string]string{
						v1beta1.AppLabelKey:      "kafka",
						v1beta1.BrokerIdLabelKey: "0",
						v1beta1.KafkaCRLabelKey:  "test-cluster",
					},
					Annotations: map[string]string{
						"mountPath":                          "/kafka-logs",
						"volume.kubernetes.io/selected-node": "test-node",
					},
				},
				Spec: corev1.PersistentVolumeClaimSpec{
					StorageClassName: util.StringPointer("gp2"),
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceStorage: resource.MustParse("2Gi"),
						},
					},
				},
			},
			cluster: v1beta1.KafkaCluster{
				ObjectMeta: v1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "kafka",
				},
				Spec: v1beta1.KafkaClusterSpec{
					BrokerConfigGroups: map[string]v1beta1.BrokerConfig{
						"default": {
							StorageConfigs: []v1beta1.StorageConfig{
								{
									MountPath: "/kafka-logs",
									PvcSpec: &corev1.PersistentVolumeClaimSpec{
										Resources: corev1.VolumeResourceRequirements{
											Requests: corev1.ResourceList{
												corev1.ResourceStorage: resource.MustParse("1Gi"),
											},
										},
									},
								},
							},
						},
					},
					Brokers: []v1beta1.Broker{
						{
							Id: int32(0),
							BrokerConfig: &v1beta1.BrokerConfig{
								StorageConfigs: []v1beta1.StorageConfig{
									{
										MountPath: "/kafka-logs",
										PvcSpec: &corev1.PersistentVolumeClaimSpec{
											Resources: corev1.VolumeResourceRequirements{
												Requests: corev1.ResourceList{
													corev1.ResourceStorage: resource.MustParse("4Gi"),
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	for _, tt := range testCase {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			err := testClient.Create(context.Background(), &tt.pvc)
			if err != nil {
				t.Error("Pvc creation failed", err)
			}
			defer func() {
				if err := testClient.Delete(context.Background(), &tt.pvc); err != nil {
					t.Error("Expected no error, got:", err)
				}
			}()

			err = testClient.Create(context.Background(), &tt.cluster)
			if err != nil {
				t.Error("kafka cluster creation failed", err)
			}

			for _, alert := range tt.alertList {
				err := resizePvc(logr.Discard(), alert.Labels, alert.Annotations, testClient)
				if err != nil {
					t.Errorf("process.resizePvc() error = %v", err)
				}
			}

			var kafkaCluster v1beta1.KafkaCluster
			err = testClient.Get(
				context.Background(),
				types.NamespacedName{Namespace: "kafka", Name: "test-cluster"},
				&kafkaCluster)
			if err != nil {
				t.Errorf("kafka cr was not found, error = %v", err)
			}
			defer func() {
				if err := testClient.Delete(context.Background(), &kafkaCluster); err != nil {
					t.Error("Expected no error, got:", err)
				}
			}()

			fmt.Println(kafkaCluster.Spec.Brokers)
			brokerStorageConfig := &kafkaCluster.Spec.Brokers[0].BrokerConfig.StorageConfigs[0]

			if brokerStorageConfig.PvcSpec.Resources.Requests.Storage().Value() != 6294967296 {
				t.Error("invalid storage size")
			}
			if kafkaCluster.Spec.BrokerConfigGroups["default"].StorageConfigs[0].PvcSpec.Resources.Requests.Storage().Value() !=
				tt.cluster.Spec.BrokerConfigGroups["default"].StorageConfigs[0].PvcSpec.Resources.Requests.Storage().Value() {
				t.Error("request mutated the config group")
			}
		})
	}
}

func Test_addPvc(t *testing.T) {
	testCase := []struct {
		name      string
		alertList []model.Alert
		pvcList   *corev1.PersistentVolumeClaimList
		wantAdded bool
	}{
		{
			name:      "addPvc alert successfully creates pvc",
			wantAdded: true,
			alertList: []model.Alert{
				{
					Labels: model.LabelSet{
						v1beta1.KafkaCRLabelKey: "kafka",
						"namespace":             "kafka",
						"persistentvolumeclaim": "testPvc",
						"node":                  "test-node",
					},
					Annotations: model.LabelSet{
						"command":         "addPvc",
						"mountPathPrefix": "/kafka-logs",
						"diskSize":        "2G",
						"storageClass":    "fast",
					},
				},
			},
			pvcList: &corev1.PersistentVolumeClaimList{
				Items: []corev1.PersistentVolumeClaim{
					{
						ObjectMeta: v1.ObjectMeta{
							Name:      "testPvc",
							Namespace: "kafka",
							Labels: map[string]string{
								v1beta1.AppLabelKey:      "kafka",
								v1beta1.BrokerIdLabelKey: "0",
								v1beta1.KafkaCRLabelKey:  "kafka",
							},
							Annotations: map[string]string{
								"mountPath":                          "/kafka-logs",
								"volume.kubernetes.io/selected-node": "test-node",
							},
						},
						Spec: corev1.PersistentVolumeClaimSpec{
							StorageClassName: util.StringPointer("gp2"),
						},
					},
				},
			},
		},
		{
			name: "addPvc skips pvc creation because of an existing unbound pvc",
			alertList: []model.Alert{
				{
					Labels: model.LabelSet{
						v1beta1.KafkaCRLabelKey: "kafka",
						"namespace":             "kafka",
						"persistentvolumeclaim": "testPvc1",
						"node":                  "test-node",
					},
					Annotations: model.LabelSet{
						"command":         "addPvc",
						"mountPathPrefix": "/kafka-logs",
						"diskSize":        "2G",
					},
				},
				{
					Labels: model.LabelSet{
						v1beta1.KafkaCRLabelKey: "kafka",
						"namespace":             "kafka",
						"persistentvolumeclaim": "testPvc2",
						"node":                  "test-node",
					},
					Annotations: model.LabelSet{
						"command":         "addPvc",
						"mountPathPrefix": "/kafka-logs2",
						"diskSize":        "4G",
					},
				},
			},
			pvcList: &corev1.PersistentVolumeClaimList{
				Items: []corev1.PersistentVolumeClaim{
					{
						ObjectMeta: v1.ObjectMeta{
							Name:      "testPvc1",
							Namespace: "kafka",
							Labels: map[string]string{
								v1beta1.AppLabelKey:      "kafka",
								v1beta1.BrokerIdLabelKey: "0",
								v1beta1.KafkaCRLabelKey:  "kafka",
							},
							Annotations: map[string]string{
								"mountPath":                          "/kafka-logs",
								"volume.kubernetes.io/selected-node": "test-node",
							},
						},
						Spec: corev1.PersistentVolumeClaimSpec{
							StorageClassName: util.StringPointer("gp2"),
						},
						Status: corev1.PersistentVolumeClaimStatus{
							Phase: corev1.ClaimPending,
						},
					},
					{
						ObjectMeta: v1.ObjectMeta{
							Name:      "testPvc2",
							Namespace: "kafka",
							Labels: map[string]string{
								v1beta1.AppLabelKey:      "kafka",
								v1beta1.BrokerIdLabelKey: "0",
								v1beta1.KafkaCRLabelKey:  "kafka",
							},
							Annotations: map[string]string{
								"mountPath":                          "/kafka-logs",
								"volume.kubernetes.io/selected-node": "test-node",
							},
						},
						Spec: corev1.PersistentVolumeClaimSpec{
							StorageClassName: util.StringPointer("gp2"),
						},
						Status: corev1.PersistentVolumeClaimStatus{
							Phase: corev1.ClaimPending,
						},
					},
				},
			},
		},
	}

	for _, tt := range testCase {
		t.Run(tt.name, func(t *testing.T) {
			testClient := fake.NewClientBuilder().WithScheme(newAlertTestScheme(t)).Build()
			setupEnvironment(t, testClient)
			for _, pvc := range tt.pvcList.Items {
				pvc := pvc
				err := testClient.Create(context.Background(), &pvc)
				if err != nil {
					t.Error("Pvc creation failed", err)
				}
			}

			for _, alert := range tt.alertList {
				err := addPvc(logr.Discard(), alert.Labels, alert.Annotations, testClient)
				if err != nil {
					t.Errorf("process.addPvc() error = %v", err)
				}
			}

			var kafkaCluster v1beta1.KafkaCluster
			err := testClient.Get(
				context.Background(),
				types.NamespacedName{Namespace: "kafka", Name: "kafka"},
				&kafkaCluster)
			if err != nil {
				t.Errorf("kafka cr was not found, error = %v", err)
			}

			var storage []v1beta1.StorageConfig
			if config := kafkaCluster.Spec.Brokers[0].BrokerConfig; config != nil {
				storage = config.StorageConfigs
			}
			if !tt.wantAdded {
				require.Empty(t, storage)
				return
			}
			require.Len(t, storage, 1)
			require.Regexp(t, "^/kafka-logs-.{6}$", storage[0].MountPath)
			require.Equal(t, "2G", storage[0].PvcSpec.Resources.Requests.Storage().String())
			require.Equal(t, util.StringPointer("fast"), storage[0].PvcSpec.StorageClassName)
			require.Nil(t, kafkaCluster.Spec.Brokers[1].BrokerConfig, "only the broker of the PVC gets a disk")
		})
	}
}

func Test_upScale(t *testing.T) {
	testClient := fake.NewClientBuilder().WithScheme(newAlertTestScheme(t)).Build()

	testCases := []struct {
		testName        string
		kafkaCluster    v1beta1.KafkaCluster
		alert           model.Alert
		expectedBrokers []v1beta1.Broker
	}{
		{
			testName: "upScale with config group",
			kafkaCluster: v1beta1.KafkaCluster{
				ObjectMeta: v1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "test-namespace",
				},
				Spec: v1beta1.KafkaClusterSpec{
					BrokerConfigGroups: map[string]v1beta1.BrokerConfig{
						"default": {
							StorageConfigs: []v1beta1.StorageConfig{
								{
									MountPath: "/kafka-logs",
									PvcSpec: &corev1.PersistentVolumeClaimSpec{
										AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
										Resources: corev1.VolumeResourceRequirements{
											Requests: corev1.ResourceList{
												corev1.ResourceStorage: resource.MustParse("4Gi"),
											},
										},
									},
								},
							},
						},
					},
					Brokers: []v1beta1.Broker{{Id: 0, BrokerConfigGroup: "default"}},
				},
			},
			alert: model.Alert{
				Labels: model.LabelSet{
					v1beta1.KafkaCRLabelKey: "test-cluster",
					"namespace":             "test-namespace",
					"severity":              "critical",
					"alertGroup":            "test",
				},
				Annotations: map[model.LabelName]model.LabelValue{
					"command":           "upScale",
					"brokerConfigGroup": "default",
				},
			},
			expectedBrokers: []v1beta1.Broker{{Id: 0, BrokerConfigGroup: "default"}, {Id: 1, BrokerConfigGroup: "default"}},
		},
		{
			testName: "upScale with broker config",
			kafkaCluster: v1beta1.KafkaCluster{
				ObjectMeta: v1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "test-namespace",
				},
				Spec: v1beta1.KafkaClusterSpec{
					BrokerConfigGroups: map[string]v1beta1.BrokerConfig{
						"default": {
							StorageConfigs: []v1beta1.StorageConfig{
								{
									MountPath: "/kafka-logs",
									PvcSpec: &corev1.PersistentVolumeClaimSpec{
										Resources: corev1.VolumeResourceRequirements{
											Requests: corev1.ResourceList{
												corev1.ResourceStorage: resource.MustParse("4Gi"),
											},
										},
									},
								},
							},
						},
					},
					Brokers: []v1beta1.Broker{{Id: 0, BrokerConfigGroup: "default"}},
				},
			},
			alert: model.Alert{
				Labels: model.LabelSet{
					v1beta1.KafkaCRLabelKey: "test-cluster",
					"namespace":             "test-namespace",
					"severity":              "critical",
					"alertGroup":            "test",
				},
				Annotations: map[model.LabelName]model.LabelValue{
					"command":           "upScale",
					"storageClass":      "gp2",
					"mountPath":         "/kafkalog",
					"diskSize":          "10G",
					"image":             "org/kafka:tag",
					"brokerAnnotations": "{ \"test annotation1\": \"ann value1\", \"test annotation2\": \"ann value2\" }",
				},
			},
			expectedBrokers: []v1beta1.Broker{
				{Id: 0, BrokerConfigGroup: "default"},
				{Id: 1, BrokerConfig: &v1beta1.BrokerConfig{
					Image:             "org/kafka:tag",
					BrokerAnnotations: map[string]string{"test annotation1": "ann value1", "test annotation2": "ann value2"},
					StorageConfigs: []v1beta1.StorageConfig{
						{
							MountPath: "/kafkalog",
							PvcSpec: &corev1.PersistentVolumeClaimSpec{
								StorageClassName: util.StringPointer("gp2"),
								AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
								Resources: corev1.VolumeResourceRequirements{
									Requests: map[corev1.ResourceName]resource.Quantity{
										corev1.ResourceStorage: resource.MustParse("10G"),
									},
								},
							},
						},
					},
				}}},
		},
	}

	for _, test := range testCases {
		test := test
		t.Run(test.testName, func(t *testing.T) {
			if err := testClient.Create(context.Background(), &test.kafkaCluster); err != nil {
				t.Error(err)
				return
			}

			defer func() {
				if err := testClient.Delete(context.Background(), &test.kafkaCluster); err != nil {
					t.Error("Expected no error, got:", err)
				}
			}()

			if err := upScale(logr.Discard(), test.alert.Labels, test.alert.Annotations, testClient); err != nil {
				t.Error(err)
				return
			}

			var kafkaCluster v1beta1.KafkaCluster
			if err := testClient.Get(
				context.Background(),
				types.NamespacedName{Namespace: test.kafkaCluster.GetNamespace(), Name: test.kafkaCluster.GetName()},
				&kafkaCluster); err != nil {
				t.Error(err)
				return
			}

			m := gomega.ConsistOf(test.expectedBrokers)
			if ok, _ := m.Match(kafkaCluster.Spec.Brokers); !ok {
				t.Error(m.FailureMessage(kafkaCluster.Spec.Brokers))
				return
			}
		})
	}
}

func Test_downScale(t *testing.T) {
	testClient := fake.NewClientBuilder().WithScheme(newAlertTestScheme(t)).Build()
	ctx, cancelFunc := context.WithCancel(context.Background())
	defer cancelFunc()

	testCases := []struct {
		testName        string
		kafkaCluster    v1beta1.KafkaCluster
		alert           model.Alert
		expectedBrokers []v1beta1.Broker
	}{
		{
			testName: "downscale with broker id",
			kafkaCluster: v1beta1.KafkaCluster{
				ObjectMeta: v1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "test-namespace",
				},
				Spec: v1beta1.KafkaClusterSpec{
					BrokerConfigGroups: map[string]v1beta1.BrokerConfig{
						"default": {
							StorageConfigs: []v1beta1.StorageConfig{
								{
									MountPath: "/kafka-logs",
									PvcSpec: &corev1.PersistentVolumeClaimSpec{
										AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
										Resources: corev1.VolumeResourceRequirements{
											Requests: corev1.ResourceList{
												corev1.ResourceStorage: resource.MustParse("4Gi"),
											},
										},
									},
								},
							},
						},
					},
					Brokers: []v1beta1.Broker{{Id: 0, BrokerConfigGroup: "default"}, {Id: 1, BrokerConfigGroup: "default"}},
				},
			},
			// Remove broker with id 1 using alert
			alert: model.Alert{
				Labels: model.LabelSet{
					v1beta1.KafkaCRLabelKey:  "test-cluster",
					"namespace":              "test-namespace",
					"severity":               "critical",
					"alertGroup":             "test",
					v1beta1.BrokerIdLabelKey: "1",
				},
				Annotations: map[model.LabelName]model.LabelValue{
					"command":           "downscale",
					"brokerConfigGroup": "default",
				},
			},
			expectedBrokers: []v1beta1.Broker{{Id: 0, BrokerConfigGroup: "default"}},
		},
	}

	for _, test := range testCases {
		test := test
		t.Run(test.testName, func(t *testing.T) {
			if err := testClient.Create(context.Background(), &test.kafkaCluster); err != nil {
				t.Error(err)
				return
			}
			defer func() {
				if err := testClient.Delete(context.Background(), &test.kafkaCluster); err != nil {
					t.Error("Expected no error, got:", err)
				}
			}()

			if err := downScale(ctx, logr.Discard(), test.alert.Labels, testClient); err != nil {
				t.Error(err)
				return
			}

			var kafkaCluster v1beta1.KafkaCluster
			if err := testClient.Get(
				context.Background(),
				types.NamespacedName{Namespace: test.kafkaCluster.GetNamespace(), Name: test.kafkaCluster.GetName()},
				&kafkaCluster); err != nil {
				t.Error(err)
				return
			}

			m := gomega.ConsistOf(test.expectedBrokers)
			if ok, _ := m.Match(kafkaCluster.Spec.Brokers); !ok {
				t.Error(m.FailureMessage(kafkaCluster.Spec.Brokers))
				return
			}
		})
	}
}

func setupEnvironment(t *testing.T, testClient client.Client) {
	storageResourceQuantity, err := resource.ParseQuantity("10Gi")
	if err != nil {
		t.Error(err)
	}

	err = testClient.Create(context.Background(), &v1beta1.KafkaCluster{
		ObjectMeta: v1.ObjectMeta{
			Name:      "kafka",
			Namespace: "kafka",
		},
		Spec: v1beta1.KafkaClusterSpec{
			Brokers: []v1beta1.Broker{
				{
					Id:                0,
					BrokerConfigGroup: "default",
				},
				{
					Id:                1,
					BrokerConfigGroup: "default",
				},
				{
					Id:                2,
					BrokerConfigGroup: "default",
				},
			},
			BrokerConfigGroups: map[string]v1beta1.BrokerConfig{
				"default": {
					StorageConfigs: []v1beta1.StorageConfig{
						{
							MountPath: "/kafka-logs",
							PvcSpec: &corev1.PersistentVolumeClaimSpec{
								AccessModes: []corev1.PersistentVolumeAccessMode{
									"ReadWriteOnce",
								},
								Resources: corev1.VolumeResourceRequirements{
									Requests: map[corev1.ResourceName]resource.Quantity{
										"storage": storageResourceQuantity,
									},
								},
							},
						},
					},
				},
			},
		},
	})

	if err != nil {
		t.Error(err)
	}
}

// A degraded cluster gets capacity added, but no broker removed. The limits and an open Cruise Control task stop both.
func TestExamineAlertChangesNumberOfBrokers(t *testing.T) {
	limits := func(down, up int) *v1beta1.AlertManagerConfig {
		return &v1beta1.AlertManagerConfig{DownScaleLimit: down, UpScaleLimit: up}
	}
	for _, tc := range []struct {
		state   v1beta1.ClusterState
		task    v1beta1.CruiseControlState // of broker 0
		command model.LabelValue
		limits  *v1beta1.AlertManagerConfig
		brokers int // 2 at the start
	}{
		{v1beta1.KafkaClusterRunning, v1beta1.GracefulUpscaleSucceeded, UpScaleCommand, nil, 3},
		{v1beta1.KafkaClusterRunning, v1beta1.GracefulUpscaleSucceeded, DownScaleCommand, nil, 1},
		{v1beta1.KafkaClusterRunning, v1beta1.GracefulUpscaleSucceeded, UpScaleCommand, limits(0, 3), 3},
		{v1beta1.KafkaClusterRunning, v1beta1.GracefulUpscaleSucceeded, UpScaleCommand, limits(0, 2), 2},
		{v1beta1.KafkaClusterRunning, v1beta1.GracefulUpscaleSucceeded, DownScaleCommand, limits(1, 0), 1},
		{v1beta1.KafkaClusterRunning, v1beta1.GracefulUpscaleSucceeded, DownScaleCommand, limits(2, 0), 2},
		{v1beta1.KafkaClusterRunning, v1beta1.GracefulUpscaleRequired, UpScaleCommand, nil, 2},
		{v1beta1.KafkaClusterRunning, v1beta1.GracefulUpscaleRequired, DownScaleCommand, nil, 2},
		{v1beta1.KafkaClusterDegraded, v1beta1.GracefulUpscaleSucceeded, UpScaleCommand, nil, 3},
		{v1beta1.KafkaClusterDegraded, v1beta1.GracefulUpscaleSucceeded, DownScaleCommand, nil, 2},
		{v1beta1.KafkaClusterReconciling, v1beta1.GracefulUpscaleSucceeded, UpScaleCommand, nil, 2},
		{v1beta1.KafkaClusterRollingUpgrading, v1beta1.GracefulUpscaleSucceeded, UpScaleCommand, nil, 2},
	} {
		t.Run(fmt.Sprintf("%s %s %s %+v", tc.state, tc.task, tc.command, tc.limits), func(t *testing.T) {
			cluster := &v1beta1.KafkaCluster{
				ObjectMeta: v1.ObjectMeta{Name: "kafka", Namespace: "kafka"},
				Spec: v1beta1.KafkaClusterSpec{
					AlertManagerConfig: tc.limits,
					BrokerConfigGroups: map[string]v1beta1.BrokerConfig{"default": {}},
					Brokers:            []v1beta1.Broker{{Id: 1, BrokerConfigGroup: "default"}, {Id: 0, BrokerConfigGroup: "default"}},
				},
				Status: v1beta1.KafkaClusterStatus{State: tc.state, BrokersState: map[string]v1beta1.BrokerState{
					"0": {GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: tc.task}},
				}},
			}
			kubeClient := newDownScaleTestClient(t, cluster)
			e := &examiner{Client: kubeClient, Log: logr.Discard(), Alert: &currentAlertStruct{
				Labels:      model.LabelSet{v1beta1.KafkaCRLabelKey: "kafka", "namespace": "kafka", "brokerId": "1"},
				Annotations: model.LabelSet{"command": tc.command, "brokerConfigGroup": "default"},
			}}

			_, err := e.examineAlert(context.Background(), 0)
			require.NoError(t, err)
			require.NoError(t, kubeClient.Get(context.Background(), client.ObjectKeyFromObject(cluster), cluster))
			require.Len(t, cluster.Spec.Brokers, tc.brokers)
			ids := map[int32]bool{}
			for _, broker := range cluster.Spec.Brokers {
				ids[broker.Id] = true
			}
			require.Len(t, ids, tc.brokers, "each broker has its own ID")
		})
	}
}
