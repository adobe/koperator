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

package envoy

import (
	"testing"

	clusterregv1alpha1 "github.com/cisco-open/cluster-registry-controller/api/v1alpha1"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/uuid"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/util"
)

func TestReconcileDeletesUnusedIngress(t *testing.T) {
	t.Parallel()
	meta := func(name, cluster, listener string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: "kafka", Labels: labelsForEnvoyIngress(cluster, listener)}
	}
	unused := []client.Object{
		&corev1.Service{ObjectMeta: meta("service", "test", "plain")},
		&corev1.ConfigMap{ObjectMeta: meta("config", "test", "plain-az1")},
		&appsv1.Deployment{ObjectMeta: meta("deployment", "test", "plain")},
		&policyv1.PodDisruptionBudget{ObjectMeta: meta("pdb", "test", "plain")},
	}
	remote := &corev1.Service{ObjectMeta: meta("of-another-kubernetes-cluster", "test", "plain")}
	remote.Annotations = map[string]string{clusterregv1alpha1.OwnershipAnnotation: "id"}
	kept := []client.Object{
		&corev1.Service{ObjectMeta: meta("other-listener", "test", "tls")},
		// The names of these listeners contain the name of the unused one.
		&corev1.Service{ObjectMeta: meta("similar-listener", "test", "plain2")},
		&corev1.Service{ObjectMeta: meta("similar-listener-with-dash", "test", "plain-tls")},
		&corev1.Service{ObjectMeta: meta("similar-listener-with-config", "test", "plain-tls-az1")},
		&corev1.Service{ObjectMeta: meta("other-cluster", "other", "plain")},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "no-ingress", Namespace: "kafka"}},
		remote,
	}
	for _, remove := range []bool{true, false} {
		c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(append(unused, kept...)...).Build()
		cluster := &v1beta1.KafkaCluster{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "kafka", UID: uuid.NewUUID()}}
		cluster.Spec.RemoveUnusedIngressResources = remove
		cluster.Spec.ListenersConfig.ExternalListeners = []v1beta1.ExternalListenerConfig{
			{CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "plain"}, AccessMethod: corev1.ServiceTypeNodePort},
			{CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "plain2"}, Config: &v1beta1.Config{}},
			{CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "plain_tls"}, Config: &v1beta1.Config{}},
		}

		require.NoError(t, New(c, cluster).Reconcile(logr.Discard()))
		for _, object := range unused {
			err := c.Get(t.Context(), client.ObjectKeyFromObject(object), object.DeepCopyObject().(client.Object))
			require.Equal(t, remove, apierrors.IsNotFound(err), object.GetName())
		}
		for _, object := range kept {
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(object), object.DeepCopyObject().(client.Object)), object.GetName())
		}
	}
}

// An object can be left without its Service, for example when someone deleted the Service.
func TestReconcileDeletesIngressWithoutService(t *testing.T) {
	t.Parallel()
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "deployment", Namespace: "kafka", Labels: labelsForEnvoyIngress("test", "plain")}}
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(deployment).Build()
	cluster := &v1beta1.KafkaCluster{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "kafka", UID: uuid.NewUUID()}}
	cluster.Spec.RemoveUnusedIngressResources = true
	cluster.Spec.ListenersConfig.ExternalListeners = []v1beta1.ExternalListenerConfig{
		{CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "plain"}, AccessMethod: corev1.ServiceTypeNodePort},
	}

	require.NoError(t, New(c, cluster).Reconcile(logr.Discard()))
	err := c.Get(t.Context(), client.ObjectKeyFromObject(deployment), &appsv1.Deployment{})
	require.True(t, apierrors.IsNotFound(err))
}

// The label of the ingress config az1 of the listener ext is the name of the unused listener.
func TestReconcileKeepsIngressWithLabelOfUnusedListener(t *testing.T) {
	t.Parallel()
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).Build()
	cluster := &v1beta1.KafkaCluster{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "kafka", UID: uuid.NewUUID()}}
	cluster.Spec.RemoveUnusedIngressResources = true
	cluster.Spec.Brokers = []v1beta1.Broker{{Id: 0, BrokerConfig: &v1beta1.BrokerConfig{BrokerIngressMapping: []string{"az1", "az1-b"}}}}
	configs := map[string]v1beta1.IngressConfig{
		"az1":   {EnvoyConfig: &v1beta1.EnvoyConfig{}},
		"az1-b": {EnvoyConfig: &v1beta1.EnvoyConfig{}},
	}
	cluster.Spec.ListenersConfig.ExternalListeners = []v1beta1.ExternalListenerConfig{
		{CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "ext"}, Config: &v1beta1.Config{DefaultIngressConfig: "az1", IngressConfig: configs}},
		{CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "ext-az1"}, AccessMethod: corev1.ServiceTypeNodePort},
	}

	require.NoError(t, New(c, cluster).Reconcile(logr.Discard()))
	var deployments appsv1.DeploymentList
	require.NoError(t, c.List(t.Context(), &deployments))
	require.Len(t, deployments.Items, len(configs))
	var services corev1.ServiceList
	require.NoError(t, c.List(t.Context(), &services))
	require.Len(t, services.Items, len(configs))
}

func TestServiceForwardsToThePortsOfEnvoy(t *testing.T) {
	t.Parallel()
	for _, tlsEnabled := range []bool{true, false} {
		cluster, listener := testKafkaCluster(tlsEnabled, testBrokerIDs...)
		listener.AnyCastPort = util.Int32Pointer(9097)
		config := v1beta1.IngressConfig{EnvoyConfig: &v1beta1.EnvoyConfig{}}
		r := New(nil, cluster)
		const name = util.IngressConfigGlobalName

		var listening []int32
		for _, l := range allListeners(parseRendered(t, GenerateEnvoyConfig(cluster, listener, config, name, name, logr.Discard()))) {
			port, _, err := unstructured.NestedFloat64(l, "address", "socketAddress", "portValue")
			require.NoError(t, err)
			listening = append(listening, int32(port))
		}
		namedPorts := map[string]int32{}
		for _, port := range r.deployment(logr.Discard(), listener, config, name, name).(*appsv1.Deployment).Spec.Template.Spec.Containers[0].Ports {
			namedPorts[port.Name] = port.ContainerPort
		}

		ports := r.service(logr.Discard(), listener, config, name, name).(*corev1.Service).Spec.Ports
		require.Contains(t, listening, int32(9097))
		for _, port := range ports {
			target := port.TargetPort.IntVal
			if port.TargetPort.Type == intstr.String {
				target = namedPorts[port.TargetPort.StrVal]
			}
			require.Contains(t, listening, target, "TLS %t: port %s of the Service", tlsEnabled, port.Name)
		}
	}
}
