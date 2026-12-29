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
	"context"
	"fmt"
	"runtime/debug"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/util"
)

const testHostName = "test.host.com"

var _ = Describe("KafkaCluster", func() {
	var (
		count                    uint64 = 0
		namespace                string
		namespaceObj             *corev1.Namespace
		kafkaCluster             *v1beta1.KafkaCluster
		loadBalancerServiceName  string
		externalListenerHostName string

		kafkaClusterKRaft             *v1beta1.KafkaCluster
		loadBalancerServiceNameKRaft  string
		externalListenerHostNameKRaft string
	)

	const lbIngressHostName = "external.az1.host.com"

	BeforeEach(func() {
		atomic.AddUint64(&count, 1)

		namespace = fmt.Sprintf("kafka-%v", count)
		namespaceObj = &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
			},
		}

		kafkaCluster = createMinimalKafkaClusterCR(fmt.Sprintf("kafkacluster-%d", count), namespace)
		kafkaCluster.Spec.ListenersConfig.ExternalListeners[0].HostnameOverride = ""
		kafkaCluster.Spec.CruiseControlConfig = v1beta1.CruiseControlConfig{
			TopicConfig: &v1beta1.TopicConfig{
				Partitions:        7,
				ReplicationFactor: 2,
			},
			Config:                   "some.config=value",
			CruiseControlAnnotations: map[string]string{"test-cc-ann": "test-cc-ann-val"},
			Affinity: &corev1.Affinity{
				NodeAffinity: nil,
				PodAntiAffinity: &corev1.PodAntiAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{
						{
							LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "kafka"}},
							Namespaces:    []string{namespace},
							TopologyKey:   "kubernetes.io/hostname",
						},
					},
					PreferredDuringSchedulingIgnoredDuringExecution: nil,
				},
			},
		}
		kafkaCluster.Spec.ReadOnlyConfig = ""
		// Set some Kafka pod and container related SecurityContext values
		defaultGroup := kafkaCluster.Spec.BrokerConfigGroups[defaultBrokerConfigGroup]
		defaultGroup.PodSecurityContext = &corev1.PodSecurityContext{
			RunAsNonRoot: util.BoolPointer(false),
		}
		defaultGroup.SecurityContext = &corev1.SecurityContext{
			Privileged: util.BoolPointer(true),
		}
		defaultGroup.InitContainers = []corev1.Container{
			{
				Name:  "test-initcontainer",
				Image: "busybox:latest",
			},
			{
				Name:  "a-test-initcontainer",
				Image: "test/image:latest",
			},
		}
		defaultGroup.Containers = []corev1.Container{
			{
				Name:  "test-container",
				Image: "busybox:latest",
			},
		}
		defaultGroup.Volumes = []corev1.Volume{
			{
				Name: "test-volume",
				VolumeSource: corev1.VolumeSource{
					EmptyDir: &corev1.EmptyDirVolumeSource{},
				},
			},
			{
				Name: "a-test-volume",
				VolumeSource: corev1.VolumeSource{
					EmptyDir: &corev1.EmptyDirVolumeSource{},
				},
			},
		}
		defaultGroup.VolumeMounts = []corev1.VolumeMount{
			{
				Name:      "test-volume",
				MountPath: "/test/path",
			},
			{
				Name:      "a-test-volume",
				MountPath: "/a/test/path",
			},
		}
		defaultGroup.Envs = []corev1.EnvVar{
			{
				Name:  "ENVVAR1+",
				Value: " VALUE2",
			},
			{
				Name:  "ENVVAR2",
				Value: "VALUE2",
			},
			{
				Name:  "CLASSPATH+",
				Value: ":/test/class/path",
			},
		}
		kafkaCluster.Spec.BrokerConfigGroups[defaultBrokerConfigGroup] = defaultGroup
		// Set some CruiseControl pod and container related SecurityContext values
		kafkaCluster.Spec.CruiseControlConfig.PodSecurityContext = &corev1.PodSecurityContext{
			RunAsNonRoot: util.BoolPointer(false),
		}
		kafkaCluster.Spec.CruiseControlConfig.SecurityContext = &corev1.SecurityContext{
			Privileged: util.BoolPointer(true),
		}
		kafkaCluster.Spec.EnvoyConfig.Annotations = map[string]string{
			"envoy-annotation-key": "envoy-annotation-value",
		}
		kafkaCluster.Spec.Envs = []corev1.EnvVar{
			{
				Name:  "ENVVAR1",
				Value: "VALUE1",
			},
			{
				Name:  "ENVVAR2+",
				Value: "VALUE1",
			},
		}

		// use the kafkaCluster above as a blueprint for creating a KafkaCluster under KRaft mode
		kafkaClusterKRaft = kafkaCluster.DeepCopy()
		kafkaClusterKRaft.Spec.KRaftMode = true
		kafkaClusterKRaft.Spec.Brokers = createMinimalKRaftBrokers()
		kafkaClusterKRaft.Name = fmt.Sprintf("kafkacluster-kraft-%d", count)
	})

	JustBeforeEach(func(ctx SpecContext) {
		By("creating namespace " + namespace)
		err := k8sClient.Create(ctx, namespaceObj)
		Expect(err).NotTo(HaveOccurred())

		By("creating kafka cluster object " + kafkaCluster.Name + " in namespace " + namespace)
		err = k8sClient.Create(ctx, kafkaCluster)
		Expect(err).NotTo(HaveOccurred())

		// assign host to envoy LB
		envoyLBService := &corev1.Service{}
		Eventually(ctx, func() error {
			return k8sClient.Get(ctx, types.NamespacedName{
				Name:      loadBalancerServiceName,
				Namespace: namespace,
			}, envoyLBService)
		}, 5*time.Second, 100*time.Millisecond).Should(Succeed())

		envoyLBService.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{
			Hostname: externalListenerHostName,
		}}
		err = k8sClient.Status().Update(ctx, envoyLBService)
		Expect(err).NotTo(HaveOccurred())

		waitForClusterRunningState(ctx, kafkaCluster, namespace)

		/* same tests for KRaft mode */
		By("creating kafka cluster object under KRaft mode " + kafkaClusterKRaft.Name + " in namespace " + namespace)
		err = k8sClient.Create(ctx, kafkaClusterKRaft)
		Expect(err).NotTo(HaveOccurred())

		envoyLBServiceKRaft := &corev1.Service{}
		Eventually(ctx, func() error {
			return k8sClient.Get(ctx, types.NamespacedName{
				Name:      loadBalancerServiceNameKRaft,
				Namespace: namespace,
			}, envoyLBServiceKRaft)
		}, 5*time.Second, 100*time.Millisecond).Should(Succeed())

		envoyLBServiceKRaft.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{
			Hostname: externalListenerHostNameKRaft,
		}}
		err = k8sClient.Status().Update(ctx, envoyLBServiceKRaft)
		Expect(err).NotTo(HaveOccurred())
		waitForClusterRunningState(ctx, kafkaClusterKRaft, namespace)
	})

	JustAfterEach(func(ctx SpecContext) {
		// in the tests the CC topic might not get deleted

		By("deleting Kafka cluster object " + kafkaCluster.Name + " in namespace " + namespace)
		err := k8sClient.Delete(ctx, kafkaCluster)
		Expect(err).NotTo(HaveOccurred())

		By("deleting Kafka cluster object under KRaft mode " + kafkaClusterKRaft.Name + " in namespace " + kafkaClusterKRaft.Namespace)
		err = k8sClient.Delete(ctx, kafkaClusterKRaft)
		Expect(err).NotTo(HaveOccurred())

		kafkaCluster = nil
		kafkaClusterKRaft = nil

	})
	When("using default configuration", func() {
		BeforeEach(func() {
			loadBalancerServiceName = fmt.Sprintf("envoy-loadbalancer-test-%s", kafkaCluster.Name)
			externalListenerHostName = testHostName

			loadBalancerServiceNameKRaft = fmt.Sprintf("envoy-loadbalancer-test-%s", kafkaClusterKRaft.Name)
			externalListenerHostNameKRaft = testHostName
		})
		It("reconciles objects for ZooKeeper and KRaft clusters", func(ctx SpecContext) {
			for _, cluster := range []*v1beta1.KafkaCluster{kafkaCluster, kafkaClusterKRaft} {
				By("checking reconciled objects for " + cluster.Name)
				expectEnvoy(ctx, cluster, envoyIngress{Name: "test", Brokers: envoyBrokers(cluster)})
				expectKafkaMonitoring(ctx, cluster)
				expectCruiseControlMonitoring(ctx, cluster)
				expectKafka(ctx, cluster, count)
				expectCruiseControl(ctx, cluster)
			}
		})
	})
	When("configuring Kafka cluster in KRaft mode with CLUSTER_ID env var", func() {
		BeforeEach(func() {
			loadBalancerServiceName = fmt.Sprintf("envoy-loadbalancer-test-%s", kafkaCluster.Name)
			externalListenerHostName = testHostName

			loadBalancerServiceNameKRaft = fmt.Sprintf("envoy-loadbalancer-test-%s", kafkaClusterKRaft.Name)
			externalListenerHostNameKRaft = testHostName
			kafkaClusterKRaft.Spec.Envs = append(kafkaClusterKRaft.Spec.Envs, corev1.EnvVar{
				Name:  "CLUSTER_ID",
				Value: "test-cluster-id",
			})
		})

		It("should reconciles objects properly", func(ctx SpecContext) {
			expectKafka(ctx, kafkaClusterKRaft, count)
		})
	})
	When("configuring one ingress envoy controller config inside the external listener without bindings", func() {
		BeforeEach(func() {
			testExternalListener := kafkaCluster.Spec.ListenersConfig.ExternalListeners[0]
			testExternalListener.Config = &v1beta1.Config{
				DefaultIngressConfig: "az1",
				IngressConfig: map[string]v1beta1.IngressConfig{
					"az1": {EnvoyConfig: &v1beta1.EnvoyConfig{
						Annotations: map[string]string{"zone": "az1"},
					}},
				},
			}
			kafkaCluster.Spec.ListenersConfig.ExternalListeners[0] = testExternalListener
			loadBalancerServiceName = fmt.Sprintf("envoy-loadbalancer-test-az1-%s", kafkaCluster.Name)
			externalListenerHostName = lbIngressHostName

			// use the kafkaCluster above as a blueprint for creating a KafkaCluster under KRaft mode
			testExternalListenerKRaft := kafkaClusterKRaft.Spec.ListenersConfig.ExternalListeners[0]
			testExternalListenerKRaft.Config = &v1beta1.Config{
				DefaultIngressConfig: "az1",
				IngressConfig: map[string]v1beta1.IngressConfig{
					"az1": {EnvoyConfig: &v1beta1.EnvoyConfig{
						Annotations: map[string]string{"zone": "az1"},
					}},
				},
			}
			kafkaClusterKRaft.Spec.ListenersConfig.ExternalListeners[0] = testExternalListenerKRaft
			loadBalancerServiceNameKRaft = fmt.Sprintf("envoy-loadbalancer-test-az1-%s", kafkaClusterKRaft.Name)
			externalListenerHostNameKRaft = lbIngressHostName
		})
		It("should reconcile object properly", func(ctx SpecContext) {
			expectDefaultBrokerSettingsForExternalListenerBinding(ctx, kafkaCluster, count)
			expectEnvoy(ctx, kafkaCluster, envoyIngress{Name: "test-az1", Brokers: envoyBrokers(kafkaCluster)})

			expectDefaultBrokerSettingsForExternalListenerBinding(ctx, kafkaClusterKRaft, count)
			expectEnvoy(ctx, kafkaClusterKRaft, envoyIngress{Name: "test-az1", Brokers: envoyBrokers(kafkaClusterKRaft)})
		})
	})
	When("configuring two ingress envoy controller config inside the external listener without bindings", func() {
		BeforeEach(func() {
			testExternalListener := kafkaCluster.Spec.ListenersConfig.ExternalListeners[0]
			testExternalListener.Config = &v1beta1.Config{
				DefaultIngressConfig: "az1",
				IngressConfig: map[string]v1beta1.IngressConfig{
					"az1": {EnvoyConfig: &v1beta1.EnvoyConfig{
						Annotations: map[string]string{"zone": "az1"},
					},
					},
					"az2": {EnvoyConfig: &v1beta1.EnvoyConfig{
						Annotations: map[string]string{"zone": "az2"},
					},
					},
				},
			}
			kafkaCluster.Spec.ListenersConfig.ExternalListeners[0] = testExternalListener
			loadBalancerServiceName = fmt.Sprintf("envoy-loadbalancer-test-az1-%s", kafkaCluster.Name)
			externalListenerHostName = lbIngressHostName

			// KRaft
			testExternalListenerKRaft := kafkaClusterKRaft.Spec.ListenersConfig.ExternalListeners[0]
			testExternalListenerKRaft.Config = &v1beta1.Config{
				DefaultIngressConfig: "az1",
				IngressConfig: map[string]v1beta1.IngressConfig{
					"az1": {EnvoyConfig: &v1beta1.EnvoyConfig{
						Annotations: map[string]string{"zone": "az1"},
					},
					},
					"az2": {EnvoyConfig: &v1beta1.EnvoyConfig{
						Annotations: map[string]string{"zone": "az2"},
					},
					},
				},
			}
			kafkaClusterKRaft.Spec.ListenersConfig.ExternalListeners[0] = testExternalListenerKRaft
			loadBalancerServiceNameKRaft = fmt.Sprintf("envoy-loadbalancer-test-az1-%s", kafkaClusterKRaft.Name)
			externalListenerHostNameKRaft = lbIngressHostName
		})
		It("should reconcile object properly", func(ctx SpecContext) {
			expectDefaultBrokerSettingsForExternalListenerBinding(ctx, kafkaCluster, count)
			expectEnvoy(ctx, kafkaCluster, envoyIngress{Name: "test-az1", Brokers: envoyBrokers(kafkaCluster)})

			expectDefaultBrokerSettingsForExternalListenerBinding(ctx, kafkaClusterKRaft, count)
			expectEnvoy(ctx, kafkaClusterKRaft, envoyIngress{Name: "test-az1", Brokers: envoyBrokers(kafkaClusterKRaft)})
		})
	})
	When("configuring two ingress envoy controller config inside the external listener without using the default", func() {
		BeforeEach(func() {
			testExternalListener := kafkaCluster.Spec.ListenersConfig.ExternalListeners[0]
			testExternalListener.Config = &v1beta1.Config{
				DefaultIngressConfig: "az1",
				IngressConfig: map[string]v1beta1.IngressConfig{
					"az1": {EnvoyConfig: &v1beta1.EnvoyConfig{
						Annotations: map[string]string{"zone": "az1"},
					},
					},
					"az2": {EnvoyConfig: &v1beta1.EnvoyConfig{
						Annotations: map[string]string{"zone": "az2"},
					},
					},
				},
			}
			kafkaCluster.Spec.ListenersConfig.ExternalListeners[0] = testExternalListener
			defaultBrokerConfig := kafkaCluster.Spec.BrokerConfigGroups["default"]
			defaultBrokerConfig.BrokerIngressMapping = []string{"az2"}
			kafkaCluster.Spec.BrokerConfigGroups["default"] = defaultBrokerConfig
			loadBalancerServiceName = fmt.Sprintf("envoy-loadbalancer-test-az2-%s", kafkaCluster.Name)
			externalListenerHostName = "external.az2.host.com"

			// KRaft
			testExternalListenerKRaft := kafkaClusterKRaft.Spec.ListenersConfig.ExternalListeners[0]
			testExternalListenerKRaft.Config = &v1beta1.Config{
				DefaultIngressConfig: "az1",
				IngressConfig: map[string]v1beta1.IngressConfig{
					"az1": {EnvoyConfig: &v1beta1.EnvoyConfig{
						Annotations: map[string]string{"zone": "az1"},
					},
					},
					"az2": {EnvoyConfig: &v1beta1.EnvoyConfig{
						Annotations: map[string]string{"zone": "az2"},
					},
					},
				},
			}
			kafkaClusterKRaft.Spec.ListenersConfig.ExternalListeners[0] = testExternalListenerKRaft
			defaultBrokerConfigKRaft := kafkaClusterKRaft.Spec.BrokerConfigGroups["default"]
			defaultBrokerConfigKRaft.BrokerIngressMapping = []string{"az2"}
			kafkaClusterKRaft.Spec.BrokerConfigGroups["default"] = defaultBrokerConfigKRaft
			loadBalancerServiceNameKRaft = fmt.Sprintf("envoy-loadbalancer-test-az2-%s", kafkaClusterKRaft.Name)
			externalListenerHostNameKRaft = "external.az2.host.com"
		})
		It("should reconcile object properly", func(ctx SpecContext) {
			expectEnvoy(ctx, kafkaCluster, envoyIngress{Name: "test-az2", Brokers: envoyBrokers(kafkaCluster)})
			expectEnvoy(ctx, kafkaClusterKRaft, envoyIngress{Name: "test-az2", Brokers: envoyBrokers(kafkaClusterKRaft)})
		})
	})
})

var _ = Describe("KafkaCluster with two config external listener", func() {
	var (
		count             uint64 = 0
		namespace         string
		namespaceObj      *corev1.Namespace
		kafkaCluster      *v1beta1.KafkaCluster
		kafkaClusterKRaft *v1beta1.KafkaCluster
	)

	BeforeEach(func() {
		atomic.AddUint64(&count, 1)

		namespace = fmt.Sprintf("kafkaconfigtest-%v", count)
		namespaceObj = &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
			},
		}

		kafkaCluster = createMinimalKafkaClusterCR(fmt.Sprintf("kafkacluster-%d", count), namespace)
		kafkaCluster.Spec.ListenersConfig.ExternalListeners[0].HostnameOverride = ""
		kafkaCluster.Spec.EnvoyConfig.EnableHealthCheckHttp10 = true
		testExternalListener := kafkaCluster.Spec.ListenersConfig.ExternalListeners[0]
		testExternalListener.Config = &v1beta1.Config{
			DefaultIngressConfig: "az2",
			IngressConfig: map[string]v1beta1.IngressConfig{
				"az1": {EnvoyConfig: &v1beta1.EnvoyConfig{
					Annotations: map[string]string{"zone": "az1"},
				},
				},
				"az2": {EnvoyConfig: &v1beta1.EnvoyConfig{
					Annotations: map[string]string{"zone": "az2"},
				},
				},
			},
		}
		kafkaCluster.Spec.ListenersConfig.ExternalListeners[0] = testExternalListener

		// use the kafkaCluster above as a blueprint for creating a KafkaCluster under KRaft mode
		kafkaClusterKRaft = kafkaCluster.DeepCopy()
		kafkaClusterKRaft.Spec.KRaftMode = true
		kafkaClusterKRaft.Spec.Brokers = createMinimalKRaftBrokers()
		kafkaClusterKRaft.Name = fmt.Sprintf("kafkacluster-kraft-%d", count)
	})

	JustBeforeEach(func(ctx SpecContext) {
		By("creating namespace " + namespace)
		err := k8sClient.Create(ctx, namespaceObj)
		Expect(err).NotTo(HaveOccurred())

		By("creating kafka cluster object " + kafkaCluster.Name + " in namespace " + namespace)
		err = k8sClient.Create(ctx, kafkaCluster)
		Expect(err).NotTo(HaveOccurred())

		// assign host to envoy LB
		envoyLBService := &corev1.Service{}
		Eventually(ctx, func() error {
			return k8sClient.Get(ctx, types.NamespacedName{
				Name:      fmt.Sprintf("envoy-loadbalancer-test-az1-%s", kafkaCluster.Name),
				Namespace: namespace,
			}, envoyLBService)
		}, 5*time.Second, 100*time.Millisecond).Should(Succeed())

		envoyLBService.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{
			Hostname: "external.az1.host.com",
		}}

		// logf.Log.V(-1).Info("envoy service updated", "spec", envoyLBService)
		err = k8sClient.Status().Update(ctx, envoyLBService)
		Expect(err).NotTo(HaveOccurred())

		envoyLBService = &corev1.Service{}
		Eventually(ctx, func() error {
			return k8sClient.Get(ctx, types.NamespacedName{
				Name:      fmt.Sprintf("envoy-loadbalancer-test-az2-%s", kafkaCluster.Name),
				Namespace: namespace,
			}, envoyLBService)
		}, 5*time.Second, 100*time.Millisecond).Should(Succeed())

		envoyLBService.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{
			Hostname: "external.az2.host.com",
		}}

		// logf.Log.V(-1).Info("envoy service updated", "spec", envoyLBService)
		err = k8sClient.Status().Update(ctx, envoyLBService)
		Expect(err).NotTo(HaveOccurred())

		waitForClusterRunningState(ctx, kafkaCluster, namespace)

		/* same tests for KRaft mode */

		By("creating kafka cluster object in KRaft mode " + kafkaClusterKRaft.Name + " in namespace " + namespace)
		err = k8sClient.Create(ctx, kafkaClusterKRaft)
		Expect(err).NotTo(HaveOccurred())

		envoyLBServiceKRaft := &corev1.Service{}
		Eventually(ctx, func() error {
			return k8sClient.Get(ctx, types.NamespacedName{
				Name:      fmt.Sprintf("envoy-loadbalancer-test-az1-%s", kafkaClusterKRaft.Name),
				Namespace: namespace,
			}, envoyLBServiceKRaft)
		}, 5*time.Second, 100*time.Millisecond).Should(Succeed())

		envoyLBServiceKRaft.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{
			Hostname: "external.az1.host.com",
		}}
		err = k8sClient.Status().Update(ctx, envoyLBServiceKRaft)
		Expect(err).NotTo(HaveOccurred())

		envoyLBServiceKRaft = &corev1.Service{}
		Eventually(ctx, func() error {
			return k8sClient.Get(ctx, types.NamespacedName{
				Name:      fmt.Sprintf("envoy-loadbalancer-test-az2-%s", kafkaClusterKRaft.Name),
				Namespace: namespace,
			}, envoyLBServiceKRaft)
		}, 5*time.Second, 100*time.Millisecond).Should(Succeed())

		envoyLBServiceKRaft.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{
			Hostname: "external.az2.host.com",
		}}
		err = k8sClient.Status().Update(ctx, envoyLBServiceKRaft)
		Expect(err).NotTo(HaveOccurred())

		waitForClusterRunningState(ctx, kafkaClusterKRaft, namespace)
	})
	JustAfterEach(func(ctx SpecContext) {
		defer func() {
			if r := recover(); r != nil {
				fmt.Printf("Recovered from panic in JustAfterEach: %v\n", r)
				debug.PrintStack()
			}
		}()
	})
	JustAfterEach(func(ctx SpecContext) {
		// in the tests the CC topic might not get deleted

		By("deleting Kafka cluster object " + kafkaCluster.Name + " in namespace " + namespace)
		err := k8sClient.Delete(ctx, kafkaCluster)
		Expect(err).NotTo(HaveOccurred())

		kafkaCluster = nil
	})

	When("configuring two ingress envoy controller config inside the external listener using both as bindings", func() {
		BeforeEach(func() {
			defer func() {
				if r := recover(); r != nil {
					fmt.Printf("Recovered from panic in BeforeEach: %v\n", r)
					debug.PrintStack()
				}
			}()
			kafkaCluster.Spec.Brokers[0].BrokerConfig = &v1beta1.BrokerConfig{BrokerIngressMapping: []string{"az1"}}
			kafkaCluster.Spec.Brokers[1].BrokerConfig = &v1beta1.BrokerConfig{BrokerIngressMapping: []string{"az2"}}

			/* same tests for KafkaCluster in KRaft mode */
			kafkaClusterKRaft.Spec.Brokers[0].BrokerConfig.BrokerIngressMapping = []string{"az1"}
			kafkaClusterKRaft.Spec.Brokers[1].BrokerConfig.BrokerIngressMapping = []string{"az2"}
		})
		It("should reconcile object properly", func(ctx SpecContext) {
			expectEnvoy(ctx, kafkaCluster, envoyIngress{Name: "test-az1", Brokers: []int32{0}, HTTP10: true})
			expectEnvoy(ctx, kafkaCluster, envoyIngress{Name: "test-az2", Brokers: []int32{1, 2}, HTTP10: true})
			expectBrokerConfigmapForAz1ExternalListener(ctx, kafkaCluster, count)
			expectBrokerConfigmapForAz2ExternalListener(ctx, kafkaCluster, count)

			expectEnvoy(ctx, kafkaClusterKRaft, envoyIngress{Name: "test-az1", Brokers: []int32{0}, HTTP10: true})
			expectEnvoy(ctx, kafkaClusterKRaft, envoyIngress{Name: "test-az2", Brokers: []int32{2}, HTTP10: true})
			expectBrokerConfigmapForAz1ExternalListener(ctx, kafkaClusterKRaft, count)
			expectBrokerConfigmapForAz2ExternalListener(ctx, kafkaClusterKRaft, count)
		})
	})
})

var _ = Describe("KafkaCluster with two config external listener and tls", func() {
	var (
		count        uint64 = 0
		namespace    string
		namespaceObj *corev1.Namespace
		kafkaCluster *v1beta1.KafkaCluster
	)

	BeforeEach(func() {
		atomic.AddUint64(&count, 1)

		namespace = fmt.Sprintf("kafkatlsconfigtest-%v", count)
		namespaceObj = &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
			},
		}

		kafkaCluster = createMinimalKafkaClusterCR(fmt.Sprintf("kafkaclustertls-%d", count), namespace)
		kafkaCluster.Spec.ListenersConfig.ExternalListeners[0].HostnameOverride = ""
		testExternalListener := kafkaCluster.Spec.ListenersConfig.ExternalListeners[0]
		testExternalListener.ExternalStartingPort = -1
		testExternalListener.TLSSecretName = "tls-secret"
		testExternalListener.Config = &v1beta1.Config{
			DefaultIngressConfig: "az2",
			IngressConfig: map[string]v1beta1.IngressConfig{
				"az1": {
					EnvoyConfig: &v1beta1.EnvoyConfig{
						Annotations:            map[string]string{"zone": "az1"},
						BrokerHostnameTemplate: "broker-%id",
					},
					IngressServiceSettings: v1beta1.IngressServiceSettings{
						HostnameOverride: "all-brokers-az1",
					},
				},
				"az2": {
					EnvoyConfig: &v1beta1.EnvoyConfig{
						Annotations:            map[string]string{"zone": "az2"},
						BrokerHostnameTemplate: "broker-%id",
					},
					IngressServiceSettings: v1beta1.IngressServiceSettings{
						HostnameOverride: "all-brokers-az2",
					},
				},
			},
		}
		kafkaCluster.Spec.ListenersConfig.ExternalListeners[0] = testExternalListener
	})
	JustBeforeEach(func(ctx SpecContext) {
		By("creating namespace " + namespace)
		err := k8sClient.Create(ctx, namespaceObj)
		Expect(err).NotTo(HaveOccurred())

		By("creating kafka cluster object " + kafkaCluster.Name + " in namespace " + namespace)
		err = k8sClient.Create(ctx, kafkaCluster)
		Expect(err).NotTo(HaveOccurred())

		waitForClusterRunningState(ctx, kafkaCluster, namespace)
	})
	JustAfterEach(func(ctx SpecContext) {
		By("deleting Kafka cluster object " + kafkaCluster.Name + " in namespace " + namespace)
		err := k8sClient.Delete(ctx, kafkaCluster)
		Expect(err).NotTo(HaveOccurred())

		kafkaCluster = nil
	})
	When("configuring two ingress envoy controller config inside the external listener using both as bindings", func() {
		BeforeEach(func() {
			kafkaCluster.Spec.Brokers[0].BrokerConfig = &v1beta1.BrokerConfig{BrokerIngressMapping: []string{"az1"}}
			kafkaCluster.Spec.Brokers[1].BrokerConfig = &v1beta1.BrokerConfig{BrokerIngressMapping: []string{"az2"}}
		})
		It("should reconcile object properly", func(ctx SpecContext) {
			expectEnvoy(ctx, kafkaCluster, envoyIngress{Name: "test-az1", Brokers: []int32{0}, TLS: true, AnycastHost: "all-brokers-az1"})
			expectEnvoy(ctx, kafkaCluster, envoyIngress{Name: "test-az2", Brokers: []int32{1, 2}, TLS: true, AnycastHost: "all-brokers-az2"})
			expectBrokerConfigmapForAz1ExternalListenerTls(kafkaCluster, count)
			expectBrokerConfigmapForAz2ExternalListenerTls(kafkaCluster, count)
		})
	})
})

var _ = Describe("KafkaCluster broker pod status-only recovery", func() {
	var (
		count        uint64 = 0
		namespace    string
		namespaceObj *corev1.Namespace
		kafkaCluster *v1beta1.KafkaCluster
	)

	BeforeEach(func() {
		atomic.AddUint64(&count, 1)

		namespace = fmt.Sprintf("kafkacluster-recovery-%v", count)
		namespaceObj = &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
			},
		}
		kafkaCluster = createMinimalKafkaClusterCR(fmt.Sprintf("kafkacluster-recovery-%d", count), namespace)
	})

	JustBeforeEach(func(ctx SpecContext) {
		By("creating namespace " + namespace)
		Expect(k8sClient.Create(ctx, namespaceObj)).To(Succeed())

		By("creating kafka cluster object " + kafkaCluster.Name + " in namespace " + namespace)
		Expect(k8sClient.Create(ctx, kafkaCluster)).To(Succeed())

		waitForClusterRunningState(ctx, kafkaCluster, namespace)
	})

	JustAfterEach(func(ctx SpecContext) {
		By("deleting Kafka cluster object " + kafkaCluster.Name + " in namespace " + namespace)
		Expect(k8sClient.Delete(ctx, kafkaCluster)).To(Succeed())
		kafkaCluster = nil
	})

	It("reconciles to Running again when a degraded cluster is found healthy", func(ctx SpecContext) {
		setState := func(state v1beta1.ClusterState) {
			Eventually(ctx, func() error {
				current := &v1beta1.KafkaCluster{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(kafkaCluster), current); err != nil {
					return err
				}
				current.Status.State = state
				return k8sClient.Status().Update(ctx, current)
			}, 5*time.Second, 100*time.Millisecond).Should(Succeed())
		}

		By("writing the states that the health check writes: degraded, then healthy again")
		setState(v1beta1.KafkaClusterDegraded)
		setState(v1beta1.KafkaClusterReconciling)

		waitForClusterRunningState(ctx, kafkaCluster, namespace)
	})

	It("recreates a broker after a status-only container termination", func(ctx SpecContext) {
		selector := client.MatchingLabels{
			v1beta1.AppLabelKey:      "kafka",
			v1beta1.KafkaCRLabelKey:  kafkaCluster.Name,
			v1beta1.BrokerIdLabelKey: "0",
		}
		var pods corev1.PodList
		Expect(k8sClient.List(ctx, &pods, client.InNamespace(namespace), selector)).To(Succeed())
		Expect(pods.Items).To(HaveLen(1))
		broker := &pods.Items[0]
		originalUID := broker.UID

		By("transitioning the Pod to Running first so the subsequent termination update does not change Phase")
		broker.Status.Phase = corev1.PodRunning
		Expect(k8sClient.Status().Update(ctx, broker)).To(Succeed())
		Consistently(ctx, func(g Gomega) {
			var current corev1.PodList
			g.Expect(k8sClient.List(ctx, &current, client.InNamespace(namespace), selector)).To(Succeed())
			g.Expect(current.Items).To(HaveLen(1))
			g.Expect(current.Items[0].UID).To(Equal(originalUID))
		}, 1*time.Second, 200*time.Millisecond).Should(Succeed())

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(broker), broker)).To(Succeed())
		Expect(broker.Status.Phase).To(Equal(corev1.PodRunning))

		By("reporting container termination through the Pod status subresource while Phase stays Running")
		broker.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name:  "kafka",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137}},
		}}
		Expect(k8sClient.Status().Update(ctx, broker)).To(Succeed())

		Eventually(ctx, func(g Gomega) {
			var current corev1.PodList
			g.Expect(k8sClient.List(ctx, &current, client.InNamespace(namespace), selector)).To(Succeed())
			g.Expect(current.Items).To(HaveLen(1))
			g.Expect(current.Items[0].UID).NotTo(Equal(originalUID))
		}, 15*time.Second, 200*time.Millisecond).Should(Succeed())
	})

	It("recreates a broker after a status-only eviction without container statuses", func(ctx SpecContext) {
		selector := client.MatchingLabels{
			v1beta1.AppLabelKey:      "kafka",
			v1beta1.KafkaCRLabelKey:  kafkaCluster.Name,
			v1beta1.BrokerIdLabelKey: "0",
		}
		var pods corev1.PodList
		Expect(k8sClient.List(ctx, &pods, client.InNamespace(namespace), selector)).To(Succeed())
		Expect(pods.Items).To(HaveLen(1))
		broker := &pods.Items[0]
		originalUID := broker.UID

		By("reporting eviction through the Pod status subresource")
		broker.Status.Phase = corev1.PodFailed
		broker.Status.Reason = "Evicted"
		Expect(k8sClient.Status().Update(ctx, broker)).To(Succeed())

		Eventually(ctx, func(g Gomega) {
			var current corev1.PodList
			g.Expect(k8sClient.List(ctx, &current, client.InNamespace(namespace), selector)).To(Succeed())
			g.Expect(current.Items).To(HaveLen(1))
			g.Expect(current.Items[0].UID).NotTo(Equal(originalUID))
		}, 15*time.Second, 200*time.Millisecond).Should(Succeed())
	})
})

func expectKafkaMonitoring(ctx context.Context, kafkaCluster *v1beta1.KafkaCluster) {
	configMap := corev1.ConfigMap{}
	configMapName := fmt.Sprintf("%s-kafka-jmx-exporter", kafkaCluster.Name)
	Eventually(ctx, func() error {
		err := k8sClient.Get(ctx, types.NamespacedName{Name: configMapName, Namespace: kafkaCluster.Namespace}, &configMap)
		return err
	}).Should(Succeed())

	Expect(configMap.Labels).To(And(HaveKeyWithValue(v1beta1.AppLabelKey, "kafka-jmx"), HaveKeyWithValue(v1beta1.KafkaCRLabelKey, kafkaCluster.Name)))
	Expect(configMap.Data).To(HaveKeyWithValue("config.yaml", Not(BeEmpty())))
}

func expectCruiseControlMonitoring(ctx context.Context, kafkaCluster *v1beta1.KafkaCluster) {
	configMap := corev1.ConfigMap{}
	configMapName := fmt.Sprintf("%s-cc-jmx-exporter", kafkaCluster.Name)
	Eventually(ctx, func() error {
		err := k8sClient.Get(ctx, types.NamespacedName{Name: configMapName, Namespace: kafkaCluster.Namespace}, &configMap)
		return err
	}).Should(Succeed())

	Expect(configMap.Labels).To(And(HaveKeyWithValue(v1beta1.AppLabelKey, "cruisecontrol-jmx"), HaveKeyWithValue(v1beta1.KafkaCRLabelKey, kafkaCluster.Name)))
	Expect(configMap.Data).To(HaveKeyWithValue("config.yaml", kafkaCluster.Spec.MonitoringConfig.CCJMXExporterConfig))
}

func createMinimalKRaftBrokers() []v1beta1.Broker {
	return []v1beta1.Broker{
		{
			Id: int32(0),
			BrokerConfig: &v1beta1.BrokerConfig{
				Roles: []string{"broker"},
			},
			BrokerConfigGroup: defaultBrokerConfigGroup,
		},
		{
			Id: int32(1),
			BrokerConfig: &v1beta1.BrokerConfig{
				Roles: []string{"controller"},
			},
			BrokerConfigGroup: defaultBrokerConfigGroup,
		},
		{
			Id: int32(2),
			BrokerConfig: &v1beta1.BrokerConfig{
				Roles: []string{"controller", "broker"},
			},
			BrokerConfigGroup: defaultBrokerConfigGroup},
	}
}
