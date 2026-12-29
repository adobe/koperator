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

package k8sutil

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

// Clients and Cruise Control connect to these addresses, and brokers advertise them.
func TestCreateInternalListenerStatuses(t *testing.T) {
	t.Parallel()
	// Broker 0 is only a broker, 1 is only a controller, 2 is both.
	roles := [][]string{{v1beta1.BrokerNodeProcessRole}, {v1beta1.ControllerNodeProcessRole},
		{v1beta1.BrokerNodeProcessRole, v1beta1.ControllerNodeProcessRole}}
	const (
		service           = "c-all-broker.ns.svc.cluster.local"
		headless          = "c-headless.ns.svc.cluster.local"
		controllerService = "c-controller-headless.ns.svc.cluster.local"
	)
	for _, tc := range []struct {
		name                    string
		kRaft, headless         bool
		hostnameOf              string // external listener that gives the names of the brokers
		wantBroker, wantControl []string
		wantBrokerName          string
	}{
		{
			name: "zookeeper", wantBrokerName: "any-broker",
			wantBroker:  []string{service + ":29092", "c-0.ns.svc.cluster.local:29092", "c-1.ns.svc.cluster.local:29092", "c-2.ns.svc.cluster.local:29092"},
			wantControl: []string{service + ":29093", "c-0.ns.svc.cluster.local:29093", "c-1.ns.svc.cluster.local:29093", "c-2.ns.svc.cluster.local:29093"},
		},
		{
			name: "zookeeper headless", headless: true, wantBrokerName: "headless",
			wantBroker:  []string{headless + ":29092", "c-0." + headless + ":29092", "c-1." + headless + ":29092", "c-2." + headless + ":29092"},
			wantControl: []string{headless + ":29093", "c-0." + headless + ":29093", "c-1." + headless + ":29093", "c-2." + headless + ":29093"},
		},
		{
			name: "KRaft", kRaft: true, wantBrokerName: "any-broker",
			wantBroker:  []string{service + ":29092", "c-0.ns.svc.cluster.local:29092", "c-2.ns.svc.cluster.local:29092"},
			wantControl: []string{service + ":29093", "c-1.ns.svc.cluster.local:29093", "c-2.ns.svc.cluster.local:29093"},
		},
		{
			name: "KRaft headless", kRaft: true, headless: true, wantBrokerName: "headless",
			wantBroker:  []string{headless + ":29092", "c-0." + headless + ":29092", "c-2." + headless + ":29092"},
			wantControl: []string{controllerService + ":29093", "c-1." + controllerService + ":29093", "c-2." + controllerService + ":29093"},
		},
		{
			name: "names of an external listener", kRaft: true, hostnameOf: "external", wantBrokerName: "any-broker",
			wantBroker:  []string{service + ":29092", "zero.example.com:30000", "two.example.com:30002"},
			wantControl: []string{service + ":29093", "c-1.ns.svc.cluster.local:29093", "c-2.ns.svc.cluster.local:29093"},
		},
		{
			name: "names of an unknown external listener", kRaft: true, hostnameOf: "unknown", wantBrokerName: "any-broker",
			wantBroker:  []string{service + ":29092", "c-0.ns.svc.cluster.local:29092", "c-2.ns.svc.cluster.local:29092"},
			wantControl: []string{service + ":29093", "c-1.ns.svc.cluster.local:29093", "c-2.ns.svc.cluster.local:29093"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cluster := &v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns"},
				Spec: v1beta1.KafkaClusterSpec{KRaftMode: tc.kRaft, HeadlessServiceEnabled: tc.headless,
					ListenersConfig: v1beta1.ListenersConfig{InternalListeners: []v1beta1.InternalListenerConfig{
						{
							CommonListenerSpec:          v1beta1.CommonListenerSpec{Name: "broker", ContainerPort: 29092, UsedForInnerBrokerCommunication: true},
							ExternalListenerForHostname: tc.hostnameOf,
							InternalStartingPort:        30000,
						},
						{
							CommonListenerSpec:             v1beta1.CommonListenerSpec{Name: "controller", ContainerPort: 29093},
							UsedForControllerCommunication: true,
							ExternalListenerForHostname:    tc.hostnameOf, // no use without InternalStartingPort
						},
					}},
				},
			}
			for id, role := range roles {
				cluster.Spec.Brokers = append(cluster.Spec.Brokers, v1beta1.Broker{Id: int32(id), BrokerConfig: &v1beta1.BrokerConfig{Roles: role}})
			}
			external := map[string]v1beta1.ListenerStatusList{"external": {
				{Name: "broker-0", Address: "zero.example.com:9094"},
				{Name: "broker-1", Address: "one.example.com:9094"},
				{Name: "broker-2", Address: "two.example.com:9094"},
			}}

			brokers, controllers, err := CreateInternalListenerStatuses(cluster, external)
			require.NoError(t, err)
			require.Len(t, brokers, 1)
			require.Len(t, controllers, 1)
			require.Equal(t, tc.wantBrokerName, brokers["broker"][0].Name)
			addresses := func(statuses v1beta1.ListenerStatusList) (addresses []string) {
				for _, status := range statuses {
					addresses = append(addresses, status.Address)
				}
				return addresses
			}
			require.Equal(t, tc.wantBroker, addresses(brokers["broker"]))
			require.Equal(t, tc.wantControl, addresses(controllers["controller"]))
		})
	}
}
