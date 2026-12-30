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

//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/gruntwork-io/terratest/modules/k8s/v2"
	ginkgo "github.com/onsi/ginkgo/v2"
	gomega "github.com/onsi/gomega"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

type e2eScenario struct {
	name      string
	manifest  string
	change    func(*v1beta1.KafkaCluster) // adapts the cluster of the manifest
	register  func()
	uninstall func()
}

var zookeeperScenarios = []e2eScenario{
	{
		name:     "plaintext",
		manifest: "../../config/samples/simplekafkacluster.yaml",
		change:   addEnvoyListener,
		register: func() {
			testProduceConsumeInternal()
			testJmxExporter()
			testBrokerRecovery("0")
			testBrokerLabelUpdate()
			testMessagesThroughEnvoy(0, 1, 2)
		},
	},
	{
		name:     "tls",
		manifest: "../../config/samples/simplekafkacluster_ssl.yaml",
		register: func() {
			testProduceConsumeInternalSSL(defaultTLSSecretName)
			testJmxExporter()
		},
	},
	{
		name:     "disk-removal",
		manifest: "../../config/samples/simplekafkacluster_4disk.yaml",
		register: func() {
			testMultiDiskRemoval()
			testConfigChangeWithDiskRemoval()
		},
	},
	{
		name:     "batched-broker-removal",
		manifest: "../../config/samples/simplekafkacluster_5broker.yaml",
		register: func() { testBatchedBrokerRemoval() },
	},
}

var kraftScenarios = []e2eScenario{
	{
		name:     "kraft",
		manifest: kraftManifest,
		change: func(cluster *v1beta1.KafkaCluster) {
			// testKafkaUpgradeFromV39toV4 then upgrades to the image of the manifest.
			cluster.Spec.ClusterImage = "ghcr.io/adobe/koperator/kafka:" + KafkaUpgradeFromVersion
			// Enable ACL administration on the plaintext test cluster.
			cluster.Spec.ReadOnlyConfig += "\nauthorizer.class.name=org.apache.kafka.metadata.authorizer.StandardAuthorizer\nsuper.users=User:ANONYMOUS\n"
		},
		register: func() {
			testKafkaUpgradeFromV39toV4()
			testProduceConsumeInternal()
			testJmxExporter()
			testPrometheusMetrics()
			testKafkaAdmin()
		},
		uninstall: testUninstallSplitRoleKRaftCluster,
	},
}

func TestKoperator(t *testing.T) {
	name := os.Getenv("E2E_SCENARIO")
	// This scenario needs a cluster without the suite's dependencies, so it only runs when selected.
	if name == namespacedScenario {
		ginkgo.When("Testing e2e "+namespacedScenario, ginkgo.Ordered, func() { testNamespacedInstall() })
		gomega.RegisterFailHandler(ginkgo.Fail)
		ginkgo.RunSpecs(t, "Koperator namespaced install test suite")
		return
	}
	zookeeper := selectScenarios(zookeeperScenarios, name)
	kraft := selectScenarios(kraftScenarios, name)
	if len(zookeeper)+len(kraft) == 0 {
		t.Fatalf("unknown E2E_SCENARIO %q; see docs/test.md for the scenario names or leave it empty for the full suite", name)
	}

	ginkgo.When("Testing e2e test altogether", ginkgo.Ordered, func() {
		snapshot := &clusterSnapshot{}
		snapshotCluster(snapshot)
		testInstall()
		if len(zookeeper) > 0 {
			testInstallZookeeperCluster()
			registerScenarios(zookeeper)
			testUninstallZookeeperCluster()
		}
		registerScenarios(kraft)
		testUninstall()
		snapshotClusterAndCompare(snapshot)
	})

	gomega.RegisterFailHandler(ginkgo.Fail) // Note: Ginkgo - Gomega connector.
	ginkgo.RunSpecs(t, "Koperator end to end test suite")
}

func selectScenarios(scenarios []e2eScenario, name string) []e2eScenario {
	if name == "" {
		return scenarios
	}
	for i := range scenarios {
		if scenarios[i].name == name {
			return scenarios[i : i+1]
		}
	}
	return nil
}

func registerScenarios(scenarios []e2eScenario) {
	for _, scenario := range scenarios {
		ginkgo.When(scenario.name, func() {
			testInstallKafkaCluster(scenario.manifest, scenario.change)
			scenario.register()
			if scenario.uninstall != nil {
				scenario.uninstall()
			} else {
				testUninstallKafkaCluster()
			}
		})
	}
}

// totalSpecsToRun and completedSpecCount back the "[k/N]" progress line printed after each spec below.
// The suite runs in series (no -p/--procs), so plain package vars are safe without synchronization.
var totalSpecsToRun int
var completedSpecCount int

var _ = ginkgo.ReportBeforeSuite(func(report ginkgo.Report) {
	totalSpecsToRun = report.PreRunStats.SpecsThatWillRun
})

var _ = ginkgo.ReportAfterEach(func(report ginkgo.SpecReport) {
	completedSpecCount++
	fmt.Printf("--- [%d/%d specs done] %s: %s (took %s)\n",
		completedSpecCount, totalSpecsToRun, report.FullText(), report.State, report.RunTime)
})

var _ = ginkgo.BeforeSuite(func() {
	ginkgo.By("Acquiring K8s cluster")
	var kubeconfigPath string
	var kubecontextName string

	ginkgo.By("Acquiring K8s config and context", func() {
		var err error
		kubeconfigPath, kubecontextName, err = currentEnvK8sContext()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	})

	ginkgo.By("Listing kube-system pods", func() {
		pods := k8s.ListPodsContext(
			ginkgo.GinkgoT(),
			context.Background(),
			k8s.NewKubectlOptions(kubecontextName, kubeconfigPath, "kube-system"),
			v1.ListOptions{},
		)

		gomega.Expect(len(pods)).To(gomega.Not(gomega.BeZero()))
	})
})
