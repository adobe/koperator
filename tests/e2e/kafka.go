// Copyright © 2023 Cisco Systems, Inc. and/or its affiliates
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

package e2e

import (
	"context"
	"time"

	"github.com/gruntwork-io/terratest/modules/k8s/v2"
	ginkgo "github.com/onsi/ginkgo/v2"
	gomega "github.com/onsi/gomega"
)

// requireDeleteKafkaTopic deletes kafkaTopic resource.
func requireDeleteKafkaTopic(kubectlOptions k8s.KubectlOptions, topicName string) {
	ginkgo.It("Deleting KafkaTopic CR", func() {
		err := deleteK8sResource(kubectlOptions, defaultDeletionTimeout, kafkaTopicKind, "", topicName)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	})
}

// requireDeployingKafkaTopic deploys a kafkaTopic resource from a template
func requireDeployingKafkaTopic(kubectlOptions k8s.KubectlOptions, topicName string) {
	ginkgo.It("Deploying KafkaTopic CR", func() {
		err := applyK8sResourceFromTemplate(kubectlOptions,
			kafkaTopicTemplate,
			map[string]interface{}{
				nameField:      topicName,
				"TopicName":    topicName,
				namespaceField: kubectlOptions.Namespace,
			},
		)
		gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

		err = waitK8sResourceCondition(kubectlOptions, kafkaTopicKind,
			"jsonpath={.status.state}=created", defaultTopicCreationWaitTime, "", topicName)

		gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
	})
}

// requireDeleteKafkaUser deletes a kafkaUser resource by name
func requireDeleteKafkaUser(kubectlOptions k8s.KubectlOptions, userName string) {
	ginkgo.It("Deleting KafkaUser CR", func() {
		err := deleteK8sResource(kubectlOptions, defaultDeletionTimeout, kafkaUserKind, "", userName)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	})
}

// requireDeployingKafkaUser creates a KafkaUser resource from a template
func requireDeployingKafkaUser(kubectlOptions k8s.KubectlOptions, userName string, tlsSecretName string) {
	ginkgo.It("Deploying KafkaUser CR", func() {
		templateParameters := map[string]interface{}{
			nameField:      userName,
			namespaceField: kubectlOptions.Namespace,
			"ClusterName":  kafkaClusterName,
		}
		if tlsSecretName != "" {
			templateParameters["TLSSecretName"] = tlsSecretName
		}

		err := applyK8sResourceFromTemplate(kubectlOptions,
			kafkaUserTemplate,
			templateParameters,
		)
		gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

		gomega.Eventually(context.Background(), func() bool {
			return isExistingK8SResource(kubectlOptions, "Secret", tlsSecretName)
		}, defaultUserCreationWaitTime, 3*time.Second).Should(gomega.Equal(true))
	})
}
