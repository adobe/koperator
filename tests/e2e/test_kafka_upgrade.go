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
	"fmt"
	"regexp"
	"strings"
	"time"

	ginkgo "github.com/onsi/ginkgo/v2"
	gomega "github.com/onsi/gomega"
)

// testKafkaUpgradeFromV39toV4 tests the upgrade of a KRaft cluster from Kafka 3.9 (KafkaUpgradeFromVersion) to the image
// of kraftManifest. The last step, kafka-features.sh, is not done by the operator.
//
// When Koperator no longer supports upgrades from Kafka 3.9, remove this file and its call, KafkaUpgradeFromVersion, the
// line that sets ClusterImage in the kraft scenario, and what docs/test.md and the user documentation (gh-pages branch)
// say about the upgrade. The scenario then creates its cluster on the image of the manifest.
func testKafkaUpgradeFromV39toV4() {
	ginkgo.When("Upgrading Kafka", func() {
		const topic = "topic-test-upgrade"
		options, err := kubectlOptionsForCurrentContext()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		options.Namespace = koperatorLocalHelmDescriptor.Namespace
		image := readKafkaClusterManifest(kraftManifest).Spec.ClusterImage

		requireDeployingKafkaTopic(options, topic)

		ginkgo.It("Upgrading the image keeps the records", func(ctx ginkgo.SpecContext) {
			output, err := newKafkaAdminBroker().run(ctx, "verifiable-producer", "--topic", topic, "--max-messages", "100")
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "%s", output)

			_, err = runKubectlSilent(options, "patch", kafkaKind, kafkaClusterName, "--type=merge",
				"-p", fmt.Sprintf(`{"spec":{"clusterImage":%q}}`, image))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			// The cluster can be ClusterRunning before and between the restarts, so wait for the new image first.
			gomega.Eventually(func() ([]string, error) {
				images, err := runKubectlSilent(options, getAction, podsResource,
					"-l", kafkaCRLabelKey+"="+kafkaClusterName+","+kafkaLabelSelectorAll,
					"-o", `jsonpath={.items[*].spec.containers[?(@.name=="kafka")].image}`)
				return strings.Fields(images), err
			}, kafkaClusterCreateTimeout, 5*time.Second).Should(gomega.And(gomega.HaveLen(6), gomega.HaveEach(image)))
			gomega.Expect(waitForKafkaClusterWithPodStatusCheck(options, kafkaClusterName, kafkaClusterResourceReadinessTimeout)).To(gomega.Succeed())

			output, err = newKafkaAdminBroker().run(ctx, "console-consumer", "--topic", topic, "--from-beginning",
				"--max-messages", "100", "--timeout-ms", "10000")
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "%s", output)
			gomega.Expect(output).To(gomega.ContainSubstring("Processed a total of 100 messages"))
		})

		requireDeleteKafkaTopic(options, topic)

		ginkgo.It("Finalizing the upgrade", func(ctx ginkgo.SpecContext) {
			broker := newKafkaAdminBroker()
			release := regexp.MustCompile(`:[\d.]+-(\d+\.\d+)`).FindStringSubmatch(image)
			gomega.Expect(release).To(gomega.HaveLen(2), "no Kafka version in the tag of %s", image)
			levels, err := broker.run(ctx, "features", "version-mapping", "--release-version", release[1])
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "%s", levels)
			upgrade := []string{"upgrade"}
			for _, level := range regexp.MustCompile(`(?m)^[a-z.]+=\d+`).FindAllString(levels, -1) {
				// Kafka cannot lower kraft.version again, and at version 1 a controller that loses its disk does not rejoin.
				if !strings.HasPrefix(level, "kraft.version=") {
					upgrade = append(upgrade, "--feature", level)
				}
			}
			output, err := broker.run(ctx, "features", upgrade...)
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "%s", output)
			features, err := broker.run(ctx, "features", "describe")
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "%s", features)
			gomega.Expect(features).To(gomega.MatchRegexp(`kraft\.version\s.*FinalizedVersionLevel: 0\s`))

			ginkgo.By("Reconciling the cluster-wide configuration with the min.insync.replicas that Kafka now sets")
			// The features are not part of the KafkaCluster, so only a change of its spec starts a reconcile. Kafka
			// rejects the whole update if the operator also tries to remove min.insync.replicas.
			_, err = runKubectlSilent(options, "patch", kafkaKind, kafkaClusterName, "--type=merge",
				"-p", `{"spec":{"clusterWideConfig":"max.connections=100"}}`)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Eventually(func(g gomega.Gomega) {
				config, err := broker.run(ctx, "configs", "--describe", "--entity-type", "brokers", "--entity-default")
				g.Expect(err).NotTo(gomega.HaveOccurred(), "%s", config)
				g.Expect(config).To(gomega.ContainSubstring("max.connections=100"))
				g.Expect(config).To(gomega.ContainSubstring("min.insync.replicas="))
			}, time.Minute, 2*time.Second).Should(gomega.Succeed())
			gomega.Expect(waitForKafkaClusterWithPodStatusCheck(options, kafkaClusterName, kafkaClusterResourceReadinessTimeout)).To(gomega.Succeed())
		})
	})
}
