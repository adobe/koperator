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

package contouringress

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	contour "github.com/projectcontour/contour/apis/projectcontour/v1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/uuid"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	apiutil "github.com/banzaicloud/koperator/api/util"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/resources/nodeportexternalaccess"
	contourutils "github.com/banzaicloud/koperator/pkg/util/contour"
)

func contourScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, contour.AddToScheme(scheme))
	return scheme
}

func clusterWithListener(ingressController string, accessMethod corev1.ServiceType) *v1beta1.KafkaCluster {
	return &v1beta1.KafkaCluster{
		// The last search for unused objects is remembered by UID, so each test needs its own.
		ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka", UID: uuid.NewUUID()},
		Spec: v1beta1.KafkaClusterSpec{
			IngressController:            ingressController,
			RemoveUnusedIngressResources: true,
			Brokers:                      []v1beta1.Broker{{Id: 0, BrokerConfig: &v1beta1.BrokerConfig{}}},
			ContourIngressConfig:         v1beta1.ContourIngressConfig{TLSSecretName: "tls", BrokerFQDNTemplate: "broker-%id.kafka.example"},
			ListenersConfig: v1beta1.ListenersConfig{ExternalListeners: []v1beta1.ExternalListenerConfig{{
				CommonListenerSpec:     v1beta1.CommonListenerSpec{Name: "external", ContainerPort: 9094},
				AccessMethod:           accessMethod,
				IngressServiceSettings: v1beta1.IngressServiceSettings{HostnameOverride: "kafka.example"},
			}}},
		},
	}
}

// The broker services of Contour and of NodePort have the same names.
func TestContourKeepsItsBrokerServices(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(contourScheme(t)).Build()
	cluster := clusterWithListener(contourutils.IngressControllerName, corev1.ServiceTypeClusterIP)
	require.NoError(t, New(c, cluster).Reconcile(logr.Discard()))

	var service corev1.Service
	key := client.ObjectKey{Namespace: "kafka", Name: "kafka-0-external"}
	require.NoError(t, c.Get(t.Context(), key, &service))

	require.NoError(t, nodeportexternalaccess.New(c, cluster).Reconcile(logr.Discard()))
	require.NoError(t, c.Get(t.Context(), key, &service))
}

func TestReconcileDeletesUnusedIngress(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(contourScheme(t)).Build()
	require.NoError(t, New(c, clusterWithListener(contourutils.IngressControllerName, corev1.ServiceTypeClusterIP)).Reconcile(logr.Discard()))
	var proxies contour.HTTPProxyList
	require.NoError(t, c.List(t.Context(), &proxies))
	require.Len(t, proxies.Items, 2)

	require.NoError(t, New(c, clusterWithListener("envoy", corev1.ServiceTypeLoadBalancer)).Reconcile(logr.Discard()))
	require.NoError(t, c.List(t.Context(), &proxies))
	require.Empty(t, proxies.Items)
	var services corev1.ServiceList
	require.NoError(t, c.List(t.Context(), &services))
	require.Empty(t, services.Items)
}

// Most clusters do not use Contour. A reconcile with nothing to remove must not delete anything.
func TestReconcileWithNothingToRemove(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(contourScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
			require.Fail(t, "unexpected delete", obj.GetName())
			return nil
		},
	}).Build()
	cluster := clusterWithListener("envoy", corev1.ServiceTypeLoadBalancer)
	require.NoError(t, New(c, cluster).Reconcile(logr.Discard()))
	require.NoError(t, nodeportexternalaccess.New(c, cluster).Reconcile(logr.Discard()))
}

// Older releases removed the services first, so HTTPProxies can be left without any.
func TestReconcileDeletesHTTPProxiesWithoutServices(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(contourScheme(t)).Build()
	require.NoError(t, New(c, clusterWithListener(contourutils.IngressControllerName, corev1.ServiceTypeClusterIP)).Reconcile(logr.Discard()))
	require.NoError(t, c.DeleteAllOf(t.Context(), &corev1.Service{}, client.InNamespace("kafka")))

	require.NoError(t, New(c, clusterWithListener("envoy", corev1.ServiceTypeLoadBalancer)).Reconcile(logr.Discard()))
	var proxies contour.HTTPProxyList
	require.NoError(t, c.List(t.Context(), &proxies))
	require.Empty(t, proxies.Items)
}

// The Contour CRD can be removed before the operator has removed the Contour services.
func TestReconcileDeletesServicesWithoutContourCRD(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(contourScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if list.GetObjectKind().GroupVersionKind().Kind == "HTTPProxy" {
				return &meta.NoKindMatchError{GroupKind: contour.GroupVersion.WithKind("HTTPProxy").GroupKind()}
			}
			return c.List(ctx, list, opts...)
		},
	}).Build()
	require.NoError(t, New(c, clusterWithListener(contourutils.IngressControllerName, corev1.ServiceTypeClusterIP)).Reconcile(logr.Discard()))

	require.NoError(t, New(c, clusterWithListener("envoy", corev1.ServiceTypeLoadBalancer)).Reconcile(logr.Discard()))
	var services corev1.ServiceList
	require.NoError(t, c.List(t.Context(), &services))
	require.Empty(t, services.Items)
}

func TestClusterServiceSelectsOnlyBrokers(t *testing.T) {
	listener := v1beta1.ExternalListenerConfig{
		CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "external", ContainerPort: 9094},
		AnyCastPort:        new(int32(29092)),
	}
	for name, test := range map[string]struct {
		kRaft    bool
		selector map[string]string
	}{
		"ZooKeeper mode": {kRaft: false, selector: apiutil.LabelsForKafka("kafka")},
		"KRaft mode":     {kRaft: true, selector: apiutil.LabelsForBroker("kafka")},
	} {
		t.Run(name, func(t *testing.T) {
			r := New(nil, &v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka"},
				Spec:       v1beta1.KafkaClusterSpec{KRaftMode: test.kRaft},
			})
			svc, ok := r.clusterService(listener, "").(*corev1.Service)
			require.True(t, ok)
			require.Equal(t, test.selector, svc.Spec.Selector)
		})
	}
}

func TestServicesUseTheDefaultAnyCastPort(t *testing.T) {
	listener := v1beta1.ExternalListenerConfig{
		CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "external", ContainerPort: 9094},
	}
	r := New(nil, &v1beta1.KafkaCluster{ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka"}})
	for name, service := range map[string]func() runtime.Object{
		"cluster": func() runtime.Object {
			return r.clusterService(listener, "")
		},
		"broker": func() runtime.Object { return r.brokerService(0, listener) },
	} {
		t.Run(name, func(t *testing.T) {
			svc, ok := service().(*corev1.Service)
			require.True(t, ok)
			require.Equal(t, int32(29092), svc.Spec.Ports[0].Port)
		})
	}
}
