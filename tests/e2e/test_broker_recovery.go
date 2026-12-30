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

//go:build e2e

package e2e

import (
	"time"

	"github.com/gruntwork-io/terratest/modules/k8s/v2"
	ginkgo "github.com/onsi/ginkgo/v2"
	gomega "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

func testBrokerRecovery(brokerID string) {
	ginkgo.It("recreates a broker after its Kafka process crashes", func(ctx ginkgo.SpecContext) {
		options, err := kubectlOptionsForCurrentContext()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		options.Namespace = koperatorLocalHelmDescriptor.Namespace
		listOptions := metav1.ListOptions{
			LabelSelector: kafkaLabelSelectorBrokers + "," + kafkaCRLabelKey + "=" + kafkaClusterName + "," + v1beta1.BrokerIdLabelKey + "=" + brokerID,
		}
		pods, err := k8s.ListPodsContextE(ginkgo.GinkgoT(), ctx, &options, listOptions)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(pods).To(gomega.HaveLen(1))
		broker := pods[0]

		ginkgo.By("killing the Kafka process without deleting the Pod or changing the KafkaCluster")
		output, err := k8s.RunKubectlAndGetOutputContextE(ginkgo.GinkgoT(), ctx, &options,
			"exec", broker.Name, "-c", kafkaContainerName, "--", "sh", "-c", `kill -KILL "$(pidof java)"`)
		gomega.Expect(err).NotTo(gomega.HaveOccurred(), "%s", output)

		ginkgo.By("waiting for the operator to replace the failed Pod promptly")
		gomega.Eventually(ctx, func(g gomega.Gomega) {
			pods, err := k8s.ListPodsContextE(ginkgo.GinkgoT(), ctx, &options, listOptions)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(pods).To(gomega.HaveLen(1))
			g.Expect(pods[0].UID).NotTo(gomega.Equal(broker.UID), "original Pod %s is %s", broker.Name, pods[0].Status.Phase)
		}, defaultDeletionTimeout, 2*time.Second).Should(gomega.Succeed())

		// ZooKeeper keeps the registration of the crashed broker until its session expires, 18 seconds by default. A new
		// broker that starts before that exits, and the operator replaces its Pod again. So wait with the selector, not for
		// one Pod.
		ginkgo.By("waiting for the new broker to become Ready")
		gomega.Expect(waitK8sResourceCondition(options, podsResource, "condition=Ready", defaultPodReadinessWaitTime, listOptions.LabelSelector, "")).To(gomega.Succeed())
	})
}
