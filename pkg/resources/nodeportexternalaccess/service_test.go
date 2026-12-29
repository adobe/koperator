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

package nodeportexternalaccess

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

func TestServiceNodePort(t *testing.T) {
	r := New(nil, &v1beta1.KafkaCluster{ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka"}})
	for name, test := range map[string]struct {
		startingPort int32
		nodePorts    []int32
	}{
		"fixed ports":                   {startingPort: 30000, nodePorts: []int32{30000, 30001, 30002}},
		"ports that Kubernetes chooses": {startingPort: 0, nodePorts: []int32{0, 0, 0}},
	} {
		t.Run(name, func(t *testing.T) {
			listener := v1beta1.ExternalListenerConfig{
				CommonListenerSpec:   v1beta1.CommonListenerSpec{Name: "external", ContainerPort: 9094},
				ExternalStartingPort: test.startingPort,
				AccessMethod:         corev1.ServiceTypeNodePort,
			}
			for id, nodePort := range test.nodePorts {
				svc, ok := r.service(int32(id), &v1beta1.BrokerConfig{}, listener).(*corev1.Service)
				require.True(t, ok)
				require.Equal(t, nodePort, svc.Spec.Ports[0].NodePort)
			}
		})
	}
}
