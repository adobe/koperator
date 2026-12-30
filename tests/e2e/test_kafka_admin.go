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
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gruntwork-io/terratest/modules/core/v2/logger"
	"github.com/gruntwork-io/terratest/modules/k8s/v2"
	ginkgo "github.com/onsi/ginkgo/v2"
	gomega "github.com/onsi/gomega"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

const kafkaAdminBrokerID = "100"

func testKafkaAdmin() {
	ginkgo.It("Reconciles topic, user and broker configuration against Kafka", func(ctx ginkgo.SpecContext) {
		broker := newKafkaAdminBroker()
		options := broker.options
		const topic = "topic-test-admin"
		checkKafkaTopicAdmin(ctx, broker, topic)
		checkKafkaUserAdmin(ctx, broker, topic)
		checkKafkaBrokerAdmin(ctx, broker)

		ginkgo.By("Deleting the KafkaTopic and checking that Kafka removes it")
		gomega.Expect(deleteK8sResource(options, defaultDeletionTimeout, kafkaTopicKind, "", topic)).To(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			topics, err := broker.run(ctx, "topics", "--list")
			g.Expect(err).NotTo(gomega.HaveOccurred(), "%s", topics)
			g.Expect(strings.Fields(topics)).NotTo(gomega.ContainElement(topic))
		}, defaultDeletionTimeout, 2*time.Second).Should(gomega.Succeed())
	})
}

func checkKafkaTopicAdmin(ctx context.Context, broker kafkaAdminBroker, topic string) {
	ginkgo.By("Increasing the partition count and replacing the topic configuration")
	options := broker.options
	gomega.Expect(applyK8sResourceFromTemplate(options, kafkaTopicTemplate, map[string]interface{}{
		nameField: topic, "TopicName": topic, namespaceField: options.Namespace,
	})).To(gomega.Succeed())
	ginkgo.DeferCleanup(deleteK8sResourceNoErrNotFound, options, defaultDeletionTimeout, kafkaTopicKind, topic)
	gomega.Expect(waitK8sResourceCondition(options, kafkaTopicKind, "jsonpath={.status.state}=created", defaultTopicCreationWaitTime, "", topic)).To(gomega.Succeed())
	const patch = `{"spec":{"partitions":3,"config":{"retention.ms":"60000","cleanup.policy":null}}}`
	_, err := runKubectlSilent(options, "patch", kafkaTopicKind, topic, "--type=merge", "-p", patch)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Eventually(func(g gomega.Gomega) {
		details, err := broker.run(ctx, "topics", "--describe", "--topic", topic)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "%s", details)
		g.Expect(details).To(gomega.ContainSubstring("PartitionCount: 3\t"))
		g.Expect(details).To(gomega.ContainSubstring("retention.ms=60000"))
		g.Expect(details).NotTo(gomega.ContainSubstring("cleanup.policy="))
	}, defaultTopicCreationWaitTime, 2*time.Second).Should(gomega.Succeed())
}

func checkKafkaUserAdmin(ctx context.Context, broker kafkaAdminBroker, topic string) {
	ginkgo.By("Creating a KafkaUser and reading its access rules from Kafka")
	const reader = "test-kafka-admin-reader"
	manifest := fmt.Sprintf(`apiVersion: kafka.banzaicloud.io/v1alpha1
kind: KafkaUser
metadata:
  name: %s
spec:
  clusterRef:
    name: %s
  secretName: %s
  createCert: false
  topicGrants:
    - topicName: %s
      accessType: read
      patternType: literal
`, reader, kafkaClusterName, reader, topic)
	options := broker.options
	gomega.Expect(applyK8sResourceManifestFromString(options, manifest)).To(gomega.Succeed())
	ginkgo.DeferCleanup(deleteK8sResourceNoErrNotFound, options, defaultDeletionTimeout, kafkaUserKind, reader)
	gomega.Expect(waitK8sResourceCondition(options, kafkaUserKind, "jsonpath={.status.state}=created", defaultUserCreationWaitTime, "", reader)).To(gomega.Succeed())
	gomega.Eventually(func(g gomega.Gomega) {
		principal := "User:CN=" + reader
		topicACLs, err := broker.run(ctx, "acls", "--list", "--topic", topic, "--principal", principal)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "%s", topicACLs)
		for _, operation := range []string{"READ", "DESCRIBE", "DESCRIBE_CONFIGS"} {
			g.Expect(topicACLs).To(gomega.ContainSubstring("operation=" + operation + ", permissionType=ALLOW"))
		}
		groupACLs, err := broker.run(ctx, "acls", "--list", "--group", "*", "--principal", principal)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "%s", groupACLs)
		g.Expect(groupACLs).To(gomega.ContainSubstring("operation=READ, permissionType=ALLOW"))
	}, defaultUserCreationWaitTime, 2*time.Second).Should(gomega.Succeed())
}

func checkKafkaBrokerAdmin(ctx context.Context, broker kafkaAdminBroker) {
	const (
		initialClusterConfig = "max.connections=101\nmax.connection.creation.rate=150"
		initialBrokerConfig  = "max.connections=102\nmax.connection.creation.rate=151"
	)
	patch := func(clusterConfig, brokerConfig string) {
		body := fmt.Sprintf(`{"spec":{"clusterWideConfig":%q,"brokerConfigGroups":{"broker":{"config":%q}}}}`, clusterConfig, brokerConfig)
		_, err := runKubectlSilent(broker.options, "patch", kafkaKind, kafkaClusterName, "--type=merge", "-p", body)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	}
	readConfig := func(g gomega.Gomega, entity ...string) string {
		output, err := broker.run(ctx, "configs", append([]string{"--describe", "--entity-type", "brokers"}, entity...)...)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "%s", output)
		return output
	}
	ginkgo.By("Applying cluster-wide and per-broker overrides")
	patch(initialClusterConfig, initialBrokerConfig)
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(readConfig(g, "--entity-default")).To(gomega.ContainSubstring("max.connection.creation.rate=150"))
		g.Expect(readConfig(g, "--entity-name", kafkaAdminBrokerID)).To(gomega.ContainSubstring("max.connection.creation.rate=151"))
	}, time.Minute, 2*time.Second).Should(gomega.Succeed())

	ginkgo.By("Rejecting invalid per-broker configuration without changing Kafka")
	patch(initialClusterConfig, "max.connections=invalid")
	statePath := fmt.Sprintf(`jsonpath={.status.brokersState['%s'].perBrokerConfigurationState}`, kafkaAdminBrokerID)
	gomega.Eventually(func() (string, error) {
		return runKubectlSilent(broker.options, getAction, kafkaKind, kafkaClusterName, "-o", statePath)
	}, time.Minute, 2*time.Second).Should(gomega.Equal(string(v1beta1.PerBrokerConfigError)))
	gomega.Expect(readConfig(gomega.Default, "--entity-name", kafkaAdminBrokerID)).To(gomega.ContainSubstring("max.connections=102"))

	ginkgo.By("Replacing the configuration and removing the omitted overrides")
	patch("max.connections=103", "max.connections=104")
	gomega.Eventually(func(g gomega.Gomega) {
		cluster := readConfig(g, "--entity-default")
		g.Expect(cluster).To(gomega.ContainSubstring("max.connections=103"))
		g.Expect(cluster).NotTo(gomega.ContainSubstring("max.connection.creation.rate="))
		perBroker := readConfig(g, "--entity-name", kafkaAdminBrokerID)
		g.Expect(perBroker).To(gomega.ContainSubstring("max.connections=104"))
		g.Expect(perBroker).NotTo(gomega.ContainSubstring("max.connection.creation.rate="))
	}, time.Minute, 2*time.Second).Should(gomega.Succeed())
}

type kafkaAdminBroker struct {
	options k8s.KubectlOptions
	pod     string
}

func newKafkaAdminBroker() kafkaAdminBroker {
	options, err := kubectlOptionsForCurrentContext()
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	options.Namespace = koperatorLocalHelmDescriptor.Namespace
	selector := kafkaCRLabelKey + "=" + kafkaClusterName + "," + kafkaLabelSelectorBrokers + "," + v1beta1.BrokerIdLabelKey + "=" + kafkaAdminBrokerID
	pod, err := runKubectlSilent(options, getAction, podsResource, "-l", selector, "-o", "jsonpath={.items[0].metadata.name}")
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(pod).NotTo(gomega.BeEmpty())
	return kafkaAdminBroker{options: options, pod: pod}
}

func (b kafkaAdminBroker) run(ctx context.Context, command string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	b.options.Logger = logger.Discard // the tools print hundreds of lines
	// The tools inherit the broker's JVM options, including its bound JMX ports.
	return k8s.RunKubectlAndGetOutputContextE(ginkgo.GinkgoT(), ctx, &b.options, append([]string{
		"exec", b.pod, "-c", kafkaContainerName, "--", "env", "KAFKA_JVM_PERFORMANCE_OPTS=",
		"/opt/kafka/bin/kafka-" + command + ".sh", "--bootstrap-server", "localhost:29092",
	}, args...)...)
}
