// Copyright © 2019 Cisco Systems, Inc. and/or its affiliates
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

package kafkaclient

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/pki"
)

type waitingSecretClient struct {
	client.Client
}

func (waitingSecretClient) Get(ctx context.Context, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestNewFromClusterBoundsTLSSetup(t *testing.T) {
	for _, explicitSecret := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit-secret=%t", explicitSecret), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cluster := newMockCluster()
				cluster.Spec.ListenersConfig.InternalListeners[0].Type = v1beta1.SecurityProtocolSSL
				cluster.Spec.ListenersConfig.InternalListeners[0].UsedForInnerBrokerCommunication = true
				cluster.Spec.ListenersConfig.SSLSecrets.PKIBackend = v1beta1.PKIBackendCertManager
				if explicitSecret {
					cluster.Spec.ClientSSLCertSecret = &corev1.LocalObjectReference{Name: "client-cert"}
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				started := time.Now()
				_, _, err := NewFromCluster(ctx, waitingSecretClient{}, cluster)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Equal(t, time.Second, time.Since(started))

				// The provider passes a context without a deadline.
				started = time.Now()
				_, _, err = NewDefaultProvider().NewFromCluster(waitingSecretClient{}, cluster)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Equal(t, tlsSecretTimeout, time.Since(started))
			})
		})
	}
}

type mockClient struct {
	client.Client
}

func newMockCluster() *v1beta1.KafkaCluster {
	cluster := &v1beta1.KafkaCluster{}
	cluster.Name = "test"
	cluster.Namespace = "test"
	cluster.Spec = v1beta1.KafkaClusterSpec{}
	cluster.Spec.ListenersConfig = v1beta1.ListenersConfig{}
	cluster.Spec.ListenersConfig.InternalListeners = []v1beta1.InternalListenerConfig{{
		CommonListenerSpec: v1beta1.CommonListenerSpec{ContainerPort: 80},
	},
	}
	cluster.Spec.ListenersConfig.SSLSecrets = &v1beta1.SSLSecrets{
		PKIBackend: pki.MockBackend,
	}
	return cluster
}

func TestClusterConfig(t *testing.T) {
	cluster := newMockCluster()
	_, err := ClusterConfig(t.Context(), &mockClient{}, cluster)
	if err != nil {
		t.Error("Expected no error got:", err)
	}
}
