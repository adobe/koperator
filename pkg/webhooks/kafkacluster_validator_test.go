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

package webhooks

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/banzaicloud/koperator/pkg/util"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

func TestCheckUniqueListenerContainerPort(t *testing.T) {
	testCases := []struct {
		testName  string
		listeners v1beta1.ListenersConfig
		expected  field.ErrorList
	}{
		{
			testName: "unique values",
			listeners: v1beta1.ListenersConfig{
				InternalListeners: []v1beta1.InternalListenerConfig{
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "test-internal1", ContainerPort: 29092},
					},
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "test-internal2", ContainerPort: 29093},
					},
				},
				ExternalListeners: []v1beta1.ExternalListenerConfig{
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "test-external1", ContainerPort: 9094},
					},
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "test-external2", ContainerPort: 9095},
					},
				},
			},
			expected: nil,
		},
		{
			testName: "non-unique containerPorts with only internalListeners",
			listeners: v1beta1.ListenersConfig{
				InternalListeners: []v1beta1.InternalListenerConfig{
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "test-internal1", ContainerPort: 29092},
					},
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "test-internal2", ContainerPort: 29092},
					},
				},
			},
			expected: append(field.ErrorList{},
				field.Duplicate(field.NewPath("spec").Child("listenersConfig").Child("internalListeners").Index(1).Child("containerPort"), int32(29092))),
		},
		{
			testName: "non-unique containerPorts with only externalListeners",
			listeners: v1beta1.ListenersConfig{
				ExternalListeners: []v1beta1.ExternalListenerConfig{
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "test-external1", ContainerPort: 9094},
					},
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "test-external2", ContainerPort: 9094},
					},
				},
			},
			expected: append(field.ErrorList{},
				field.Duplicate(field.NewPath("spec").Child("listenersConfig").Child("externalListeners").Index(1).Child("containerPort"), int32(9094))),
		},
		{
			testName: "non-unique containerPorts across both listener types single error",
			listeners: v1beta1.ListenersConfig{
				InternalListeners: []v1beta1.InternalListenerConfig{
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "test-internal1", ContainerPort: 39098},
					},
				},
				ExternalListeners: []v1beta1.ExternalListenerConfig{
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "test-external1", ContainerPort: 39098},
					},
				},
			},
			expected: append(field.ErrorList{},
				field.Duplicate(field.NewPath("spec").Child("listenersConfig").Child("externalListeners").Index(0).Child("containerPort"), int32(39098))),
		},
		{
			testName: "non-unique containerPorts across both listener types two errors",
			listeners: v1beta1.ListenersConfig{
				InternalListeners: []v1beta1.InternalListenerConfig{
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "test-internal1", ContainerPort: 39098},
					},
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "test-internal2", ContainerPort: 39098},
					},
				},
				ExternalListeners: []v1beta1.ExternalListenerConfig{
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "test-external1", ContainerPort: 39098},
					},
				},
			},
			expected: append(field.ErrorList{},
				field.Duplicate(field.NewPath("spec").Child("listenersConfig").Child("internalListeners").Index(1).Child("containerPort"), int32(39098)),
				field.Duplicate(field.NewPath("spec").Child("listenersConfig").Child("externalListeners").Index(0).Child("containerPort"), int32(39098)),
			),
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.testName, func(t *testing.T) {
			got := checkUniqueListenerContainerPort(testCase.listeners)
			require.Equal(t, testCase.expected, got)
		})
	}
}

func TestCheckExternalListenerStartingPort(t *testing.T) {
	testCases := []struct {
		testName         string
		kafkaClusterSpec v1beta1.KafkaClusterSpec
		expected         field.ErrorList
	}{
		{
			// In this test case, all resulting external port numbers should be valid
			testName: "valid config: 3 brokers with 2 externalListeners",
			kafkaClusterSpec: v1beta1.KafkaClusterSpec{
				Brokers: []v1beta1.Broker{{Id: 900}, {Id: 901}, {Id: 902}},
				ListenersConfig: v1beta1.ListenersConfig{
					ExternalListeners: []v1beta1.ExternalListenerConfig{
						{
							CommonListenerSpec:   v1beta1.CommonListenerSpec{Name: "test-external1"},
							ExternalStartingPort: 19090,
						},
						{
							CommonListenerSpec:   v1beta1.CommonListenerSpec{Name: "test-external2"},
							ExternalStartingPort: 29090,
						},
					},
				},
			},
			expected: nil,
		},
		{
			// In this test case, both externalListeners have an externalStartinPort that is already >65535
			// so both should generate field.Error's for all brokers/brokerIDs
			testName: "invalid config: 3 brokers with 2 out-of-range externalListeners",
			kafkaClusterSpec: v1beta1.KafkaClusterSpec{
				Brokers: []v1beta1.Broker{{Id: 900}, {Id: 901}, {Id: 902}},
				ListenersConfig: v1beta1.ListenersConfig{
					ExternalListeners: []v1beta1.ExternalListenerConfig{
						{
							CommonListenerSpec:   v1beta1.CommonListenerSpec{Name: "test-external1"},
							ExternalStartingPort: 79090,
						},
						{
							CommonListenerSpec:   v1beta1.CommonListenerSpec{Name: "test-external2"},
							ExternalStartingPort: 89090,
						},
					},
				},
			},
			expected: append(field.ErrorList{},
				field.Invalid(field.NewPath("spec").Child("listenersConfig").Child("externalListeners").Index(0).Child("externalStartingPort"), int32(79090),
					invalidExternalListenerStartingPortErrMsg+": "+fmt.Sprintf("ExternalListener '%s' would generate external access port numbers (externalStartingPort + Broker ID) that are out of range (not between 1 and 65535) for brokers %v",
						"test-external1", []int32{900, 901, 902})),
				field.Invalid(field.NewPath("spec").Child("listenersConfig").Child("externalListeners").Index(1).Child("externalStartingPort"), int32(89090),
					invalidExternalListenerStartingPortErrMsg+": "+fmt.Sprintf("ExternalListener '%s' would generate external access port numbers (externalStartingPort + Broker ID) that are out of range (not between 1 and 65535) for brokers %v",
						"test-external2", []int32{900, 901, 902})),
			),
		},
		{
			// In this test case:
			// - external1 should be invalid for brokers [11, 102] but not [0] (sum is not >65535)
			// - external2 should be invalid for brokers [102] but not [0, 11]
			testName: "invalid config: 3 brokers with 2 at-the-limit externalListeners",
			kafkaClusterSpec: v1beta1.KafkaClusterSpec{
				Brokers: []v1beta1.Broker{{Id: 0}, {Id: 11}, {Id: 102}},
				ListenersConfig: v1beta1.ListenersConfig{
					ExternalListeners: []v1beta1.ExternalListenerConfig{
						{
							CommonListenerSpec:   v1beta1.CommonListenerSpec{Name: "test-external1"},
							ExternalStartingPort: 65535,
						},
						{
							CommonListenerSpec:   v1beta1.CommonListenerSpec{Name: "test-external2"},
							ExternalStartingPort: 65434,
						},
					},
				},
			},
			expected: append(field.ErrorList{},
				field.Invalid(field.NewPath("spec").Child("listenersConfig").Child("externalListeners").Index(0).Child("externalStartingPort"), int32(65535),
					invalidExternalListenerStartingPortErrMsg+": "+fmt.Sprintf("ExternalListener '%s' would generate external access port numbers (externalStartingPort + Broker ID) that are out of range (not between 1 and 65535) for brokers %v",
						"test-external1", []int32{11, 102})),
				field.Invalid(field.NewPath("spec").Child("listenersConfig").Child("externalListeners").Index(1).Child("externalStartingPort"), int32(65434),
					invalidExternalListenerStartingPortErrMsg+": "+fmt.Sprintf("ExternalListener '%s' would generate external access port numbers (externalStartingPort + Broker ID) that are out of range (not between 1 and 65535) for brokers %v",
						"test-external2", []int32{102})),
			),
		},
		{
			testName: "invalid config: brokers with in-range external port numbers, but they collide with the envoy ports",
			kafkaClusterSpec: v1beta1.KafkaClusterSpec{
				Brokers: []v1beta1.Broker{{Id: 0}, {Id: 11}, {Id: 102}},
				ListenersConfig: v1beta1.ListenersConfig{
					ExternalListeners: []v1beta1.ExternalListenerConfig{
						{
							CommonListenerSpec:   v1beta1.CommonListenerSpec{Name: "test-external1"},
							ExternalStartingPort: 8080,
						},
						{
							CommonListenerSpec:   v1beta1.CommonListenerSpec{Name: "test-external2"},
							ExternalStartingPort: 8070,
						},
					},
				},
			},
			expected: append(field.ErrorList{},
				field.Invalid(field.NewPath("spec").Child("listenersConfig").Child("externalListeners").Index(0).Child("externalStartingPort"), int32(8080),
					invalidExternalListenerStartingPortErrMsg+": "+fmt.Sprintf("ExternalListener '%s' would generate external access port numbers ("+
						"externalStartingPort + Broker ID) that collide with either the envoy admin port ('%d'), the envoy health-check port ('%d'), "+
						"or the anyCastPort ('%d') for brokers %v",
						"test-external1", int32(8081), int32(8080), int32(29092), []int32{0})),
				field.Invalid(field.NewPath("spec").Child("listenersConfig").Child("externalListeners").Index(1).Child("externalStartingPort"), int32(8070),
					invalidExternalListenerStartingPortErrMsg+": "+fmt.Sprintf("ExternalListener '%s' would generate external access port numbers ("+
						"externalStartingPort + Broker ID) that collide with either the envoy admin port ('%d'), the envoy health-check port ('%d'), "+
						"or the anyCastPort ('%d') for brokers %v",
						"test-external2", int32(8081), int32(8080), int32(29092), []int32{11})),
			),
		},
		{
			testName: "valid config: starting ports that are not added to the broker IDs",
			kafkaClusterSpec: v1beta1.KafkaClusterSpec{
				Brokers: []v1beta1.Broker{{Id: 0}, {Id: 1}, {Id: 2}},
				ListenersConfig: v1beta1.ListenersConfig{
					ExternalListeners: []v1beta1.ExternalListenerConfig{
						{
							CommonListenerSpec:   v1beta1.CommonListenerSpec{Name: "node-ports-chosen-by-kubernetes"},
							AccessMethod:         corev1.ServiceTypeNodePort,
							ExternalStartingPort: 0,
						},
						{
							CommonListenerSpec:   v1beta1.CommonListenerSpec{Name: "envoy-with-tls"},
							AccessMethod:         corev1.ServiceTypeLoadBalancer,
							ExternalStartingPort: -1,
						},
						{
							CommonListenerSpec:   v1beta1.CommonListenerSpec{Name: "contour-with-tls"},
							AccessMethod:         corev1.ServiceTypeClusterIP,
							ExternalStartingPort: -1,
						},
					},
				},
			},
			expected: nil,
		},
		{
			testName: "only the anyCastPort of a listener that Envoy serves can collide with the port of a broker",
			kafkaClusterSpec: v1beta1.KafkaClusterSpec{
				Brokers: []v1beta1.Broker{{Id: 0}, {Id: 1}},
				ListenersConfig: v1beta1.ListenersConfig{
					ExternalListeners: []v1beta1.ExternalListenerConfig{
						{
							CommonListenerSpec:   v1beta1.CommonListenerSpec{Name: "collides"},
							ExternalStartingPort: 9097,
							AnyCastPort:          util.Int32Pointer(9098),
						},
						{
							CommonListenerSpec:   v1beta1.CommonListenerSpec{Name: "node-port"},
							AccessMethod:         corev1.ServiceTypeNodePort,
							ExternalStartingPort: 30000,
							AnyCastPort:          util.Int32Pointer(30001),
						},
						{
							CommonListenerSpec:          v1beta1.CommonListenerSpec{Name: "ignored-setting"},
							ExternalStartingPort:        19090,
							IngressControllerTargetPort: util.Int32Pointer(19091),
						},
					},
				},
			},
			expected: field.ErrorList{
				field.Invalid(field.NewPath("spec").Child("listenersConfig").Child("externalListeners").Index(0).Child("externalStartingPort"), int32(9097),
					invalidExternalListenerStartingPortErrMsg+": ExternalListener 'collides' would generate external access port numbers ("+
						"externalStartingPort + Broker ID) that collide with either the envoy admin port ('8081'), the envoy health-check port ('8080'), "+
						"or the anyCastPort ('9098') for brokers [1]"),
			},
		},
		{
			testName: "invalid config: 0 without NodePort, and -1 with NodePort",
			kafkaClusterSpec: v1beta1.KafkaClusterSpec{
				Brokers: []v1beta1.Broker{{Id: 0}, {Id: 1}, {Id: 2}},
				ListenersConfig: v1beta1.ListenersConfig{
					ExternalListeners: []v1beta1.ExternalListenerConfig{
						{
							CommonListenerSpec:   v1beta1.CommonListenerSpec{Name: "test-external1"},
							ExternalStartingPort: 0,
						},
						{
							CommonListenerSpec:   v1beta1.CommonListenerSpec{Name: "test-external2"},
							AccessMethod:         corev1.ServiceTypeNodePort,
							ExternalStartingPort: -1,
						},
					},
				},
			},
			expected: append(field.ErrorList{},
				field.Invalid(field.NewPath("spec").Child("listenersConfig").Child("externalListeners").Index(0).Child("externalStartingPort"), int32(0),
					invalidExternalListenerStartingPortErrMsg+": "+fmt.Sprintf("ExternalListener '%s' would generate external access port numbers (externalStartingPort + Broker ID) that are out of range (not between 1 and 65535) for brokers %v",
						"test-external1", []int32{0})),
				field.Invalid(field.NewPath("spec").Child("listenersConfig").Child("externalListeners").Index(1).Child("externalStartingPort"), int32(-1),
					invalidExternalListenerStartingPortErrMsg+": "+fmt.Sprintf("ExternalListener '%s' would generate external access port numbers (externalStartingPort + Broker ID) that are out of range (not between 1 and 65535) for brokers %v",
						"test-external2", []int32{0, 1})),
			),
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.testName, func(t *testing.T) {
			got := checkExternalListenerStartingPort(&testCase.kafkaClusterSpec)
			require.Equal(t, testCase.expected, got)
		})
	}
}

func TestCheckTargetPortsCollisionForEnvoy(t *testing.T) {
	testCases := []struct {
		testName         string
		kafkaClusterSpec v1beta1.KafkaClusterSpec
		expected         field.ErrorList
	}{
		{
			testName: "valid config: envoy admin port, envoy health-check port, and anyCastPort are not defined",
			kafkaClusterSpec: v1beta1.KafkaClusterSpec{
				ListenersConfig: v1beta1.ListenersConfig{
					ExternalListeners: []v1beta1.ExternalListenerConfig{
						{
							CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "test-external1"},
						},
						{
							CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "test-external2"},
						},
					},
				},
			},
			expected: nil,
		},
		{
			testName: "valid config: external listeners use non-LoadBalancer access method",
			kafkaClusterSpec: v1beta1.KafkaClusterSpec{
				ListenersConfig: v1beta1.ListenersConfig{
					ExternalListeners: []v1beta1.ExternalListenerConfig{
						{
							AccessMethod:       corev1.ServiceTypeNodePort,
							CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "test-external1"},
							// The admin port of Envoy: a collision with LoadBalancer, but Envoy does not serve NodePort.
							AnyCastPort: util.Int32Pointer(8081),
						},
						{
							AccessMethod:       corev1.ServiceTypeNodePort,
							CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "test-external2"},
						},
					},
				},
			},
			expected: nil,
		},
		{
			testName: "the ports of the Envoy of the listener count, not the global ones that it overrides",
			kafkaClusterSpec: v1beta1.KafkaClusterSpec{
				ListenersConfig: v1beta1.ListenersConfig{
					ExternalListeners: []v1beta1.ExternalListenerConfig{
						{
							CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "valid"},
							AnyCastPort:        util.Int32Pointer(8080),
							Config: &v1beta1.Config{IngressConfig: map[string]v1beta1.IngressConfig{
								"az1": {EnvoyConfig: &v1beta1.EnvoyConfig{HealthCheckPort: util.Int32Pointer(8090)}},
							}},
						},
						{
							CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "collides"},
							AnyCastPort:        util.Int32Pointer(9097),
							Config: &v1beta1.Config{IngressConfig: map[string]v1beta1.IngressConfig{
								"az1": {EnvoyConfig: &v1beta1.EnvoyConfig{}},
								"az2": {EnvoyConfig: &v1beta1.EnvoyConfig{AdminPort: util.Int32Pointer(9097)}},
							}},
						},
					},
				},
			},
			expected: field.ErrorList{
				field.Invalid(field.NewPath("spec").Child("listenersConfig").Child("externalListeners").Index(1).Child("anyCastPort"), int32(9097),
					invalidContainerPortForIngressControllerErrMsg+": ExternalListener 'collides' uses an anyCastPort that collides with the envoy's admin port"),
			},
		},
		{
			testName: "invalid config: user-specified envoy admin port collides with default envoy health-check port",
			kafkaClusterSpec: v1beta1.KafkaClusterSpec{
				EnvoyConfig: v1beta1.EnvoyConfig{
					AdminPort: util.Int32Pointer(8080),
				},
			},
			expected: append(field.ErrorList{},
				field.Invalid(field.NewPath("spec").Child("envoyConfig").Child("adminPort"), int32(8080),
					invalidContainerPortForIngressControllerErrMsg+": The envoy configuration uses an admin port number that collides with the health-check port number"),
			),
		},
		{
			testName: "invalid config: default envoy admin port collides with user-specified envoy health-check port",
			kafkaClusterSpec: v1beta1.KafkaClusterSpec{
				EnvoyConfig: v1beta1.EnvoyConfig{
					HealthCheckPort: util.Int32Pointer(8081),
				},
			},
			expected: append(field.ErrorList{},
				field.Invalid(field.NewPath("spec").Child("envoyConfig").Child("adminPort"), int32(8081),
					invalidContainerPortForIngressControllerErrMsg+": The envoy configuration uses an admin port number that collides with the health-check port number"),
			),
		},
		{
			testName: "invalid config: user-specified anyCastPort collided with user-specified envoy admin port and default health-check port",
			kafkaClusterSpec: v1beta1.KafkaClusterSpec{
				EnvoyConfig: v1beta1.EnvoyConfig{
					AdminPort: util.Int32Pointer(29000),
				},
				ListenersConfig: v1beta1.ListenersConfig{
					ExternalListeners: []v1beta1.ExternalListenerConfig{
						{
							CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "test-external1"},
							AnyCastPort:        util.Int32Pointer(29000),
						},
						{
							CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "test-external2"},
							AnyCastPort:        util.Int32Pointer(8080),
						},
					},
				},
			},
			expected: append(field.ErrorList{},
				field.Invalid(field.NewPath("spec").Child("listenersConfig").Child("externalListeners").Index(0).Child("anyCastPort"), int32(29000),
					invalidContainerPortForIngressControllerErrMsg+": ExternalListener 'test-external1' uses an anyCastPort that collides with the envoy's admin port"),
				field.Invalid(field.NewPath("spec").Child("listenersConfig").Child("externalListeners").Index(1).Child("anyCastPort"), int32(8080),
					invalidContainerPortForIngressControllerErrMsg+": ExternalListener 'test-external2' uses an anyCastPort that collides with the envoy's health-check"+
						" port"),
			),
		},
		{
			testName: "invalid config: user-specified anyCastPort collided with default envoy admin port and user-specified health-check port",
			kafkaClusterSpec: v1beta1.KafkaClusterSpec{
				EnvoyConfig: v1beta1.EnvoyConfig{
					HealthCheckPort: util.Int32Pointer(19090),
				},
				ListenersConfig: v1beta1.ListenersConfig{
					ExternalListeners: []v1beta1.ExternalListenerConfig{
						{
							CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "test-external1"},
							AnyCastPort:        util.Int32Pointer(19090),
						},
						{
							CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "test-external2"},
							AnyCastPort:        util.Int32Pointer(8081),
						},
					},
				},
			},
			expected: append(field.ErrorList{},
				field.Invalid(field.NewPath("spec").Child("listenersConfig").Child("externalListeners").Index(0).Child("anyCastPort"), int32(19090),
					invalidContainerPortForIngressControllerErrMsg+": ExternalListener 'test-external1' uses an anyCastPort that collides with the envoy's health-check port"),
				field.Invalid(field.NewPath("spec").Child("listenersConfig").Child("externalListeners").Index(1).Child("anyCastPort"), int32(8081),
					invalidContainerPortForIngressControllerErrMsg+": ExternalListener 'test-external2' uses an anyCastPort that collides with the envoy's admin port"),
			),
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.testName, func(t *testing.T) {
			before := testCase.kafkaClusterSpec.DeepCopy()
			got := checkTargetPortsCollisionForEnvoy(&testCase.kafkaClusterSpec)
			require.Equal(t, testCase.expected, got)
			require.Equal(t, before, &testCase.kafkaClusterSpec, "the check must not change the cluster")
		})
	}
}

func TestValidateRejectsRemovingAllBrokers(t *testing.T) {
	t.Parallel()

	cluster := func(brokers int, deleting bool) *v1beta1.KafkaCluster {
		c := &v1beta1.KafkaCluster{}
		c.Spec.Brokers = make([]v1beta1.Broker, brokers)
		if deleting {
			c.DeletionTimestamp = &metav1.Time{Time: time.Now()}
		}
		return c
	}
	validator := KafkaClusterValidator{Log: logr.Discard()}

	_, err := validator.ValidateCreate(context.Background(), cluster(0, false))
	require.ErrorContains(t, err, "spec.brokers")
	_, err = validator.ValidateCreate(context.Background(), cluster(1, false))
	require.NoError(t, err)

	testCases := []struct {
		name     string
		old, new *v1beta1.KafkaCluster
		rejected bool
	}{
		{name: "removing all brokers", old: cluster(3, false), new: cluster(0, false), rejected: true},
		{name: "adding a broker to an empty cluster", old: cluster(0, false), new: cluster(1, false)},
		// The operator removes its finalizers with a normal update, so these must pass to allow deletion.
		{name: "update of an empty cluster", old: cluster(0, false), new: cluster(0, false)},
		{name: "update of a cluster that is being deleted", old: cluster(3, true), new: cluster(0, true)},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := validator.ValidateUpdate(context.Background(), tc.old, tc.new)
			if tc.rejected {
				require.ErrorContains(t, err, "spec.brokers")
				return
			}
			require.NoError(t, err)
		})
	}
}
