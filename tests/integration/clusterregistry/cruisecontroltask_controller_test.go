// Copyright © 2020 Cisco Systems, Inc. and/or its affiliates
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

package clusterregistry

import (
	"fmt"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

var _ = Describe("CruiseControllerTaskController", func() {
	var (
		count            uint64 = 0
		namespace        string
		namespaceObj     *corev1.Namespace
		kafkaClusterName string
		kafkaCluster     *v1beta1.KafkaCluster
	)

	BeforeEach(func() {
		atomic.AddUint64(&count, 1)

		namespace = fmt.Sprintf("kafka-cluster-%v", count)
		namespaceObj = &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
			},
		}

		kafkaClusterName = fmt.Sprintf("kafkacluster-%d", count)
		kafkaCluster = createMinimalKafkaClusterCR(kafkaClusterName, namespace)
	})

	JustBeforeEach(func() {
		By("creating namespace " + namespace)
		err := k8sClient.Create(ctx, namespaceObj)
		Expect(err).NotTo(HaveOccurred())
	})

	DescribeTable("Cruise Control task event routing", func(owned bool) {
		check := checkWatchChanges(cruiseControlTaskReconciler, kafkaCluster, owned)

		By("creating the KafkaCluster")
		check(func() error { return k8sClient.Create(ctx, kafkaCluster) })

		By("updating broker state in the KafkaCluster status")
		kafkaCluster.Status.BrokersState = map[string]v1beta1.BrokerState{
			"0": {GracefulActionState: v1beta1.GracefulActionState{
				CruiseControlState: v1beta1.GracefulUpscaleRequired,
			}},
		}
		check(func() error { return k8sClient.Status().Update(ctx, kafkaCluster) })

		By("deleting the KafkaCluster")
		check(func() error { return k8sClient.Delete(ctx, kafkaCluster) })
	},
		Entry("with OwnershipAnnotation is set", true),
		Entry("with OwnershipAnnotation not set", false),
	)
})
