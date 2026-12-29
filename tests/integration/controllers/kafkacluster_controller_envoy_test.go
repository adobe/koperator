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
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"text/template"

	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

// The complete configuration of Envoy, so that each change of it shows up in a test.
//
//go:embed testdata/envoy.yaml.tmpl
var envoyConfigTemplate string

// envoyIngress is what the tests expect of the Envoy for one ingress configuration of an external listener.
type envoyIngress struct {
	Name        string // listener, or listener and ingress configuration
	Brokers     []int32
	HTTP10      bool
	TLS         bool   // all brokers share one port, and Envoy selects the broker by the SNI host name
	AnycastHost string // SNI host name of all brokers
}

func (e envoyIngress) config(cluster *v1beta1.KafkaCluster) string {
	var out bytes.Buffer
	Expect(template.Must(template.New("envoy.yaml").Funcs(template.FuncMap{
		"port": envoyBrokerPort,
		"host": func(broker any) string {
			return fmt.Sprintf("%s-%v.%s.svc.%s", cluster.Name, broker, cluster.Namespace, cluster.Spec.GetKubernetesClusterDomain())
		},
		"dict": func(chain, upstream, stat string) map[string]string {
			return map[string]string{"chain": chain, "cluster": upstream, "stat": stat}
		},
	}).Parse(envoyConfigTemplate)).Execute(&out, e)).To(Succeed())
	return out.String()
}

func envoyBrokerPort(broker int32) int32 { return 19090 + broker }

// envoyBrokers returns the brokers that clients can connect to: broker 1 of the KRaft clusters is only a controller.
func envoyBrokers(cluster *v1beta1.KafkaCluster) []int32 {
	if cluster.Spec.KRaftMode {
		return []int32{0, 2}
	}
	return []int32{0, 1, 2}
}

func expectEnvoyIngressLabels(labels map[string]string, eListenerName, crName string) {
	Expect(labels).To(HaveKeyWithValue(v1beta1.AppLabelKey, "envoyingress"))
	Expect(labels).To(HaveKeyWithValue("eListenerName", eListenerName))
	Expect(labels).To(HaveKeyWithValue(v1beta1.KafkaCRLabelKey, crName))
}

func expectEnvoy(ctx context.Context, cluster *v1beta1.KafkaCluster, want envoyIngress) {
	get := func(name string, object client.Object) {
		Eventually(ctx, func() error {
			return k8sClient.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: name}, object)
		}).Should(Succeed())
		expectEnvoyIngressLabels(object.GetLabels(), want.Name, cluster.Name)
	}
	configName := fmt.Sprintf("envoy-config-%s-%s", want.Name, cluster.Name)
	health, admin := cluster.Spec.EnvoyConfig.GetEnvoyHealthCheckPort(), cluster.Spec.EnvoyConfig.GetEnvoyAdminPort()

	servicePort := func(name string, port int32, target intstr.IntOrString) corev1.ServicePort {
		return corev1.ServicePort{Name: name, Protocol: corev1.ProtocolTCP, Port: port, TargetPort: target}
	}
	containerPort := func(name string, port int32) corev1.ContainerPort {
		return corev1.ContainerPort{Name: name, Protocol: corev1.ProtocolTCP, ContainerPort: port}
	}
	var servicePorts []corev1.ServicePort
	containerPorts := []corev1.ContainerPort{
		containerPort("tcp-all-broker", 29092), containerPort("tcp-admin", admin), containerPort("tcp-health", health),
	}
	if !want.TLS {
		for _, broker := range want.Brokers {
			name, port := fmt.Sprintf("broker-%d", broker), envoyBrokerPort(broker)
			servicePorts = append(servicePorts, servicePort(name, port, intstr.FromInt32(port)))
			containerPorts = append(containerPorts, containerPort(name, port))
		}
	}
	servicePorts = append(servicePorts,
		servicePort("tcp-all-broker", 29092, intstr.FromString("tcp-all-broker")),
		servicePort("tcp-health", health, intstr.FromInt32(health)),
		servicePort("tcp-admin", admin, intstr.FromInt32(admin)))

	var loadBalancer corev1.Service
	get(fmt.Sprintf("envoy-loadbalancer-%s-%s", want.Name, cluster.Name), &loadBalancer)
	Expect(loadBalancer.Spec.Type).To(Equal(corev1.ServiceTypeLoadBalancer))
	Expect(loadBalancer.Spec.Selector).To(Equal(map[string]string{
		v1beta1.AppLabelKey:     "envoyingress",
		"eListenerName":         want.Name,
		v1beta1.KafkaCRLabelKey: cluster.Name,
	}))
	for i := range loadBalancer.Spec.Ports {
		loadBalancer.Spec.Ports[i].NodePort = 0 // from the API server
	}
	Expect(loadBalancer.Spec.Ports).To(Equal(servicePorts))

	var configMap corev1.ConfigMap
	get(configName, &configMap)
	Expect(configMap.Data).To(HaveKeyWithValue("envoy.yaml", want.config(cluster)))

	var deployment appsv1.Deployment
	get(fmt.Sprintf("envoy-%s-%s", want.Name, cluster.Name), &deployment)
	Expect(deployment.Spec.Selector).NotTo(BeNil())
	expectEnvoyIngressLabels(deployment.Spec.Selector.MatchLabels, want.Name, cluster.Name)
	Expect(deployment.Spec.Replicas).To(HaveValue(BeEquivalentTo(1)))
	expectEnvoyIngressLabels(deployment.Spec.Template.Labels, want.Name, cluster.Name)
	for key, value := range cluster.Spec.EnvoyConfig.Annotations {
		Expect(deployment.Annotations).To(HaveKeyWithValue(key, value))
		Expect(deployment.Spec.Template.Annotations).To(HaveKeyWithValue(key, value))
	}
	templateSpec := deployment.Spec.Template.Spec
	Expect(templateSpec.ServiceAccountName).To(Equal("default"))
	Expect(templateSpec.Containers).To(HaveLen(1))
	container := templateSpec.Containers[0]
	Expect(container.Name).To(Equal("envoy"))
	Expect(container.Image).To(Equal(v1beta1.DefaultEnvoyImage))
	Expect(container.Ports).To(ConsistOf(containerPorts))
	mounts := []corev1.VolumeMount{{Name: configName, ReadOnly: true, MountPath: "/etc/envoy"}}
	if want.TLS {
		mounts = append(mounts, corev1.VolumeMount{Name: "certificate", ReadOnly: true, MountPath: "/certs"})
	}
	Expect(container.VolumeMounts).To(ConsistOf(mounts))
	limits := corev1.ResourceList{"cpu": resource.MustParse("100m"), "memory": resource.MustParse("100Mi")}
	Expect(container.Resources).To(Equal(corev1.ResourceRequirements{Limits: limits, Requests: limits}))
}
