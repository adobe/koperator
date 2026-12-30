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
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gruntwork-io/terratest/modules/core/v2/logger"
	"github.com/gruntwork-io/terratest/modules/helm/v2"
	"github.com/gruntwork-io/terratest/modules/k8s/v2"
	ginkgo "github.com/onsi/ginkgo/v2"
	gomega "github.com/onsi/gomega"
)

const (
	namespacedScenario  = "namespaced"
	tenantNamespace     = "koperator-tenant"
	tenantUser          = "installer"
	tenantAdminManifest = "../../config/samples/rbac/namespaced-installer.yaml"
	koperatorChartCRDs  = "../../charts/kafka-operator/crds"
	kraftManifest       = "../../config/samples/kraft/simplekafkacluster_kraft.yaml"
)

// testNamespacedInstall installs the chart with its default values as a user who only has rights in
// one namespace, on a cluster that has nothing but the Koperator CRDs, and then runs a Kafka cluster.
func testNamespacedInstall() bool { //nolint:unparam // Note: respecting Ginkgo testing interface by returning bool.
	return ginkgo.When("Installing Koperator with namespaced permissions only", ginkgo.Ordered, func() {
		kubeconfigPath, contextName, err := currentEnvK8sContext()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		tenantKubeconfig := filepath.Join(os.TempDir(), "koperator-tenant.kubeconfig")
		admin := kubectlOptions(contextName, kubeconfigPath, tenantNamespace)
		tenant := kubectlOptions(contextName, tenantKubeconfig, tenantNamespace)
		release := koperatorLocalHelmDescriptor.ReleaseName
		previousNamespace := koperatorLocalHelmDescriptor.Namespace

		kubectl := func(options k8s.KubectlOptions, args ...string) string {
			output, err := k8s.RunKubectlAndGetOutputContextE(ginkgo.GinkgoT(), context.Background(), &options, args...)
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "%s", output)
			return output
		}

		ginkgo.BeforeAll(func() {
			// The scaling and recovery tests work in this namespace.
			koperatorLocalHelmDescriptor.Namespace = tenantNamespace
		})

		ginkgo.AfterAll(func() {
			koperatorLocalHelmDescriptor.Namespace = previousNamespace
			gomega.Expect(os.RemoveAll(tenantKubeconfig)).To(gomega.Succeed())
		})

		ginkgo.It("Preparing the CRDs and a namespace admin, as the cluster admin", func() {
			kubectl(admin, "apply", "--server-side", "-f", koperatorChartCRDs)
			kubectl(admin, "apply", "-f", tenantAdminManifest)
			kubectl(admin, "create", "namespace", tenantNamespace)
			kubectl(admin, "create", "serviceaccount", tenantUser)
			kubectl(admin, "create", "rolebinding", tenantUser, "--clusterrole=admin",
				"--serviceaccount="+tenantNamespace+":"+tenantUser)

			// Not with kubectl: it logs the output, and these are credentials.
			token, err := runKubectlSilent(admin, "create", "token", tenantUser, "--duration=2h")
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			raw, err := runKubectlSilent(admin, "config", "view", "--raw", "--minify", "--flatten", "-o", "json")
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			var config map[string]any
			gomega.Expect(json.Unmarshal([]byte(raw), &config)).To(gomega.Succeed())
			users, ok := config["users"].([]any)
			gomega.Expect(ok).To(gomega.BeTrue())
			users[0].(map[string]any)["user"] = map[string]any{"token": strings.TrimSpace(token)}
			restricted, err := json.Marshal(config)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(os.WriteFile(tenantKubeconfig, restricted, 0o600)).To(gomega.Succeed())
		})

		ginkgo.It("Installing the chart with default values as the namespace admin", func() {
			values := map[string]string{}
			for _, key := range []string{"operator.image.repository", "operator.image.tag"} {
				if value, ok := koperatorLocalHelmDescriptor.SetValues[key]; ok {
					values[key] = value
				}
			}
			gomega.Expect(helm.InstallContextE(ginkgo.GinkgoT(), context.Background(), &helm.Options{
				SetValues:      values,
				KubectlOptions: &tenant,
				ExtraArgs:      map[string][]string{installAction: {"--skip-crds", "--wait", timeoutFlag, timeoutValue}},
			}, koperatorLocalHelmDescriptor.Repository, release)).To(gomega.Succeed())

			subjects := kubectl(admin, "get", "clusterrolebindings", "-o", "jsonpath={.items[*].subjects[*].namespace}")
			gomega.Expect(strings.Fields(subjects)).NotTo(gomega.ContainElement(tenantNamespace))
		})

		requireEnvoyCertificateAndHostnames(tenant, 100, 101, 102)
		requireCreatingKafkaCluster(tenant, kraftManifest, addEnvoyListener)
		requireMessagesThroughEnvoy(tenant, 100, 101, 102)

		testKRaftBrokerScaling()

		ginkgo.It("Rolling all Kafka pods after a configuration change", func() {
			uids := func() []string {
				return strings.Fields(kubectl(admin, "get", podsResource,
					"-l", kafkaCRLabelKey+"="+kafkaClusterName+","+kafkaLabelSelectorAll,
					"-o", "jsonpath={.items[*].metadata.uid}"))
			}
			before := uids()
			config := kubectl(admin, "get", kafkaKind, kafkaClusterName, "-o", "jsonpath={.spec.readOnlyConfig}")
			patch, err := json.Marshal(map[string]any{specKey: map[string]any{
				"readOnlyConfig": config + "\nauto.leader.rebalance.enable=true\n",
			}})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			kubectl(tenant, "patch", kafkaKind, kafkaClusterName, "--type=merge", "-p", string(patch))

			gomega.Eventually(func(g gomega.Gomega) {
				after := uids()
				g.Expect(after).To(gomega.HaveLen(len(before)))
				for _, uid := range before {
					g.Expect(after).NotTo(gomega.ContainElement(uid))
				}
			}, kafkaClusterCreateTimeout, 10*time.Second).Should(gomega.Succeed())
			gomega.Expect(waitForKafkaClusterWithPodStatusCheck(admin, kafkaClusterName, kafkaClusterResourceReadinessTimeout)).To(gomega.Succeed())
		})

		testBrokerRecovery("100")

		// The scaling, the rolling upgrade and the recovery changed the brokers behind Envoy.
		requireMessagesThroughEnvoy(tenant, 100, 101, 102)

		ginkgo.It("Running the operator without permission errors", func() {
			quiet := admin
			quiet.Logger = logger.Discard // the log has thousands of lines
			for _, line := range strings.Split(kubectl(quiet, "logs", "deployment/"+release+"-operator", "--all-containers"), "\n") {
				gomega.Expect(strings.ToLower(line)).NotTo(gomega.ContainSubstring("forbidden"))
			}
			restarts := kubectl(admin, "get", podsResource, "-l", "app.kubernetes.io/instance="+release,
				"-o", "jsonpath={.items[*].status.containerStatuses[*].restartCount}")
			gomega.Expect(strings.Fields(restarts)).To(gomega.HaveEach("0"))
		})

		// Deleting a KRaft cluster waits for broker-only Pods to exit before the controllers go
		// (up to the 120s termination grace period plus the 30s shutdown allowance), and a broker
		// Pod replaced by testBrokerRecovery seconds earlier can take over a minute to exit.
		requireDeleteKafkaCluster(admin, kafkaClusterName, splitRoleKRaftClusterDeletionTimeout)

		ginkgo.It("Uninstalling as the namespace admin and removing the cluster admin's objects", func() {
			gomega.Expect(helm.DeleteContextE(ginkgo.GinkgoT(), context.Background(),
				&helm.Options{KubectlOptions: &tenant}, release, true)).To(gomega.Succeed())
			kubectl(admin, "delete", "namespace", tenantNamespace, "--timeout=5m")
			kubectl(admin, "delete", "-f", tenantAdminManifest, "-f", koperatorChartCRDs)
		})
	})
}
