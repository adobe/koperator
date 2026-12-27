// Copyright © 2020 Cisco Systems, Inc. and/or its affiliates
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

package tests

import (
	"fmt"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/util/kafka"
)

var (
	defaultStorageConfig = []v1beta1.StorageConfig{
		{
			MountPath: "/kafka-logs",
			PvcSpec: &corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{
					corev1.ReadWriteOnce,
				},
				Resources: corev1.VolumeResourceRequirements{
					Requests: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceStorage: resource.MustParse("10Gi"),
					},
				},
			},
		},
	}
)

var _ = Describe("KafkaClusterNodeportExternalAccess", Ordered, Serial, func() {
	var (
		count              uint64 = 0
		namespace          string
		namespaceObj       *corev1.Namespace
		kafkaClusterCRName string
		kafkaCluster       *v1beta1.KafkaCluster
	)

	BeforeEach(func() {
		atomic.AddUint64(&count, 1)

		namespace = fmt.Sprintf("kafka-nodeport-%v", count)
		namespaceObj = &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
			},
		}

		// create default Kafka cluster spec
		kafkaClusterCRName = fmt.Sprintf("kafkacluster-%v", count)
		kafkaCluster = createMinimalKafkaClusterCR(kafkaClusterCRName, namespace)

	})

	JustBeforeEach(func(ctx SpecContext) {
		By("creating namespace " + namespace)
		err := k8sClient.Create(ctx, namespaceObj)
		Expect(err).NotTo(HaveOccurred())

		By("creating kafka cluster object " + kafkaCluster.Name + " in namespace " + namespace)
		err = k8sClient.Create(ctx, kafkaCluster)
		Expect(err).NotTo(HaveOccurred())

		waitForClusterRunningStateWithTimeout(ctx, kafkaCluster, namespace, 120*time.Second)

	})

	JustAfterEach(func(ctx SpecContext) {
		By("deleting Kafka cluster object " + kafkaCluster.Name + " in namespace " + namespace)
		err := k8sClient.Delete(ctx, kafkaCluster)
		Expect(err).NotTo(HaveOccurred())

		// Ensure all NodePort services in the test namespace are fully deleted before the
		// next spec runs, to avoid host-port conflicts (NodePort ports are cluster-wide).
		// Garbage collection does not run in envtest, so services owned by the KafkaCluster
		// are never collected automatically. A single delete pass is also not enough: the
		// test uses a cached client, and under load the cache can lag behind the API server,
		// so one pass may miss services that have not yet propagated. Re-delete on every poll
		// until no NodePort services remain.
		Eventually(func(g Gomega) {
			g.Expect(deleteNodePorts(ctx, kafkaCluster)).Should(Succeed())

			var serviceList corev1.ServiceList
			g.Expect(k8sClient.List(ctx, &serviceList, client.InNamespace(namespace))).Should(Succeed())
			nodePortCount := 0
			for i := range serviceList.Items {
				if serviceList.Items[i].Spec.Type == corev1.ServiceTypeNodePort {
					nodePortCount++
				}
			}
			g.Expect(nodePortCount).To(Equal(0), "NodePort services should be fully deleted")
		}, 60*time.Second, 100*time.Millisecond).Should(Succeed())

		kafkaCluster = nil
	})

	When("hostnameOverride is configured with externalStartingPort 0", func() {
		BeforeEach(func() {
			kafkaCluster.Spec.ListenersConfig.ExternalListeners = []v1beta1.ExternalListenerConfig{
				{
					CommonListenerSpec: v1beta1.CommonListenerSpec{
						Name:          "test",
						ContainerPort: 9733,
						Type:          "plaintext",
					},
					ExternalStartingPort: 0,
					IngressServiceSettings: v1beta1.IngressServiceSettings{
						HostnameOverride: ".external.nodeport.com",
					},
					AccessMethod: corev1.ServiceTypeNodePort,
				},
			}
		})

		It("reconciles the status successfully", func(ctx SpecContext) {
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name:      kafkaCluster.Name,
				Namespace: kafkaCluster.Namespace,
			}, kafkaCluster)
			Expect(err).NotTo(HaveOccurred())

			assignedNodePortPerBroker := make(map[int32]int32, len(kafkaCluster.Spec.Brokers))

			for _, broker := range kafkaCluster.Spec.Brokers {
				service := &corev1.Service{}
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      fmt.Sprintf(kafka.NodePortServiceTemplate, kafkaCluster.GetName(), broker.Id, "test"),
					Namespace: kafkaCluster.GetNamespace(),
				}, service)
				Expect(err).NotTo(HaveOccurred())

				port := service.Spec.Ports[0].NodePort
				assignedNodePortPerBroker[broker.Id] = port
			}

			Expect(kafkaCluster.Status.ListenerStatuses).To(Equal(v1beta1.ListenerStatuses{
				InternalListeners: map[string]v1beta1.ListenerStatusList{
					"internal": {
						{
							Name:    "any-broker",
							Address: fmt.Sprintf("%s-all-broker.kafka-nodeport-%d.svc.cluster.local:29092", kafkaCluster.Name, count),
						},
						{
							Name:    "broker-0",
							Address: fmt.Sprintf("%s-0.kafka-nodeport-%d.svc.cluster.local:29092", kafkaCluster.Name, count),
						},
						{
							Name:    "broker-1",
							Address: fmt.Sprintf("%s-1.kafka-nodeport-%d.svc.cluster.local:29092", kafkaCluster.Name, count),
						},
						{
							Name:    "broker-2",
							Address: fmt.Sprintf("%s-2.kafka-nodeport-%d.svc.cluster.local:29092", kafkaCluster.Name, count),
						},
					},
				},
				ExternalListeners: map[string]v1beta1.ListenerStatusList{
					"test": {
						{
							Name:    "broker-0",
							Address: fmt.Sprintf("%s-0-test.kafka-nodeport-%d.external.nodeport.com:%d", kafkaCluster.Name, count, assignedNodePortPerBroker[0]),
						},
						{
							Name:    "broker-1",
							Address: fmt.Sprintf("%s-1-test.kafka-nodeport-%d.external.nodeport.com:%d", kafkaCluster.Name, count, assignedNodePortPerBroker[1]),
						},
						{
							Name:    "broker-2",
							Address: fmt.Sprintf("%s-2-test.kafka-nodeport-%d.external.nodeport.com:%d", kafkaCluster.Name, count, assignedNodePortPerBroker[2]),
						},
					},
				},
			}))
		})
	})

	When("NodePortExternalIP is configured", func() {
		BeforeEach(func() {
			kafkaCluster.Spec.ListenersConfig.ExternalListeners = []v1beta1.ExternalListenerConfig{
				{
					CommonListenerSpec: v1beta1.CommonListenerSpec{
						Name:          "test",
						ContainerPort: 9733,
						Type:          "plaintext",
					},
					ExternalStartingPort: 0,
					AccessMethod:         corev1.ServiceTypeNodePort,
				},
			}
			kafkaCluster.Spec.BrokerConfigGroups = map[string]v1beta1.BrokerConfig{
				"br-0": {
					StorageConfigs: defaultStorageConfig,
					NodePortExternalIP: map[string]string{
						"test": "1.2.3.4",
					},
				},
				"br-1": {
					StorageConfigs: defaultStorageConfig,
					NodePortExternalIP: map[string]string{
						"test": "1.2.3.5",
					},
				},
				"br-2": {
					StorageConfigs: defaultStorageConfig,
					NodePortExternalIP: map[string]string{
						"test": "1.2.3.6",
					},
				},
			}
			kafkaCluster.Spec.Brokers = []v1beta1.Broker{
				{
					Id:                0,
					BrokerConfigGroup: "br-0",
				},
				{
					Id:                1,
					BrokerConfigGroup: "br-1",
				},
				{
					Id:                2,
					BrokerConfigGroup: "br-2",
				},
			}
		})

		It("reconciles the service successfully", func(ctx SpecContext) {
			var svc corev1.Service
			svcName := fmt.Sprintf("%s-0-test", kafkaClusterCRName)
			Eventually(ctx, func() error {
				err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: svcName}, &svc)
				return err
			}).Should(Succeed())

			Expect(svc.Labels).To(Equal(map[string]string{
				v1beta1.AppLabelKey:      "kafka",
				v1beta1.BrokerIdLabelKey: "0",
				v1beta1.KafkaCRLabelKey:  kafkaCluster.Name,
			}))

			Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeNodePort))
			Expect(svc.Spec.PublishNotReadyAddresses).To(BeTrue())
			Expect(svc.Spec.Selector).To(Equal(map[string]string{
				v1beta1.AppLabelKey:      "kafka",
				v1beta1.BrokerIdLabelKey: "0",
				v1beta1.KafkaCRLabelKey:  kafkaCluster.Name,
			}))

			Expect(svc.Spec.Ports).To(HaveLen(1))
			Expect(svc.Spec.Ports[0].Name).To(Equal("broker-0"))
			Expect(svc.Spec.Ports[0].Protocol).To(Equal(corev1.ProtocolTCP))
			Expect(svc.Spec.Ports[0].Port).To(BeEquivalentTo(9733))
			Expect(svc.Spec.Ports[0].TargetPort.IntVal).To(BeEquivalentTo(9733))

			Expect(svc.Spec.Ports).NotTo(BeEmpty())
			Expect(svc.Spec.Ports[0].NodePort).To(BeNumerically(">", 0))

			// check status
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name:      kafkaCluster.Name,
				Namespace: kafkaCluster.Namespace,
			}, kafkaCluster)
			Expect(err).NotTo(HaveOccurred())

			Expect(kafkaCluster.Status.ListenerStatuses).To(Equal(v1beta1.ListenerStatuses{
				InternalListeners: map[string]v1beta1.ListenerStatusList{
					"internal": {
						{
							Name:    "any-broker",
							Address: fmt.Sprintf("%s-all-broker.kafka-nodeport-%d.svc.cluster.local:29092", kafkaCluster.Name, count),
						},
						{
							Name:    "broker-0",
							Address: fmt.Sprintf("%s-0.kafka-nodeport-%d.svc.cluster.local:29092", kafkaCluster.Name, count),
						},
						{
							Name:    "broker-1",
							Address: fmt.Sprintf("%s-1.kafka-nodeport-%d.svc.cluster.local:29092", kafkaCluster.Name, count),
						},
						{
							Name:    "broker-2",
							Address: fmt.Sprintf("%s-2.kafka-nodeport-%d.svc.cluster.local:29092", kafkaCluster.Name, count),
						},
					},
				},
				ExternalListeners: map[string]v1beta1.ListenerStatusList{
					"test": {
						{
							Name:    "broker-0",
							Address: "1.2.3.4:9733",
						},
						{
							Name:    "broker-1",
							Address: "1.2.3.5:9733",
						},
						{
							Name:    "broker-2",
							Address: "1.2.3.6:9733",
						},
					},
				},
			}))
		})
	})

	When("hostnameOverride is configured", func() {
		BeforeEach(func() {
			kafkaCluster.Spec.ListenersConfig.ExternalListeners = []v1beta1.ExternalListenerConfig{
				{
					CommonListenerSpec: v1beta1.CommonListenerSpec{
						Name:          "test",
						ContainerPort: 9733,
						Type:          "plaintext",
					},
					ExternalStartingPort: 0,
					IngressServiceSettings: v1beta1.IngressServiceSettings{
						HostnameOverride: ".external.nodeport.com",
					},
					AccessMethod: corev1.ServiceTypeNodePort,
				},
			}
		})

		It("reconciles the status successfully", func(ctx SpecContext) {
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name:      kafkaCluster.Name,
				Namespace: kafkaCluster.Namespace,
			}, kafkaCluster)
			Expect(err).NotTo(HaveOccurred())

			// Get the actual allocated ports from Services
			assignedNodePortPerBroker := make(map[int32]int32, len(kafkaCluster.Spec.Brokers))
			for _, broker := range kafkaCluster.Spec.Brokers {
				var svc corev1.Service
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      fmt.Sprintf(kafka.NodePortServiceTemplate, kafkaCluster.GetName(), broker.Id, "test"),
					Namespace: kafkaCluster.GetNamespace(),
				}, &svc)
				Expect(err).NotTo(HaveOccurred())
				assignedNodePortPerBroker[broker.Id] = svc.Spec.Ports[0].NodePort
			}

			Expect(kafkaCluster.Status.ListenerStatuses).To(Equal(v1beta1.ListenerStatuses{
				InternalListeners: map[string]v1beta1.ListenerStatusList{
					"internal": {
						{
							Name:    "any-broker",
							Address: fmt.Sprintf("%s-all-broker.kafka-nodeport-%d.svc.cluster.local:29092", kafkaCluster.Name, count),
						},
						{
							Name:    "broker-0",
							Address: fmt.Sprintf("%s-0.kafka-nodeport-%d.svc.cluster.local:29092", kafkaCluster.Name, count),
						},
						{
							Name:    "broker-1",
							Address: fmt.Sprintf("%s-1.kafka-nodeport-%d.svc.cluster.local:29092", kafkaCluster.Name, count),
						},
						{
							Name:    "broker-2",
							Address: fmt.Sprintf("%s-2.kafka-nodeport-%d.svc.cluster.local:29092", kafkaCluster.Name, count),
						},
					},
				},
				ExternalListeners: map[string]v1beta1.ListenerStatusList{
					"test": {
						{
							Name:    "broker-0",
							Address: fmt.Sprintf("%s-0-test.kafka-nodeport-%d.external.nodeport.com:%d", kafkaCluster.Name, count, assignedNodePortPerBroker[0]),
						},
						{
							Name:    "broker-1",
							Address: fmt.Sprintf("%s-1-test.kafka-nodeport-%d.external.nodeport.com:%d", kafkaCluster.Name, count, assignedNodePortPerBroker[1]),
						},
						{
							Name:    "broker-2",
							Address: fmt.Sprintf("%s-2-test.kafka-nodeport-%d.external.nodeport.com:%d", kafkaCluster.Name, count, assignedNodePortPerBroker[2]),
						},
					},
				},
			}))
		})

	})
})

func deleteNodePorts(ctx SpecContext, kafkaCluster *v1beta1.KafkaCluster) error {
	var serviceList corev1.ServiceList
	err := k8sClient.List(ctx, &serviceList, client.ListOption(client.InNamespace(kafkaCluster.Namespace)))
	if err != nil {
		return err
	}
	for i := range serviceList.Items {
		service := &serviceList.Items[i]
		if service.Spec.Type == corev1.ServiceTypeNodePort {
			// Remove owner references to avoid BlockOwnerDeletion issues in envtest
			service.SetOwnerReferences(nil)
			err = k8sClient.Update(ctx, service)
			if err != nil {
				return err
			}
			err = k8sClient.Delete(ctx, service)
			if client.IgnoreNotFound(err) != nil {
				return err
			}
		}
	}
	return nil
}
