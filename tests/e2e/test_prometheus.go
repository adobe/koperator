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
	"encoding/json"
	"fmt"
	"net/url"
	"time"

	"github.com/gruntwork-io/terratest/modules/k8s/v2"
	ginkgo "github.com/onsi/ginkgo/v2"
	gomega "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

const (
	prometheusSampleManifest = "../../config/samples/kafkacluster-prometheus.yaml"
	serviceMonitorKind       = "ServiceMonitor"
	kafkaServiceMonitorName  = "kafka-servicemonitor"
	// The alerts in the sample use this metric and the brokerId label that the ServiceMonitor adds.
	prometheusBrokerQuery = `count by (brokerId) (kafka_server_replicamanager_partitioncount{kafka_cr="` + kafkaClusterName + `"})`
	// The kubelet can need more than a minute to give a new scrape configuration to the Prometheus pod.
	prometheusMetricsTimeout = 5 * time.Minute
)

// testPrometheusMetrics checks that Prometheus collects the metrics of all brokers with the ServiceMonitor of the sample.
func testPrometheusMetrics() bool {
	return ginkgo.When("Collecting the Kafka metrics with Prometheus", func() {
		ginkgo.It("Prometheus should have a metric of each broker", func() {
			kubectlOptions, err := kubectlOptionsForCurrentContext()
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			kubectlOptions.Namespace = koperatorLocalHelmDescriptor.Namespace

			pods, err := k8s.ListPodsContextE(ginkgo.GinkgoT(), context.Background(), &kubectlOptions,
				metav1.ListOptions{LabelSelector: kafkaLabelSelectorBrokers})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(pods).NotTo(gomega.BeEmpty())
			brokerIDs := make([]string, 0, len(pods))
			for _, pod := range pods {
				brokerIDs = append(brokerIDs, pod.Labels[v1beta1.BrokerIdLabelKey])
			}

			// Apply only the ServiceMonitor: the alerts of the sample can add or remove brokers.
			serviceMonitor, err := kafkaServiceMonitorFromSample()
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			// It has the label of the Kafka cluster, so the check after the deletion of the cluster would find it.
			ginkgo.DeferCleanup(func() error {
				if ginkgo.CurrentSpecReport().Failed() {
					// Prometheus does not log failed scrapes. Its targets have the last error of each.
					targets, err := queryPrometheus(kubectlOptions, "targets?state=any")
					ginkgo.GinkgoWriter.Printf("Prometheus targets: %s (error: %v)\n", targets, err)
				}
				return deleteK8sResourceNoErrNotFound(kubectlOptions, defaultDeletionTimeout, serviceMonitorKind, kafkaServiceMonitorName)
			})
			gomega.Expect(applyK8sResourceManifestFromString(kubectlOptions, serviceMonitor)).To(gomega.Succeed())

			gomega.Eventually(context.Background(), func() ([]string, error) {
				return brokerIDsInPrometheus(kubectlOptions)
			}, prometheusMetricsTimeout, 5*time.Second).Should(gomega.ConsistOf(brokerIDs))
		})
	})
}

func kafkaServiceMonitorFromSample() (string, error) {
	manifests, err := k8sResourcesFromManifestPaths(prometheusSampleManifest)
	if err != nil {
		return "", err
	}
	for _, manifest := range manifests {
		object, err := k8sObjectFromResourceManifest(manifest)
		if err != nil {
			return "", err
		}
		if object.GetKind() == serviceMonitorKind && object.GetName() == kafkaServiceMonitorName {
			return string(manifest), nil
		}
	}
	return "", fmt.Errorf("%s has no %s %s", prometheusSampleManifest, serviceMonitorKind, kafkaServiceMonitorName)
}

// queryPrometheus calls the Prometheus API through the API server, at the Service that prometheus-operator creates.
func queryPrometheus(kubectlOptions k8s.KubectlOptions, pathAndQuery string) (string, error) {
	return runKubectlSilent(kubectlOptions, getAction, "--raw", fmt.Sprintf(
		"/api/v1/namespaces/%s/services/prometheus-operated:9090/proxy/api/v1/%s",
		prometheusOperatorHelmDescriptor.Namespace, pathAndQuery))
}

func brokerIDsInPrometheus(kubectlOptions k8s.KubectlOptions) ([]string, error) {
	response, err := queryPrometheus(kubectlOptions, "query?query="+url.QueryEscape(prometheusBrokerQuery))
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Data struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(response), &parsed); err != nil {
		return nil, fmt.Errorf("unexpected Prometheus response %q: %w", response, err)
	}
	brokerIDs := make([]string, 0, len(parsed.Data.Result))
	for _, series := range parsed.Data.Result {
		brokerIDs = append(brokerIDs, series.Metric[v1beta1.BrokerIdLabelKey])
	}
	return brokerIDs, nil
}
