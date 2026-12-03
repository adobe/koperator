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

package clusterregistry

import (
	"context"
	"sync"
	"time"

	clusterregv1alpha1 "github.com/cisco-open/cluster-registry-controller/api/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

const defaultBrokerConfigGroup = "default"

func createMinimalKafkaClusterCR(name, namespace string) *v1beta1.KafkaCluster {
	return &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   namespace,
			Annotations: map[string]string{},
		},
		Spec: v1beta1.KafkaClusterSpec{
			KRaftMode: false,
			ListenersConfig: v1beta1.ListenersConfig{
				ExternalListeners: []v1beta1.ExternalListenerConfig{
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{
							Name:          "test",
							ContainerPort: 9094,
							Type:          "plaintext",
						},
						ExternalStartingPort: 19090,
						IngressServiceSettings: v1beta1.IngressServiceSettings{
							HostnameOverride: "test-host",
						},
						AccessMethod: corev1.ServiceTypeLoadBalancer,
					},
				},
				InternalListeners: []v1beta1.InternalListenerConfig{
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{
							Type:                            "plaintext",
							Name:                            "internal",
							ContainerPort:                   29092,
							UsedForInnerBrokerCommunication: true,
						},
					},
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{
							Type:                            "plaintext",
							Name:                            "controller",
							ContainerPort:                   29093,
							UsedForInnerBrokerCommunication: false,
						},
						UsedForControllerCommunication: true,
					},
				},
			},
			BrokerConfigGroups: map[string]v1beta1.BrokerConfig{
				defaultBrokerConfigGroup: {
					StorageConfigs: []v1beta1.StorageConfig{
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
					},
				},
			},
			Brokers: []v1beta1.Broker{
				{
					Id:                0,
					BrokerConfigGroup: defaultBrokerConfigGroup,
				},
				{
					Id:                1,
					BrokerConfigGroup: defaultBrokerConfigGroup,
				},
				{
					Id:                2,
					BrokerConfigGroup: defaultBrokerConfigGroup,
				},
			},
			ClusterImage: "ghcr.io/adobe/koperator/kafka:2.13-3.9.1",
			ZKAddresses:  []string{},
			MonitoringConfig: v1beta1.MonitoringConfig{
				CCJMXExporterConfig: "custom_property: custom_value",
			},
			ReadOnlyConfig: "cruise.control.metrics.topic.auto.create=true",
		},
	}
}

type TestReconciler struct {
	mu       sync.Mutex
	requests map[types.NamespacedName]int
}

func (r *TestReconciler) Reconcile(_ context.Context, request reconcile.Request) (reconcile.Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests[request.NamespacedName]++
	return reconcile.Result{}, nil
}

func (r *TestReconciler) NumOfRequests(key types.NamespacedName) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.requests[key]
}

func NewTestReconciler() *TestReconciler {
	return &TestReconciler{requests: make(map[types.NamespacedName]int)}
}

func checkWatchChanges(reconciler *TestReconciler, object client.Object, owned bool) func(func() error) {
	GinkgoHelper()
	const poll = 50 * time.Millisecond
	if owned {
		By("proving the same watch receives an unannotated object")
		control := object.DeepCopyObject().(client.Object)
		control.SetName(object.GetName() + "-watch-control")
		Expect(k8sClient.Create(ctx, control)).To(Succeed())
		DeferCleanup(func() error { return client.IgnoreNotFound(k8sClient.Delete(ctx, control)) })
		Eventually(reconciler.NumOfRequests, 10*time.Second, poll).
			WithArguments(client.ObjectKeyFromObject(control)).Should(BeNumerically(">", 0))
		object.SetAnnotations(map[string]string{clusterregv1alpha1.OwnershipAnnotation: "id"})
	}

	key := client.ObjectKeyFromObject(object)
	return func(change func() error) {
		GinkgoHelper()
		before := reconciler.NumOfRequests(key)
		Expect(change()).To(Succeed())
		if owned {
			Consistently(reconciler.NumOfRequests, time.Second, poll).WithArguments(key).
				Should(BeZero(), "watch received a request for owned object %s", key)
			return
		}
		Eventually(reconciler.NumOfRequests, 10*time.Second, poll).WithArguments(key).
			Should(BeNumerically(">", before), "watch did not receive a request for %s", key)
	}
}
