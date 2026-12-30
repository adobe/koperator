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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/gruntwork-io/terratest/modules/k8s/v2"
	ginkgo "github.com/onsi/ginkgo/v2"
	gomega "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/banzaicloud/koperator/api/v1beta1"
	envoyutils "github.com/banzaicloud/koperator/pkg/util/envoy"
)

const (
	envoyListenerName  = "external"
	envoyTLSSecretName = "envoy-tls"
	envoyPort          = int32(9097)
	envoyTestLabel     = "e2e.koperator/envoy"
	envoyReadyTimeout  = 5 * time.Minute
)

// envoyIngressConfigs are the ingress configs of the external listener. Each one has its own Envoy.
var envoyIngressConfigs = []string{"az1", "az2"}

// envoyIngressConfigOf spreads the brokers over the ingress configs.
func envoyIngressConfigOf(brokerID int32) string {
	return envoyIngressConfigs[int(brokerID)%len(envoyIngressConfigs)]
}

func envoyServiceName(ingressConfig string) string {
	return fmt.Sprintf(envoyutils.EnvoyServiceNameWithScope, envoyListenerName, ingressConfig, kafkaClusterName)
}

func inClusterHostname(service string) string {
	return fmt.Sprintf("%s.%s.svc.cluster.local", service, koperatorLocalHelmDescriptor.Namespace)
}

func envoyBrokerServiceName(brokerID string) string { return envoyListenerName + "-" + brokerID }

// addEnvoyListener gives the cluster an external listener with TLS. All brokers share one port, and Envoy finds the
// broker by the host name that the client asks for.
func addEnvoyListener(cluster *v1beta1.KafkaCluster) {
	port := envoyPort
	ingressConfigs := map[string]v1beta1.IngressConfig{}
	for _, name := range envoyIngressConfigs {
		ingressConfigs[name] = v1beta1.IngressConfig{
			IngressServiceSettings: v1beta1.IngressServiceSettings{
				HostnameOverride: inClusterHostname(envoyServiceName(name)),
				ServiceType:      corev1.ServiceTypeClusterIP,
			},
			EnvoyConfig: &v1beta1.EnvoyConfig{BrokerHostnameTemplate: inClusterHostname(envoyBrokerServiceName("%id"))},
		}
	}
	cluster.Spec.IngressController = envoyutils.IngressControllerName
	cluster.Spec.ListenersConfig.ExternalListeners = []v1beta1.ExternalListenerConfig{{
		CommonListenerSpec:   v1beta1.CommonListenerSpec{Name: envoyListenerName, Type: v1beta1.SecurityProtocolPlaintext, ContainerPort: 29095},
		ExternalStartingPort: -1,
		AnyCastPort:          &port,
		AccessMethod:         corev1.ServiceTypeLoadBalancer,
		TLSSecretName:        envoyTLSSecretName,
		Config:               &v1beta1.Config{DefaultIngressConfig: envoyIngressConfigs[0], IngressConfig: ingressConfigs},
	}}
	for i := range cluster.Spec.Brokers {
		broker := &cluster.Spec.Brokers[i]
		if broker.BrokerConfig == nil {
			broker.BrokerConfig = &v1beta1.BrokerConfig{}
		}
		broker.BrokerConfig.BrokerIngressMapping = []string{envoyIngressConfigOf(broker.Id)}
	}
}

// testMessagesThroughEnvoy checks the listener of addEnvoyListener in the namespace of the operator.
func testMessagesThroughEnvoy(brokerIDs ...int32) {
	ginkgo.When("Producing and consuming through Envoy with TLS", func() {
		options := k8s.KubectlOptions{Namespace: koperatorLocalHelmDescriptor.Namespace}
		requireEnvoyCertificateAndHostnames(options, brokerIDs...)
		requireMessagesThroughEnvoy(options, brokerIDs...)
		requireDeletingEnvoyCertificateAndHostnames(options)
	})
}

// requireEnvoyCertificateAndHostnames creates what a real cluster gets from outside: the certificate of Envoy, and a DNS
// name for each broker that leads to the Envoy of its ingress config.
func requireEnvoyCertificateAndHostnames(kubectlOptions k8s.KubectlOptions, brokerIDs ...int32) {
	ginkgo.It("Creating the certificate of Envoy and the host names of the brokers", func() {
		metadata := func(name string) metav1.ObjectMeta {
			return metav1.ObjectMeta{Name: name, Namespace: koperatorLocalHelmDescriptor.Namespace, Labels: map[string]string{envoyTestLabel: trueString}}
		}
		certificate, key, err := selfSignedCertificate(inClusterHostname("*"))
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		objects := []any{corev1.Secret{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
			ObjectMeta: metadata(envoyTLSSecretName),
			StringData: map[string]string{"ca.crt": certificate, corev1.TLSCertKey: certificate, corev1.TLSPrivateKeyKey: key},
		}}
		for _, id := range brokerIDs {
			objects = append(objects, corev1.Service{
				TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
				ObjectMeta: metadata(envoyBrokerServiceName(fmt.Sprint(id))),
				Spec: corev1.ServiceSpec{
					Type:         corev1.ServiceTypeExternalName,
					ExternalName: inClusterHostname(envoyServiceName(envoyIngressConfigOf(id))),
				},
			})
		}
		var manifest strings.Builder
		for _, object := range objects {
			raw, err := yaml.Marshal(object)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			manifest.WriteString("---\n" + string(raw))
		}
		// Not with applyK8sResourceManifestFromString: it logs the manifest, and this one has a private key.
		args := []string{"apply", "-f", "-"}
		if kubectlOptions.ContextName != "" {
			args = append(args, "--context", kubectlOptions.ContextName)
		}
		_, err = runKubectlWithStdin(kubectlOptions, manifest.String(), args...)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	})
}

func requireDeletingEnvoyCertificateAndHostnames(kubectlOptions k8s.KubectlOptions) {
	ginkgo.It("Deleting the certificate of Envoy and the host names of the brokers", func() {
		gomega.Expect(deleteK8sResource(kubectlOptions, defaultDeletionTimeout, "services,secrets", envoyTestLabel, "")).To(gomega.Succeed())
	})
}

// requireMessagesThroughEnvoy writes a message through Envoy, and reads it through each address that the cluster
// advertises: the one of each ingress config, and the one of each broker.
func requireMessagesThroughEnvoy(kubectlOptions k8s.KubectlOptions, brokerIDs ...int32) {
	requireDeployingKafkaTopic(kubectlOptions, testExternalTopicName)

	ginkgo.It("Producing and consuming a message through Envoy with TLS", func() {
		address := func(host string) string { return fmt.Sprintf("%s:%d", host, envoyPort) }
		var want []string
		for _, name := range envoyIngressConfigs {
			want = append(want, address(inClusterHostname(envoyServiceName(name))))
		}
		for _, id := range brokerIDs {
			want = append(want, address(inClusterHostname(envoyBrokerServiceName(fmt.Sprint(id)))))
		}
		gomega.Eventually(func() ([]string, error) {
			return getExternalListenerAddresses(kubectlOptions, envoyListenerName, kafkaClusterName)
		}, envoyReadyTimeout, 5*time.Second).Should(gomega.ConsistOf(want))

		// Envoy restarts when the brokers change, so give each address some time.
		message := time.Now().String()
		gomega.Eventually(func() error {
			return producingMessagesInternally(kubectlOptions, want[0], testExternalTopicName, message, envoyTLSSecretName)
		}, envoyReadyTimeout, 5*time.Second).Should(gomega.Succeed())
		for _, bootstrap := range want {
			gomega.Eventually(func() (string, error) {
				return consumingMessagesInternally(kubectlOptions, bootstrap, testExternalTopicName, envoyTLSSecretName)
			}, envoyReadyTimeout, 5*time.Second).Should(gomega.ContainSubstring(message), "through %s", bootstrap)
		}
	})

	requireDeleteKafkaTopic(kubectlOptions, testExternalTopicName)
}

// selfSignedCertificate returns a certificate that is its own CA, and its private key.
func selfSignedCertificate(dnsName string) (certificate, privateKey string, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "koperator-e2e"},
		DNSNames:              []string{dnsName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return "", "", err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})), nil
}
