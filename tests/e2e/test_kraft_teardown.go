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
	"errors"
	"fmt"
	"time"

	ginkgo "github.com/onsi/ginkgo/v2"
	gomega "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

type kraftBrokerContainer struct {
	id       string
	restarts int32
}

func testUninstallSplitRoleKRaftCluster() {
	ginkgo.It("Delete split-role KRaft KafkaCluster and observe broker exit before controller deletion", func(specCtx ginkgo.SpecContext) {
		options, err := kubectlOptionsForCurrentContext()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		options.Namespace = koperatorLocalHelmDescriptor.Namespace
		config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			&clientcmd.ClientConfigLoadingRules{ExplicitPath: options.ConfigPath},
			&clientcmd.ConfigOverrides{CurrentContext: options.ContextName}).ClientConfig()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		core, err := coreclient.NewForConfig(config)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		dyn, err := dynamic.NewForConfig(config)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		clusters := dyn.Resource(v1beta1.GroupVersion.WithResource("kafkaclusters")).Namespace(options.Namespace)
		pods := core.Pods(options.Namespace)

		setup, cancelSetup := context.WithTimeout(specCtx, time.Minute)
		defer cancelSetup()
		cluster, err := clusters.Get(setup, kafkaClusterName, metav1.GetOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(cluster.GetDeletionTimestamp()).To(gomega.BeNil())
		uid := cluster.GetUID()
		brokers, controllers, listOptions := originalKRaftPods(setup, pods, uid)

		ctx, cancel := context.WithTimeout(specCtx, splitRoleKRaftClusterDeletionTimeout)
		defer cancel()
		podWatch, err := pods.Watch(ctx, listOptions)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		defer podWatch.Stop()

		ginkgo.By("Deleting only the KafkaCluster, with background propagation")
		policy := metav1.DeletePropagationBackground
		gomega.Expect(clusters.Delete(ctx, kafkaClusterName, metav1.DeleteOptions{
			PropagationPolicy: &policy, Preconditions: &metav1.Preconditions{UID: &uid},
		})).To(gomega.Succeed())

		gomega.Expect(observeKRaftShutdownOrder(ctx, podWatch.ResultChan(), brokers, controllers)).To(gomega.Succeed())
		gomega.Eventually(ctx, func(ctx context.Context) error {
			remaining, err := clusters.Get(ctx, kafkaClusterName, metav1.GetOptions{})
			if apierrors.IsNotFound(err) || (err == nil && remaining.GetUID() != uid) {
				return nil
			}
			if err != nil {
				return err
			}
			return fmt.Errorf("KafkaCluster UID %s still exists", uid)
		}, splitRoleKRaftClusterDeletionTimeout, waitResourceConditionRetryInterval).Should(gomega.Succeed())

		requireKafkaClusterResourcesGone(options, kafkaClusterName)
	}, ginkgo.NodeTimeout(time.Minute+splitRoleKRaftClusterDeletionTimeout+kafkaClusterResourceCleanupTimeout))
}

func originalKRaftPods(ctx context.Context, pods coreclient.PodInterface, clusterUID types.UID) (
	map[types.UID]kraftBrokerContainer, map[types.UID]string, metav1.ListOptions,
) {
	selector := fmt.Sprintf("%s in (%s,%s)", v1beta1.ProcessRolesKey, v1beta1.BrokerNodeProcessRole, v1beta1.ControllerNodeProcessRole)
	list, err := pods.List(ctx, metav1.ListOptions{LabelSelector: selector})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	brokers := make(map[types.UID]kraftBrokerContainer)
	controllers := make(map[types.UID]string)
	for i := range list.Items {
		pod := &list.Items[i]
		owner := metav1.GetControllerOf(pod)
		if owner == nil || owner.Kind != "KafkaCluster" || owner.UID != clusterUID {
			continue
		}
		gomega.Expect(pod.DeletionTimestamp).To(gomega.BeNil(), "pre-delete pod %s (%s)", pod.Name, pod.UID)
		switch pod.Labels[v1beta1.ProcessRolesKey] {
		case v1beta1.ControllerNodeProcessRole:
			controllers[pod.UID] = pod.Name
		case v1beta1.BrokerNodeProcessRole:
			status := kafkaContainerStatus(pod)
			gomega.Expect(status).NotTo(gomega.BeNil(), "pre-delete broker %s (%s)", pod.Name, pod.UID)
			gomega.Expect(status.State.Running).NotTo(gomega.BeNil(), "pre-delete broker %s (%s)", pod.Name, pod.UID)
			gomega.Expect(status.ContainerID).NotTo(gomega.BeEmpty())
			brokers[pod.UID] = kraftBrokerContainer{id: status.ContainerID, restarts: status.RestartCount}
		}
	}
	gomega.Expect(brokers).NotTo(gomega.BeEmpty(), "expected broker-only Pods")
	gomega.Expect(controllers).NotTo(gomega.BeEmpty(), "expected controller-only Pods")
	gomega.Expect(list.ResourceVersion).NotTo(gomega.BeEmpty())
	return brokers, controllers, metav1.ListOptions{LabelSelector: selector, ResourceVersion: list.ResourceVersion}
}

func kafkaContainerStatus(pod *corev1.Pod) *corev1.ContainerStatus {
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].Name == "kafka" {
			return &pod.Status.ContainerStatuses[i]
		}
	}
	return nil
}

func observeKRaftShutdownOrder(ctx context.Context, events <-chan watch.Event, pending map[types.UID]kraftBrokerContainer, controllers map[types.UID]string) error {
	var failure error
	missing := 0 // Pods removed without evidence of termination.
	controllerSeen := false
	for len(pending) > 0 || !controllerSeen {
		select {
		case <-ctx.Done():
			return errors.Join(failure, fmt.Errorf("incomplete Pod watch (broker exits missing: %d; controller deletion seen: %t): %w",
				len(pending)+missing, controllerSeen, ctx.Err()))
		case ev, ok := <-events:
			if !ok {
				return errors.Join(failure, errors.New("pod watch closed before capturing all broker exits and controller deletion"))
			}
			if ev.Type == watch.Error {
				return errors.Join(failure, fmt.Errorf("pod watch error: %w", apierrors.FromObject(ev.Object)))
			}
			pod, ok := ev.Object.(*corev1.Pod)
			if !ok || (pod.DeletionTimestamp.IsZero() && ev.Type != watch.Deleted) {
				continue
			}
			if name, ok := controllers[pod.UID]; ok && !controllerSeen {
				controllerSeen = true
				ginkgo.AddReportEntry("first controller deletion", fmt.Sprintf("%s UID=%s %s resourceVersion=%s deletionTimestamp=%v",
					name, pod.UID, ev.Type, pod.ResourceVersion, pod.DeletionTimestamp))
				if unobserved := len(pending) + missing; unobserved > 0 {
					failure = errors.Join(failure, fmt.Errorf("controller %s (UID %s) began deletion before observing exit of %d original broker(s)", name, pod.UID, unobserved))
				}
			}
			broker, ok := pending[pod.UID]
			if !ok {
				continue
			}
			var exit *corev1.ContainerStateTerminated
			if status := kafkaContainerStatus(pod); !pod.DeletionTimestamp.IsZero() && status != nil && status.ContainerID == broker.id && status.RestartCount == broker.restarts {
				exit = status.State.Terminated
			}
			if exit == nil {
				if ev.Type != watch.Deleted {
					continue
				}
				missing++
			}
			failure = errors.Join(failure, reportKRaftBrokerExit(pod, exit))
			delete(pending, pod.UID)
		}
	}
	return failure
}

func reportKRaftBrokerExit(pod *corev1.Pod, exit *corev1.ContainerStateTerminated) error {
	report := fmt.Sprintf("%s UID=%s", pod.Name, pod.UID)
	if exit == nil {
		report += " termination=missing"
	} else {
		report += fmt.Sprintf(" resourceVersion=%s reason=%s signal=%d exitCode=%d finishedAt=%s",
			pod.ResourceVersion, exit.Reason, exit.Signal, exit.ExitCode, exit.FinishedAt.Format(time.RFC3339))
	}
	ginkgo.AddReportEntry("broker exit", report)
	// Kafka can exit normally after its approval timeout. This is Kubernetes evidence only.
	if exit == nil || exit.Reason != "Completed" || exit.Signal != 0 || exit.ExitCode != 0 || exit.FinishedAt.IsZero() {
		return fmt.Errorf("no normal Kafka container termination: %s", report)
	}
	return nil
}
