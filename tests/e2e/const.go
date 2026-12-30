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
	"time"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

// Versions.
type Version = string

const (

	// LocalVersion means using the files in the local repository snapshot.
	LocalVersion Version = "local"

	kubectlArgGoTemplateName                              = `-o=go-template='{{range .items}}{{.metadata.name}}{{"\n"}}{{end}}'`
	kubectlArgGoTemplateKindNameNamespace                 = `-o=go-template='{{range .items}}{{.kind}}{{"/"}}{{.metadata.name}}{{if .metadata.namespace}}{{"."}}{{.metadata.namespace}}{{end}}{{"\n"}}{{end}}'`
	kubectlArgGoTemplateInternalListenersName             = `-o=go-template='{{range $key,$value := .status.listenerStatuses.internalListeners}}{{$key}}{{"\n"}}{{end}}`
	kubectlArgGoTemplateInternalListenerAddressesTemplate = `-o=go-template='{{range .status.listenerStatuses.internalListeners.%s}}{{.address}}{{"\n"}}{{end}}`
	kubectlArgGoTemplateExternalListenersName             = `-o=go-template='{{range $key,$value := .status.listenerStatuses.externalListeners}}{{$key}}{{"\n"}}{{end}}`
	kubectlArgGoTemplateExternalListenerAddressesTemplate = `-o=go-template='{{range .status.listenerStatuses.externalListeners.%s}}{{.address}}{{"\n"}}{{end}}`

	crdKind               = "customresourcedefinitions.apiextensions.k8s.io"
	kafkaKind             = "kafkaclusters.kafka.banzaicloud.io"
	kafkaTopicKind        = "kafkatopics.kafka.banzaicloud.io"
	kafkaUserKind         = "kafkausers.kafka.banzaicloud.io"
	kafkaClusterName      = "kafka"
	kafkaContainerName    = "kafka"
	kafkaNamespace        = "kafka"
	kafkaUserName         = "test-user"
	kafkaCRLabelKey       = v1beta1.KafkaCRLabelKey
	testExternalTopicName = "topic-test-external"
	testInternalTopicName = "topic-test-internal"

	defaultTLSSecretName       = "kafka-ca-certificate"
	kclName                    = "kcl"
	zookeeperKind              = "zookeeperclusters.zookeeper.pravega.io"
	zookeeperClusterName       = "zookeeper-server"
	managedByHelmLabelTemplate = "app.kubernetes.io/managed-by=Helm,app.kubernetes.io/instance=%s"

	cruiseControlPodReadinessTimeout       = 300 * time.Second // Increased for kind environments
	kafkaClusterResourceReadinessTimeout   = 300 * time.Second // Increased for kind environments
	defaultDeletionTimeout                 = 60 * time.Second  // Increased for kind environments
	splitRoleKRaftClusterDeletionTimeout   = 240 * time.Second
	defaultPodReadinessWaitTime            = 180 * time.Second // Increased for kind environments
	waitResourceConditionRetryInterval     = 2 * time.Second   // Retry interval when kubectl wait races with rolling updates
	waitResourceConditionMaxAttemptTimeout = 30 * time.Second  // Per-attempt kubectl wait --timeout cap so a single attempt cannot consume the whole budget; the loop re-resolves the selector and retries until the overall deadline
	defaultTopicCreationWaitTime           = 60 * time.Second  // Increased for kind environments
	defaultUserCreationWaitTime            = 60 * time.Second  // Increased for kind environments
	kafkaClusterCreateTimeout              = 1800 * time.Second
	kafkaClusterResourceCleanupTimeout     = 600 * time.Second
	kclPodRunningTimeout                   = 180 * time.Second // Time kubectl run waits for the one-shot kcl pod to start (image pull included)
	kclConsumeTimeout                      = 60 * time.Second  // kcl consume --timeout: bounds the wait for a record so a missing message fails the assertion instead of hanging
	kclProduceTimeout                      = 60 * time.Second  // kcl produce --delivery-timeout: without it, kcl tries again forever when it cannot reach Kafka
	kclPodCompletionTimeout                = 120 * time.Second // Must exceed kclConsumeTimeout: kcl exits on its own when that elapses, and only then is its output complete
	kclPodDeletionTimeout                  = 120 * time.Second // Increased for kind environments
	kclPodPhasePollInterval                = 2 * time.Second   // How often the one-shot kcl pod is polled for a terminal phase
	downloadRetries                        = 12                // With downloadRetryInterval, about one minute
	downloadRetryInterval                  = 5 * time.Second
	zookeeperClusterCreateTimeout          = 10 * time.Minute  // Increased for kind environments
	zookeeperClusterResourceCleanupTimeout = 180 * time.Second // Increased for kind environments
	externalConsumerTimeout                = 120 * time.Second // Increased for kind environments
	externalProducerTimeout                = 120 * time.Second // Increased for kind environments

	zookeeperClusterReplicaCount = 1

	kafkaTopicTemplate       = "templates/topic.yaml.tmpl"
	kafkaUserTemplate        = "templates/user.yaml.tmpl"
	zookeeperClusterTemplate = "templates/zookeeper_cluster.yaml.tmpl"

	// kclImageRepository is the upstream kcl image; the tag lives in versions.go so Renovate tracks it.
	kclImageRepository = "ghcr.io/twmb/kcl"
	kclTLSVolumeName   = "sslcerts"
	kclTLSMountPath    = "/ssl/certs"

	kubectlNotFoundErrorMsg = "NotFound"

	kafkaLabelSelectorBrokers     = "app=kafka,isControllerNode=false"
	kafkaLabelSelectorControllers = "app=kafka,isControllerNode=true"
	kafkaLabelSelectorAll         = "app=kafka"
	jmxExporterPort               = "9020"

	// Dependency component names.
	certManagerName = "cert-manager"
	contourName     = "contour"

	// Kubernetes resource kinds.
	podsResource       = "pods"
	configMapsResource = "configmaps"

	// Common string values and CLI flags/keys.
	falseString   = "false"
	trueString    = "true"
	timeoutFlag   = "--timeout"
	timeoutValue  = "10m"
	outputFlag    = "--output"
	installAction = "install"
	nameKey       = "name"
	getAction     = "get"
	specKey       = "spec"

	// Template parameter keys.
	nameField      = "Name"
	namespaceField = "Namespace"
)

func apiGroupKoperatorDependencies() map[string]string {
	return map[string]string{
		certManagerName: "cert-manager.io",
		"zookeeper":     "zookeeper.pravega.io",
		"prometheus":    "monitoring.coreos.com",
		contourName:     "projectcontour.io",
	}
}

func basicK8sResourceKinds() []string {
	return []string{
		podsResource,
		"services",
		"deployments.apps",
		"daemonset.apps",
		"replicasets.apps",
		"statefulsets.apps",
		"secrets",
		"serviceaccounts",
		"configmaps",
		"mutatingwebhookconfigurations.admissionregistration.k8s.io",
		"validatingwebhookconfigurations.admissionregistration.k8s.io",
		"jobs.batch",
		"cronjobs.batch",
		"poddisruptionbudgets.policy",
		"persistentvolumeclaims",
		"persistentvolumes",
	}
}

func koperatorCRDs() []string {
	return []string{
		"kafkatopics.kafka.banzaicloud.io",
		kafkaKind,
		"kafkausers.kafka.banzaicloud.io",
		"cruisecontroloperations.kafka.banzaicloud.io",
	}
}

func koperatorRelatedResourceKinds() []string {
	return []string{
		"nodepoollabelsets.labels.banzaicloud.io",
		"kafkatopics.kafka.banzaicloud.io",
		kafkaKind,
		"kafkausers.kafka.banzaicloud.io",
		"cruisecontroloperations.kafka.banzaicloud.io",
		"clusterissuers.cert-manager.io",
		"servicemonitors.monitoring.coreos.com",
	}
}
