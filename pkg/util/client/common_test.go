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

package client

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

func TestGenerateKafkaAddress(t *testing.T) {
	cluster := &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: v1beta1.KafkaClusterSpec{
			HeadlessServiceEnabled: true,
			ListenersConfig: v1beta1.ListenersConfig{
				InternalListeners: []v1beta1.InternalListenerConfig{
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{
							ContainerPort:                   80,
							UsedForInnerBrokerCommunication: true,
						},
					},
				},
			},
		},
	}

	generatedHeadless := GenerateKafkaAddress(cluster)
	expected := "test-headless.test.svc.cluster.local:80"
	if generatedHeadless != expected {
		t.Error("Expected kafka address:", expected, "Got:", generatedHeadless)
	}

	cluster.Spec.HeadlessServiceEnabled = false
	generatedAllBroker := GenerateKafkaAddress(cluster)
	expected = "test-all-broker.test.svc.cluster.local:80"
	if generatedAllBroker != expected {
		t.Error("Expected kafka address:", expected, "Got:", generatedAllBroker)
	}
}

// The operator connects to the listener for administration, or else to the one that the brokers use.
func TestListenerOfTheOperator(t *testing.T) {
	const ssl, plaintext = v1beta1.SecurityProtocolSSL, v1beta1.SecurityProtocolPlaintext
	listener := func(protocol v1beta1.SecurityProtocol, port int32, innerBroker, admin bool) v1beta1.CommonListenerSpec {
		return v1beta1.CommonListenerSpec{Type: protocol, ContainerPort: port,
			UsedForInnerBrokerCommunication: innerBroker, UsedForKafkaAdminCommunication: admin}
	}
	for name, tc := range map[string]struct {
		internal, external []v1beta1.CommonListenerSpec
		useSSL             bool
		port               int32
	}{
		"internal": {
			internal: []v1beta1.CommonListenerSpec{listener(plaintext, 1, false, false), listener(ssl, 2, true, false)},
			useSSL:   true, port: 2,
		},
		"SSL only for the clients": {
			internal: []v1beta1.CommonListenerSpec{listener(ssl, 1, false, false), listener(plaintext, 2, true, false)},
			external: []v1beta1.CommonListenerSpec{listener(ssl, 3, false, false)},
			port:     2,
		},
		"external": {
			internal: []v1beta1.CommonListenerSpec{listener(plaintext, 1, false, false)},
			external: []v1beta1.CommonListenerSpec{listener(plaintext, 2, false, false), listener(ssl, 3, true, false)},
			useSSL:   true, port: 3,
		},
		"internal for administration": {
			internal: []v1beta1.CommonListenerSpec{listener(plaintext, 1, false, true)},
			external: []v1beta1.CommonListenerSpec{listener(plaintext, 2, true, false)},
			port:     1,
		},
		"external for administration": {
			external: []v1beta1.CommonListenerSpec{listener(plaintext, 1, false, true), listener(plaintext, 2, true, false)},
			port:     1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := &v1beta1.KafkaCluster{}
			listeners := &cluster.Spec.ListenersConfig
			for _, spec := range tc.internal {
				listeners.InternalListeners = append(listeners.InternalListeners, v1beta1.InternalListenerConfig{CommonListenerSpec: spec})
			}
			for _, spec := range tc.external {
				listeners.ExternalListeners = append(listeners.ExternalListeners, v1beta1.ExternalListenerConfig{CommonListenerSpec: spec})
			}
			require.Equal(t, tc.useSSL, UseSSL(cluster))
			require.Equal(t, tc.port, getContainerPortForInnerCom(listeners.InternalListeners, listeners.ExternalListeners))
		})
	}
}
