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

func testBrokerLabelUpdate() {
	ginkgo.It("updates broker Pod labels in place without restarting the Pod", func(ctx ginkgo.SpecContext) {
		const (
			labelKey   = "e2e-label-update"
			labelValue = "applied"
		)

		options, err := kubectlOptionsForCurrentContext()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		options.Namespace = koperatorLocalHelmDescriptor.Namespace

		listOptions := metav1.ListOptions{
			LabelSelector: kafkaLabelSelectorBrokers + "," + kafkaCRLabelKey + "=" + kafkaClusterName + "," + v1beta1.BrokerIdLabelKey + "=0",
		}
		pods, err := k8s.ListPodsContextE(ginkgo.GinkgoT(), ctx, &options, listOptions)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(pods).To(gomega.HaveLen(1))
		broker := pods[0]

		ginkgo.DeferCleanup(func() {
			_, cleanupErr := runKubectlSilent(options, "patch", kafkaKind, kafkaClusterName, "--type=merge",
				"-p", `{"spec":{"brokerConfigGroups":{"default":{"brokerLabels":null}}}}`)
			gomega.Expect(cleanupErr).NotTo(gomega.HaveOccurred())
		})

		ginkgo.By("adding a brokerLabel on the KafkaCluster default brokerConfigGroup")
		_, err = runKubectlSilent(options, "patch", kafkaKind, kafkaClusterName, "--type=merge",
			"-p", `{"spec":{"brokerConfigGroups":{"default":{"brokerLabels":{"`+labelKey+`":"`+labelValue+`"}}}}}`)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		ginkgo.By("waiting for the operator to update the broker Pod label without replacing the Pod")
		gomega.Eventually(ctx, func(g gomega.Gomega) {
			pods, err := k8s.ListPodsContextE(ginkgo.GinkgoT(), ctx, &options, listOptions)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(pods).To(gomega.HaveLen(1))
			g.Expect(pods[0].UID).To(gomega.Equal(broker.UID), "broker Pod %s was recreated instead of updated in place", broker.Name)
			g.Expect(pods[0].Labels).To(gomega.HaveKeyWithValue(labelKey, labelValue))
		}, defaultDeletionTimeout, 2*time.Second).Should(gomega.Succeed())
	})
}
