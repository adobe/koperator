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

package contouringress

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	apiutil "github.com/banzaicloud/koperator/api/util"
	"github.com/banzaicloud/koperator/api/v1beta1"
)

func TestClusterServiceSelectsOnlyBrokers(t *testing.T) {
	listener := v1beta1.ExternalListenerConfig{
		CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "external", ContainerPort: 9094},
		AnyCastPort:        new(int32(29092)),
	}
	for name, test := range map[string]struct {
		kRaft    bool
		selector map[string]string
	}{
		"ZooKeeper mode": {kRaft: false, selector: apiutil.LabelsForKafka("kafka")},
		"KRaft mode":     {kRaft: true, selector: apiutil.LabelsForBroker("kafka")},
	} {
		t.Run(name, func(t *testing.T) {
			r := New(nil, &v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka"},
				Spec:       v1beta1.KafkaClusterSpec{KRaftMode: test.kRaft},
			})
			svc, ok := r.clusterService(logr.Discard(), listener, v1beta1.IngressConfig{}, "", "").(*corev1.Service)
			require.True(t, ok)
			require.Equal(t, test.selector, svc.Spec.Selector)
		})
	}
}

func TestServicesUseTheDefaultAnyCastPort(t *testing.T) {
	listener := v1beta1.ExternalListenerConfig{
		CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "external", ContainerPort: 9094},
	}
	r := New(nil, &v1beta1.KafkaCluster{ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka"}})
	for name, service := range map[string]func() runtime.Object{
		"cluster": func() runtime.Object {
			return r.clusterService(logr.Discard(), listener, v1beta1.IngressConfig{}, "", "")
		},
		"broker": func() runtime.Object { return r.brokerService(logr.Discard(), 0, listener) },
	} {
		t.Run(name, func(t *testing.T) {
			svc, ok := service().(*corev1.Service)
			require.True(t, ok)
			require.Equal(t, int32(29092), svc.Spec.Ports[0].Port)
		})
	}
}
