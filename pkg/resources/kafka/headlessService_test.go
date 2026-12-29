// Copyright © 2023 Cisco Systems, Inc. and/or its affiliates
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
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.uber.org/mock/gomock"

	apiutil "github.com/banzaicloud/koperator/api/util"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/resources"
	mocks "github.com/banzaicloud/koperator/pkg/resources/kafka/mocks"
	"github.com/banzaicloud/koperator/pkg/util"
)

func TestIsNodePortAccessMethodInUseAmongExternalListeners(t *testing.T) {
	testCases := []struct {
		testName                                                string
		externalListeners                                       []v1beta1.ExternalListenerConfig
		expectedNodePortAccessMethodInUseAmongExternalListeners bool
	}{
		{
			testName: "All external listeners use NodePort access method",
			externalListeners: []v1beta1.ExternalListenerConfig{
				{
					AccessMethod: corev1.ServiceTypeNodePort,
				},
				{
					AccessMethod: corev1.ServiceTypeNodePort,
				},
				{
					AccessMethod: corev1.ServiceTypeNodePort,
				},
			},
			expectedNodePortAccessMethodInUseAmongExternalListeners: true,
		},
		{
			testName: "All external listeners use non-NodePort access method",
			externalListeners: []v1beta1.ExternalListenerConfig{
				{
					AccessMethod: corev1.ServiceTypeLoadBalancer,
				},
				{
					AccessMethod: corev1.ServiceTypeClusterIP,
				},
			},
			expectedNodePortAccessMethodInUseAmongExternalListeners: false,
		},
		{
			testName: "External listeners with mixed usages of NodePort and non-NodePort access methods",
			externalListeners: []v1beta1.ExternalListenerConfig{
				{
					AccessMethod: corev1.ServiceTypeLoadBalancer,
				},
				{
					AccessMethod: corev1.ServiceTypeNodePort,
				},
			},
			expectedNodePortAccessMethodInUseAmongExternalListeners: true,
		},
	}

	for _, test := range testCases {
		t.Run(test.testName, func(t *testing.T) {
			actualNodePortAccessMethodInUseAmongExternalListeners := isNodePortAccessMethodInUseAmongExternalListeners(test.externalListeners)

			require.Equal(t, test.expectedNodePortAccessMethodInUseAmongExternalListeners, actualNodePortAccessMethodInUseAmongExternalListeners)
		})
	}
}

// A change of HeadlessServiceEnabled deletes only the Services that nobody uses any more.
func TestServicesAfterChangeOfTheAddresses(t *testing.T) {
	for name, tc := range map[string]struct {
		headless bool
		access   corev1.ServiceType
		gone     []string
	}{
		"headless":              {true, corev1.ServiceTypeLoadBalancer, []string{"kafka-all-broker", "kafka-0", "kafka-0-external"}},
		"headless and NodePort": {true, corev1.ServiceTypeNodePort, []string{"kafka-all-broker", "kafka-0"}},
		"not headless":          {false, corev1.ServiceTypeLoadBalancer, []string{"kafka-headless"}},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := &v1beta1.KafkaCluster{ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka"}}
			cluster.Spec.HeadlessServiceEnabled = tc.headless
			cluster.Spec.ListenersConfig.ExternalListeners = []v1beta1.ExternalListenerConfig{{AccessMethod: tc.access}}
			service := func(name, clusterName string, labels map[string]string, serviceType corev1.ServiceType) *corev1.Service {
				return &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kafka", Labels: apiutil.MergeLabels(apiutil.LabelsForKafka(clusterName), labels)},
					Spec:       corev1.ServiceSpec{Type: serviceType},
				}
			}
			broker := map[string]string{v1beta1.BrokerIdLabelKey: "0"}
			services := map[string]*corev1.Service{}
			var objects []client.Object
			for _, svc := range []*corev1.Service{
				service("kafka-all-broker", "kafka", nil, corev1.ServiceTypeClusterIP),
				service("kafka-headless", "kafka", nil, corev1.ServiceTypeClusterIP),
				service("kafka-0", "kafka", broker, corev1.ServiceTypeClusterIP),
				service("kafka-0-external", "kafka", broker, corev1.ServiceTypeNodePort),
				service("other-0", "other", broker, corev1.ServiceTypeClusterIP),
			} {
				services[svc.Name] = svc
				objects = append(objects, svc)
			}
			c := newTestClient(t, cluster, objects...)
			r := &Reconciler{Reconciler: resources.Reconciler{Client: c, KafkaCluster: cluster}}

			// The test client fails the test if any other Service is deleted.
			for range 2 {
				require.NoError(t, r.cleanupServiceTopology(t.Context(), logr.Discard(), nil, nil))
			}
			for _, name := range tc.gone {
				requireGone(t, c, services[name])
			}
		})
	}
}

func TestNonNodePortServices(t *testing.T) {
	testCases := []struct {
		testName                    string
		services                    corev1.ServiceList
		expectedNonNodePortServices corev1.ServiceList
	}{
		{
			testName: "Services with mixed NodePort and non-NodePort services that are evenly distributed",
			services: corev1.ServiceList{
				Items: []corev1.Service{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "NodePort service 1",
						},
						Spec: corev1.ServiceSpec{
							Type: corev1.ServiceTypeNodePort,
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "Non-NodePort service 1",
						},
						Spec: corev1.ServiceSpec{
							Type: corev1.ServiceTypeLoadBalancer,
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "NodePort service 2",
						},
						Spec: corev1.ServiceSpec{
							Type: corev1.ServiceTypeNodePort,
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "Non-NodePort service 2",
						},
						Spec: corev1.ServiceSpec{
							Type: corev1.ServiceTypeClusterIP,
						},
					},
				},
			},
			expectedNonNodePortServices: corev1.ServiceList{
				Items: []corev1.Service{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "Non-NodePort service 1",
						},
						Spec: corev1.ServiceSpec{
							Type: corev1.ServiceTypeLoadBalancer,
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "Non-NodePort service 2",
						},
						Spec: corev1.ServiceSpec{
							Type: corev1.ServiceTypeClusterIP,
						},
					},
				},
			},
		},
		{
			testName: "Services with mixed NodePort and non-NodePort services that are non-evenly distributed",
			services: corev1.ServiceList{
				Items: []corev1.Service{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "Non-NodePort service 1",
						},
						Spec: corev1.ServiceSpec{
							Type: corev1.ServiceTypeLoadBalancer,
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "NodePort service 1",
						},
						Spec: corev1.ServiceSpec{
							Type: corev1.ServiceTypeNodePort,
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "Non-NodePort service 2",
						},
						Spec: corev1.ServiceSpec{
							Type: corev1.ServiceTypeClusterIP,
						},
					},
				},
			},
			expectedNonNodePortServices: corev1.ServiceList{
				Items: []corev1.Service{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "Non-NodePort service 1",
						},
						Spec: corev1.ServiceSpec{
							Type: corev1.ServiceTypeLoadBalancer,
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "Non-NodePort service 2",
						},
						Spec: corev1.ServiceSpec{
							Type: corev1.ServiceTypeClusterIP,
						},
					},
				},
			},
		},
		{
			testName: "Services with only NodePort services",
			services: corev1.ServiceList{
				Items: []corev1.Service{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "NodePort service 1",
						},
						Spec: corev1.ServiceSpec{
							Type: corev1.ServiceTypeNodePort,
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "NodePort service 2",
						},
						Spec: corev1.ServiceSpec{
							Type: corev1.ServiceTypeNodePort,
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "NodePort service 3",
						},
						Spec: corev1.ServiceSpec{
							Type: corev1.ServiceTypeNodePort,
						},
					},
				},
			},
			expectedNonNodePortServices: corev1.ServiceList{},
		},
		{
			testName: "Services with only non-NodePort services",
			services: corev1.ServiceList{
				Items: []corev1.Service{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "Non-NodePort service 1",
						},
						Spec: corev1.ServiceSpec{
							Type: corev1.ServiceTypeLoadBalancer,
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "Non-NodePort service 2",
						},
						Spec: corev1.ServiceSpec{
							Type: corev1.ServiceTypeClusterIP,
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "Non-NodePort service 3",
						},
						Spec: corev1.ServiceSpec{
							Type: corev1.ServiceTypeClusterIP,
						},
					},
				},
			},
			expectedNonNodePortServices: corev1.ServiceList{
				Items: []corev1.Service{{
					ObjectMeta: metav1.ObjectMeta{
						Name: "Non-NodePort service 1",
					},
					Spec: corev1.ServiceSpec{
						Type: corev1.ServiceTypeLoadBalancer,
					},
				},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "Non-NodePort service 2",
						},
						Spec: corev1.ServiceSpec{
							Type: corev1.ServiceTypeClusterIP,
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "Non-NodePort service 3",
						},
						Spec: corev1.ServiceSpec{
							Type: corev1.ServiceTypeClusterIP,
						},
					},
				},
			},
		},
	}

	for _, test := range testCases {
		t.Run(test.testName, func(t *testing.T) {
			actualNonNodePortServices := nonNodePortServices(test.services)

			require.Equal(t, test.expectedNonNodePortServices, actualNonNodePortServices)
		})
	}
}

func TestHeadlessServiceKraft(t *testing.T) {
	testCases := []struct {
		testName        string
		expectedService *corev1.Service
	}{
		{
			testName: "Services with mixed NodePort and non-NodePort services that are evenly distributed",
			expectedService: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "kafka-headless",
					Namespace:   "kafka",
					Labels:      map[string]string{"isBrokerNode": "true", "app": "kafka", "kafka_cr": "kafka"},
					Annotations: map[string]string{},
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion:         "",
							Kind:               "",
							Name:               "kafka",
							UID:                "",
							Controller:         util.BoolPointer(true),
							BlockOwnerDeletion: util.BoolPointer(true),
						},
					},
				},
				Spec: corev1.ServiceSpec{
					Type:            corev1.ServiceTypeClusterIP,
					SessionAffinity: corev1.ServiceAffinityNone,
					Selector:        apiutil.LabelsForBroker("kafka"),
					Ports: []corev1.ServicePort{
						{
							Name:       "metrics",
							Protocol:   "TCP",
							Port:       9020,
							TargetPort: intstr.FromInt(9020),
							NodePort:   0,
						},
					},
					ClusterIP:                corev1.ClusterIPNone,
					PublishNotReadyAddresses: true,
				},
			},
		},
	}
	mockCtrl := gomock.NewController(t)

	for _, test := range testCases {
		t.Run(test.testName, func(t *testing.T) {
			mockClient := mocks.NewMockClient(mockCtrl)
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			r := Reconciler{
				Reconciler: resources.Reconciler{
					Client: mockClient,
					KafkaCluster: &v1beta1.KafkaCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "kafka",
							Namespace: "kafka",
						},
						Spec: v1beta1.KafkaClusterSpec{
							KRaftMode: true,
						},
					},
				},
			}

			actualService := r.headlessService()

			require.Equal(t, test.expectedService, actualService)
		})
	}
}

func TestHeadlessControllerServiceKraft(t *testing.T) {
	testCases := []struct {
		testName        string
		expectedService *corev1.Service
	}{
		{
			testName: "Headless Controller Service for Kraft",
			expectedService: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "kafka-controller-headless",
					Namespace:   "kafka",
					Labels:      map[string]string{"isControllerNode": "true", "app": "kafka", "kafka_cr": "kafka"},
					Annotations: map[string]string{},
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion:         "",
							Kind:               "",
							Name:               "kafka",
							UID:                "",
							Controller:         util.BoolPointer(true),
							BlockOwnerDeletion: util.BoolPointer(true),
						},
					},
				},
				Spec: corev1.ServiceSpec{
					Type:            corev1.ServiceTypeClusterIP,
					SessionAffinity: corev1.ServiceAffinityNone,
					Selector:        apiutil.LabelsForController("kafka"),
					Ports: []corev1.ServicePort{
						{
							Name:       "metrics",
							Protocol:   "TCP",
							Port:       9020,
							TargetPort: intstr.FromInt(9020),
							NodePort:   0,
						},
					},
					ClusterIP:                corev1.ClusterIPNone,
					PublishNotReadyAddresses: true,
				},
			},
		},
	}
	mockCtrl := gomock.NewController(t)

	for _, test := range testCases {
		t.Run(test.testName, func(t *testing.T) {
			mockClient := mocks.NewMockClient(mockCtrl)
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			r := Reconciler{
				Reconciler: resources.Reconciler{
					Client: mockClient,
					KafkaCluster: &v1beta1.KafkaCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "kafka",
							Namespace: "kafka",
						},
						Spec: v1beta1.KafkaClusterSpec{
							KRaftMode: true,
						},
					},
				},
			}

			actualService := r.headlessControllerService()

			require.Equal(t, test.expectedService, actualService)
		})
	}
}
