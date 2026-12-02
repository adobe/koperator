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
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gruntwork-io/terratest/modules/k8s"
	ginkgo "github.com/onsi/ginkgo/v2"
	gomega "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
)

const (
	batchedBrokerRemovalTimeout      = 1200 * time.Second
	batchedBrokerRemovalPollInterval = 15 * time.Second
)

// testBatchedBrokerRemoval removes two brokers from a running five-broker cluster.
// It verifies the completed operation, the remaining brokers, and the deleted volume claims.
func testBatchedBrokerRemoval() bool {
	return ginkgo.When("Batched broker removal: remove two brokers and assert single CC operation", func() {
		var kubectlOptions k8s.KubectlOptions
		var cluster v1beta1.KafkaCluster
		var claimNames []string
		var operationUID types.UID

		ginkgo.It("Acquiring K8s config and context", func() {
			var err error
			kubectlOptions, err = kubectlOptionsForCurrentContext()
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			kubectlOptions.Namespace = koperatorLocalHelmDescriptor.Namespace
		})

		ginkgo.It("Waiting for Cruise Control to be ready and idle before triggering removal", func() {
			// A freshly installed cluster runs an initial CruiseControl rebalance to spread replicas
			// across the new brokers. Triggering remove_broker while that rebalance is still in flight
			// makes the two operations race and the removal can stall. Gate on a running cluster with no
			// in-flight CC operation so removal starts from a quiescent Cruise Control.
			ginkgo.By("Ensuring the KafkaCluster is running")
			err := waitForKafkaClusterWithPodStatusCheck(kubectlOptions, kafkaClusterName, kafkaClusterResourceReadinessTimeout)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			ginkgo.By("Waiting until no Cruise Control operation is in flight (initial rebalance finished)")
			gomega.Eventually(context.Background(), func() (bool, error) {
				return hasNoInFlightCruiseControlOperation(kubectlOptions)
			}, batchedBrokerRemovalTimeout, batchedBrokerRemovalPollInterval).Should(gomega.BeTrue())

			// The idle-operation gate above only checks CruiseControl's task queue, not the CC
			// Deployment itself. If the operator is mid-rollout of a new CC revision, two CC pods
			// race and the new one may never become Ready, resetting CC's metric-sampling window and
			// stalling the remove_broker task. Gate on a settled CC Deployment so removal starts from
			// a single, fully rolled-out CruiseControl pod.
			ginkgo.By("Waiting until the Cruise Control Deployment is fully rolled out (single Ready replica)")
			gomega.Eventually(context.Background(), func() (bool, error) {
				return isCruiseControlDeploymentRolledOut(kubectlOptions)
			}, batchedBrokerRemovalTimeout, batchedBrokerRemovalPollInterval).Should(gomega.BeTrue())
		})

		ginkgo.It("Removing brokers 3 and 4 from the running KafkaCluster", func(ctx ginkgo.SpecContext) {
			raw, err := runKubectlSilent(kubectlOptions, getAction, kafkaKind, kafkaClusterName, "-o", "json")
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(json.Unmarshal([]byte(raw), &cluster)).To(gomega.Succeed())
			gomega.Expect(cluster.UID).NotTo(gomega.BeEmpty())

			ids, err := readyBrokerIDs(ctx, &kubectlOptions)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(ids).To(gomega.ConsistOf("0", "1", "2", "3", "4"))

			ops, err := brokerRemovalOperations(kubectlOptions, &cluster)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(ops).To(gomega.BeEmpty(), "expected a cluster with no previous broker removals")

			ginkgo.By("Recording the volume claims for brokers 3 and 4")
			claims, err := k8s.ListPersistentVolumeClaimsContextE(ginkgo.GinkgoT(), ctx, &kubectlOptions, metav1.ListOptions{
				LabelSelector: v1beta1.KafkaCRLabelKey + "=" + cluster.Name + "," + v1beta1.BrokerIdLabelKey + " in (3,4)",
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			claimBrokers := make(map[string]bool)
			for _, claim := range claims {
				claimNames = append(claimNames, claim.Name)
				claimBrokers[claim.Labels[v1beta1.BrokerIdLabelKey]] = true
			}
			gomega.Expect(claimBrokers).To(gomega.HaveKey("3"))
			gomega.Expect(claimBrokers).To(gomega.HaveKey("4"))

			ginkgo.By("Patching out brokers 3 and 4")
			err = removeKafkaClusterBrokers(kubectlOptions, cluster.Name, 3, 4)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("Waiting for one removal operation for both brokers", func(ctx ginkgo.SpecContext) {
			gomega.Eventually(ctx, func(g gomega.Gomega) {
				ops, err := brokerRemovalOperations(kubectlOptions, &cluster)
				g.Expect(err).NotTo(gomega.HaveOccurred())
				g.Expect(ops).To(gomega.HaveLen(1))
				op := &ops[0]
				g.Expect(strings.Split(op.CurrentTaskParameters()["brokerid"], ",")).To(gomega.ConsistOf("3", "4"))
				g.Expect(op.UID).NotTo(gomega.BeEmpty())
				operationUID = op.UID
			}, batchedBrokerRemovalTimeout, batchedBrokerRemovalPollInterval).Should(gomega.Succeed())
		})

		ginkgo.It("Waiting for the same Cruise Control operation to complete", func(ctx ginkgo.SpecContext) {
			gomega.Eventually(ctx, func(g gomega.Gomega) {
				ops, err := brokerRemovalOperations(kubectlOptions, &cluster)
				g.Expect(err).NotTo(gomega.HaveOccurred())
				g.Expect(ops).To(gomega.HaveLen(1))
				op := &ops[0]
				g.Expect(op.UID).To(gomega.Equal(operationUID))
				g.Expect(op.CurrentTaskState()).To(gomega.Equal(v1beta1.CruiseControlTaskCompleted),
					"Cruise Control task: %+v", op.CurrentTask())
				g.Expect(op.CurrentTaskID()).NotTo(gomega.BeEmpty())
				g.Expect(op.CurrentTaskFinished()).NotTo(gomega.BeNil())
			}, batchedBrokerRemovalTimeout, batchedBrokerRemovalPollInterval).Should(gomega.Succeed())
		})

		ginkgo.It("Verifying cluster recovery and deletion of the removed brokers' volume claims", func(ctx ginkgo.SpecContext) {
			args := append([]string{getAction, "pvc", "--ignore-not-found", "-o", "name"}, claimNames...)
			gomega.Eventually(ctx, func() (string, error) {
				return runKubectlSilent(kubectlOptions, args...)
			}, batchedBrokerRemovalTimeout, batchedBrokerRemovalPollInterval).Should(gomega.BeEmpty())

			// Check recovery after PVC protection releases the removed brokers' claims.
			err := waitForKafkaClusterWithPodStatusCheck(kubectlOptions, cluster.Name, kafkaClusterResourceReadinessTimeout)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Eventually(ctx, func() ([]string, error) {
				return readyBrokerIDs(ctx, &kubectlOptions)
			}, batchedBrokerRemovalTimeout, batchedBrokerRemovalPollInterval).Should(gomega.ConsistOf("0", "1", "2"))

			ops, err := brokerRemovalOperations(kubectlOptions, &cluster)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(ops).To(gomega.HaveLen(1), "broker removal created duplicate operations")
			gomega.Expect(ops[0].UID).To(gomega.Equal(operationUID))
		})
	})
}

func brokerRemovalOperations(kubectlOptions k8s.KubectlOptions, cluster *v1beta1.KafkaCluster) ([]v1alpha1.CruiseControlOperation, error) {
	raw, err := runKubectlSilent(kubectlOptions, getAction, "cruisecontroloperations", "-l", v1beta1.KafkaCRLabelKey+"="+cluster.Name, "-o", "json")
	if err != nil {
		return nil, err
	}
	var list v1alpha1.CruiseControlOperationList
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, err
	}
	return ownedBrokerRemovals(cluster, list.Items), nil
}

// hasNoInFlightCruiseControlOperation returns true when no CruiseControlOperation in the namespace
// has a currently-running task (Active or InExecution). Completed / CompletedWithError tasks and
// operations without a currentTask count as idle. It is used to gate mutation tests (broker/disk
// removal) on a quiescent Cruise Control so a new operation does not race an in-flight one, such as
// the rebalance CruiseControl runs right after a fresh cluster install.
func hasNoInFlightCruiseControlOperation(kubectlOptions k8s.KubectlOptions) (bool, error) {
	states, err := getK8sResources(kubectlOptions,
		[]string{"cruisecontroloperation"},
		"",
		"",
		"-o", "jsonpath={range .items[*]}{.status.currentTask.state}{'\\n'}{end}",
	)
	if err != nil {
		return false, err
	}
	for _, state := range states {
		if state == string(v1beta1.CruiseControlTaskActive) || state == string(v1beta1.CruiseControlTaskInExecution) {
			return false, nil
		}
	}
	return true, nil
}

// readyBrokerIDs lists pods in every phase so an extra pending or terminating pod fails the check.
func readyBrokerIDs(ctx context.Context, kubectlOptions *k8s.KubectlOptions) ([]string, error) {
	pods, err := k8s.ListPodsContextE(ginkgo.GinkgoT(), ctx, kubectlOptions, metav1.ListOptions{
		LabelSelector: v1beta1.KafkaCRLabelKey + "=" + kafkaClusterName + "," + kafkaLabelSelectorBrokers,
	})
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(pods))
	for _, pod := range pods {
		ready := slices.ContainsFunc(pod.Status.Conditions, func(condition corev1.PodCondition) bool {
			return condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue
		})
		if pod.DeletionTimestamp != nil || !ready {
			return nil, fmt.Errorf("broker pod %s is terminating or not Ready", pod.Name)
		}
		ids = append(ids, pod.Labels[v1beta1.BrokerIdLabelKey])
	}
	return ids, nil
}

// isCruiseControlDeploymentRolledOut returns true when the Cruise Control Deployment has fully
// settled to a single Ready replica: the operator's latest spec has been observed
// (observedGeneration == generation) and the spec/total/updated/ready/available replica counts all
// agree, so no pod from a previous revision is lingering. Broker removal drives the operator to
// regenerate CruiseControl's capacity config; starting removal while CC is mid-rollout leaves two
// CC pods racing and resets CC's metric-sampling window, which can stall an in-flight remove_broker
// task. Gating on a settled CC Deployment avoids that race.
func isCruiseControlDeploymentRolledOut(kubectlOptions k8s.KubectlOptions) (bool, error) {
	// One line per CC Deployment: generation/observedGeneration/spec.replicas/status.replicas/
	// updatedReplicas/readyReplicas/availableReplicas. Absent status counts render as empty.
	lines, err := getK8sResources(kubectlOptions,
		[]string{"deployment"},
		v1beta1.KafkaCRLabelKey+"="+kafkaClusterName+",app=cruisecontrol",
		"",
		"-o", "jsonpath={range .items[*]}{.metadata.generation}/{.status.observedGeneration}/{.spec.replicas}/{.status.replicas}/{.status.updatedReplicas}/{.status.readyReplicas}/{.status.availableReplicas}{'\\n'}{end}",
	)
	if err != nil {
		return false, err
	}
	// Exactly one Cruise Control Deployment is expected; anything else is not a settled state.
	if len(lines) != 1 {
		return false, nil
	}

	fields := strings.Split(lines[0], "/")
	if len(fields) != 7 {
		return false, nil
	}
	nums := make([]int, len(fields))
	for i, f := range fields {
		if f == "" {
			// A missing status replica count (e.g. readyReplicas before any pod is Ready) is 0.
			nums[i] = 0
			continue
		}
		n, convErr := strconv.Atoi(f)
		if convErr != nil {
			return false, nil
		}
		nums[i] = n
	}

	generation, observed := nums[0], nums[1]
	specReplicas, statusReplicas, updated, ready, available := nums[2], nums[3], nums[4], nums[5], nums[6]

	return observed == generation &&
		specReplicas >= 1 &&
		statusReplicas == specReplicas &&
		updated == specReplicas &&
		ready == specReplicas &&
		available == specReplicas, nil
}
