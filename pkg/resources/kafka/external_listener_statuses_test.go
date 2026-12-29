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
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	contourutils "github.com/banzaicloud/koperator/pkg/util/contour"
	envoyutils "github.com/banzaicloud/koperator/pkg/util/envoy"
	kafkautils "github.com/banzaicloud/koperator/pkg/util/kafka"
)

// Brokers advertise these addresses to the clients outside of the Kubernetes cluster.
func TestCreateExternalListenerStatuses(t *testing.T) {
	t.Parallel()
	service := func(name string, ingress corev1.LoadBalancerIngress, ports ...corev1.ServicePort) *corev1.Service {
		return &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
			Spec:       corev1.ServiceSpec{Ports: ports},
			Status:     corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{ingress}}},
		}
	}
	metrics := corev1.ServicePort{Name: "metrics", Port: 1}
	allBrokers := corev1.ServicePort{Name: "tcp-all-broker", Port: 29092}
	envoy := fmt.Sprintf(envoyutils.EnvoyServiceName, "external", "kafka")
	envoyOf := func(ingressConfig string) string {
		return fmt.Sprintf(envoyutils.EnvoyServiceNameWithScope, "external", ingressConfig, "kafka")
	}
	brokerPod := func(brokerID string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "kafka-" + brokerID, Namespace: "ns", Labels: brokerTestLabels("kafka", brokerID)},
			Spec:       corev1.PodSpec{NodeName: "node"},
		}
	}
	settings := func(hostname string) v1beta1.IngressServiceSettings {
		return v1beta1.IngressServiceSettings{HostnameOverride: hostname}
	}

	for _, tc := range []struct {
		name          string
		listener      v1beta1.ExternalListenerConfig
		controller    string // Envoy if empty
		envoyConfig   v1beta1.EnvoyConfig
		services      []client.Object
		brokersState  map[string]v1beta1.BrokerState
		brokerConfigs [2]v1beta1.BrokerConfig
		want          []string // name=address
		wantErr       string
	}{
		{
			name:     "load balancer",
			listener: v1beta1.ExternalListenerConfig{ExternalStartingPort: 19090},
			services: []client.Object{service(envoy, corev1.LoadBalancerIngress{IP: "1.2.3.4"}, metrics, allBrokers)},
			want:     []string{"any-broker=1.2.3.4:29092", "broker-0=1.2.3.4:19090", "broker-1=1.2.3.4:19091"},
		},
		{
			name:     "load balancer without an address",
			listener: v1beta1.ExternalListenerConfig{ExternalStartingPort: 19090},
			services: []client.Object{service(envoy, corev1.LoadBalancerIngress{}, allBrokers)},
			wantErr:  "loadbalancer hostname and IP has not been created yet",
		},
		{
			name: "own hostname, so the address of the load balancer is not needed",
			listener: v1beta1.ExternalListenerConfig{ExternalStartingPort: 19090,
				IngressServiceSettings: settings("kafka.example.com")},
			services: []client.Object{service(envoy, corev1.LoadBalancerIngress{}, allBrokers)},
			want:     []string{"any-broker=kafka.example.com:29092", "broker-0=kafka.example.com:19090", "broker-1=kafka.example.com:19091"},
		},
		{
			name: "Envoy with TLS has one port and a hostname for each broker",
			listener: v1beta1.ExternalListenerConfig{ExternalStartingPort: -1,
				IngressServiceSettings: settings("kafka.example.com")},
			envoyConfig: v1beta1.EnvoyConfig{BrokerHostnameTemplate: "broker-%id.example.com"},
			services:    []client.Object{service(envoy, corev1.LoadBalancerIngress{}, allBrokers)},
			want:        []string{"any-broker=kafka.example.com:29092", "broker-0=broker-0.example.com:29092", "broker-1=broker-1.example.com:29092"},
		},
		{
			name: "Envoy with TLS needs the template of the hostnames",
			listener: v1beta1.ExternalListenerConfig{ExternalStartingPort: -1,
				IngressServiceSettings: settings("kafka.example.com")},
			services: []client.Object{service(envoy, corev1.LoadBalancerIngress{}, allBrokers)},
			wantErr:  "brokerHostnameTemplate is not set",
		},
		{
			name:     "service without the port for all brokers",
			listener: v1beta1.ExternalListenerConfig{ExternalStartingPort: 19090},
			services: []client.Object{service(envoy, corev1.LoadBalancerIngress{IP: "1.2.3.4"}, metrics)},
			wantErr:  "could not find port with name tcp-all-broker",
		},
		{
			name:          "controllers are not listed",
			listener:      v1beta1.ExternalListenerConfig{ExternalStartingPort: 19090},
			services:      []client.Object{service(envoy, corev1.LoadBalancerIngress{IP: "1.2.3.4"}, allBrokers)},
			brokerConfigs: [2]v1beta1.BrokerConfig{1: {Roles: []string{v1beta1.ControllerNodeProcessRole}}},
			want:          []string{"any-broker=1.2.3.4:29092", "broker-0=1.2.3.4:19090"},
		},
		{
			name: "one load balancer for each ingress config that is in use",
			listener: v1beta1.ExternalListenerConfig{ExternalStartingPort: 19090, Config: &v1beta1.Config{
				DefaultIngressConfig: "az1",
				IngressConfig: map[string]v1beta1.IngressConfig{
					"az1": {EnvoyConfig: &v1beta1.EnvoyConfig{}}, "az2": {EnvoyConfig: &v1beta1.EnvoyConfig{}}, "unused": {EnvoyConfig: &v1beta1.EnvoyConfig{}},
				}}},
			services: []client.Object{
				service(envoyOf("az1"), corev1.LoadBalancerIngress{IP: "1.1.1.1"}, allBrokers),
				service(envoyOf("az2"), corev1.LoadBalancerIngress{Hostname: "az2.example.com"}, allBrokers),
			},
			brokerConfigs: [2]v1beta1.BrokerConfig{1: {BrokerIngressMapping: []string{"az2"}}},
			want: []string{"any-broker-az1=1.1.1.1:29092", "any-broker-az2=az2.example.com:29092",
				"broker-0=1.1.1.1:19090", "broker-1=az2.example.com:19091"},
		},
		{
			name: "brokers that move to the other ingress config advertise its address first",
			listener: v1beta1.ExternalListenerConfig{ExternalStartingPort: 19090, Config: &v1beta1.Config{
				DefaultIngressConfig: "az1",
				IngressConfig: map[string]v1beta1.IngressConfig{
					"az1": {EnvoyConfig: &v1beta1.EnvoyConfig{}}, "az2": {EnvoyConfig: &v1beta1.EnvoyConfig{}},
				}}},
			services: []client.Object{
				service(envoyOf("az1"), corev1.LoadBalancerIngress{IP: "1.1.1.1"}, allBrokers),
				service(envoyOf("az2"), corev1.LoadBalancerIngress{IP: "2.2.2.2"}, allBrokers),
			},
			brokerConfigs: [2]v1beta1.BrokerConfig{{BrokerIngressMapping: []string{"az2"}}, {BrokerIngressMapping: []string{"az1"}}},
			brokersState: map[string]v1beta1.BrokerState{
				"0": {ExternalListenerConfigNames: v1beta1.ExternalListenerConfigNames{"az1"}},
				"1": {ExternalListenerConfigNames: v1beta1.ExternalListenerConfigNames{"az2"}},
			},
			want: []string{"any-broker-az1=1.1.1.1:29092", "any-broker-az2=2.2.2.2:29092",
				"broker-0=2.2.2.2:19090", "broker-0=1.1.1.1:19090", "broker-1=1.1.1.1:19091", "broker-1=2.2.2.2:19091"},
		},
		{
			name: "node ports: only one ingress config has its own hostname",
			listener: v1beta1.ExternalListenerConfig{ExternalStartingPort: 30000, AccessMethod: corev1.ServiceTypeNodePort,
				CommonListenerSpec: v1beta1.CommonListenerSpec{ContainerPort: 9094},
				Config: &v1beta1.Config{DefaultIngressConfig: "named", IngressConfig: map[string]v1beta1.IngressConfig{
					"named": {IngressServiceSettings: settings(".example.com"), EnvoyConfig: &v1beta1.EnvoyConfig{}},
					"plain": {EnvoyConfig: &v1beta1.EnvoyConfig{}},
				}}},
			brokerConfigs: [2]v1beta1.BrokerConfig{1: {BrokerIngressMapping: []string{"plain"}, NodePortExternalIP: map[string]string{"external": "5.6.7.8"}}},
			want:          []string{"broker-0=kafka-0-external.ns.example.com:30000", "broker-1=5.6.7.8:9094"},
		},
		{
			name: "node ports that Kubernetes assigned",
			listener: v1beta1.ExternalListenerConfig{AccessMethod: corev1.ServiceTypeNodePort,
				IngressServiceSettings: settings(".example.com")},
			services: []client.Object{
				service(fmt.Sprintf(kafkautils.NodePortServiceTemplate, "kafka", 0, "external"), corev1.LoadBalancerIngress{}, corev1.ServicePort{Name: "broker-0", NodePort: 31234}),
				service(fmt.Sprintf(kafkautils.NodePortServiceTemplate, "kafka", 1, "external"), corev1.LoadBalancerIngress{}, corev1.ServicePort{Name: "broker-1", NodePort: 32345}),
			},
			want: []string{"broker-0=kafka-0-external.ns.example.com:31234", "broker-1=kafka-1-external.ns.example.com:32345"},
		},
		{
			name: "addresses of the Kubernetes nodes",
			listener: v1beta1.ExternalListenerConfig{ExternalStartingPort: 30000, AccessMethod: corev1.ServiceTypeNodePort,
				CommonListenerSpec: v1beta1.CommonListenerSpec{ContainerPort: 9094}},
			services: []client.Object{brokerPod("0"), brokerPod("1"), &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "node"},
				Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
					{Type: corev1.NodeHostName, Address: "node"}, {Type: corev1.NodeInternalIP, Address: "10.0.0.1"}, {Type: corev1.NodeExternalIP, Address: "5.6.7.8"},
				}},
			}},
			brokerConfigs: [2]v1beta1.BrokerConfig{{NodePortNodeAddressType: corev1.NodeExternalIP}, {NodePortNodeAddressType: corev1.NodeInternalIP}},
			want:          []string{"broker-0=5.6.7.8:30000", "broker-1=10.0.0.1:30001"},
		},
		{
			name:       "Contour",
			controller: contourutils.IngressControllerName,
			listener: v1beta1.ExternalListenerConfig{ExternalStartingPort: -1, AccessMethod: corev1.ServiceTypeClusterIP,
				IngressServiceSettings: settings("kafka.example.com")},
			services: []client.Object{service(fmt.Sprintf(contourutils.ContourServiceName, "external", "kafka"), corev1.LoadBalancerIngress{}, allBrokers)},
			want:     []string{"any-broker=kafka.example.com:29092", "broker-0=broker-0.example.com:29092", "broker-1=broker-1.example.com:29092"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.listener.Name = "external"
			cluster := &v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "ns"},
				Spec: v1beta1.KafkaClusterSpec{
					IngressController:    tc.controller,
					EnvoyConfig:          tc.envoyConfig,
					ContourIngressConfig: v1beta1.ContourIngressConfig{BrokerFQDNTemplate: "broker-%id.example.com"},
					ListenersConfig:      v1beta1.ListenersConfig{ExternalListeners: []v1beta1.ExternalListenerConfig{tc.listener}},
					Brokers:              []v1beta1.Broker{{Id: 0, BrokerConfig: &tc.brokerConfigs[0]}, {Id: 1, BrokerConfig: &tc.brokerConfigs[1]}},
				},
				Status: v1beta1.KafkaClusterStatus{BrokersState: tc.brokersState},
			}
			c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithObjects(tc.services...).Build()

			r := New(c, c, cluster, kafkaclient.NewMockProvider())
			// The ingress configs come from a map, so one call checks only one, random, order of them.
			for range 20 {
				statuses, err := r.createExternalListenerStatuses(logr.Discard())
				if tc.wantErr != "" {
					require.ErrorContains(t, err, tc.wantErr)
					return
				}
				require.NoError(t, err)
				var got []string
				for _, status := range statuses["external"] {
					got = append(got, status.Name+"="+status.Address)
				}
				require.Equal(t, tc.want, got)
			}
		})
	}
}
