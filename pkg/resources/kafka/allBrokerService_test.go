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
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/resources"
)

func TestAllBrokerServiceSelectsOnlyBrokers(t *testing.T) {
	testCases := []struct {
		testName string
		kRaft    bool
		roles    []string
		selected bool
	}{
		{testName: "ZooKeeper mode: broker", selected: true},
		{testName: "KRaft mode: broker", kRaft: true, roles: []string{"broker"}, selected: true},
		{testName: "KRaft mode: broker and controller", kRaft: true, roles: []string{"broker", "controller"}, selected: true},
		{testName: "KRaft mode: only controller", kRaft: true, roles: []string{"controller"}, selected: false},
	}
	for _, test := range testCases {
		t.Run(test.testName, func(t *testing.T) {
			r := Reconciler{Reconciler: resources.Reconciler{KafkaCluster: &v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka"},
				Spec:       v1beta1.KafkaClusterSpec{KRaftMode: test.kRaft},
			}}}
			podLabels := (&v1beta1.BrokerConfig{Roles: test.roles}).GetBrokerLabels("kafka", 0, test.kRaft)

			svc, ok := r.allBrokerService().(*corev1.Service)
			require.True(t, ok)
			require.Equal(t, test.selected, labels.SelectorFromSet(svc.Spec.Selector).Matches(labels.Set(podLabels)))
		})
	}
}
