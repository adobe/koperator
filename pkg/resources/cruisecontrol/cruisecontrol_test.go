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

package cruisecontrol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	kafkautils "github.com/banzaicloud/koperator/pkg/util/kafka"
)

func TestGetPreviousCapacityConfig(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal("could not register core scheme:", err)
	}
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatal("could not register KafkaCluster scheme:", err)
	}

	oldConfig := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kafka-cruisecontrol-config",
			Namespace: "default",
		},
		Data: map[string]string{"capacity.json": `{"brokerCapacities":[]}`},
	}

	testCases := []struct {
		name          string
		brokerState   map[string]v1beta1.BrokerState
		includeConfig bool
		expectConfig  bool
	}{
		{
			name: "loads config during disk operation",
			brokerState: map[string]v1beta1.BrokerState{
				"0": {
					GracefulActionState: v1beta1.GracefulActionState{
						VolumeStates: map[string]v1beta1.VolumeState{
							"/kafka-logs3": {
								CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRunning,
							},
						},
					},
				},
			},
			includeConfig: true,
			expectConfig:  true,
		},
		{
			name: "loads config during broker deletion",
			brokerState: map[string]v1beta1.BrokerState{
				"1": {
					GracefulActionState: v1beta1.GracefulActionState{
						CruiseControlState: v1beta1.GracefulDownscaleRunning,
					},
				},
			},
			includeConfig: true,
			expectConfig:  true,
		},
		{
			name:          "skips lookup without an ongoing operation",
			brokerState:   map[string]v1beta1.BrokerState{"0": {}},
			includeConfig: true,
			expectConfig:  false,
		},
		{
			name: "returns nil when config is not found",
			brokerState: map[string]v1beta1.BrokerState{
				"0": {
					GracefulActionState: v1beta1.GracefulActionState{
						VolumeStates: map[string]v1beta1.VolumeState{
							"/kafka-logs3": {
								CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceRunning,
							},
						},
					},
				},
			},
			expectConfig: false,
		},
	}

	for _, test := range testCases {
		test := test
		t.Run(test.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if test.includeConfig {
				builder = builder.WithObjects(oldConfig.DeepCopy())
			}
			cluster := &v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "default"},
				Status:     v1beta1.KafkaClusterStatus{BrokersState: test.brokerState},
			}
			reconciler := New(builder.Build(), cluster, nil)

			config, err := reconciler.getPreviousCapacityConfig(context.Background())
			if err != nil {
				t.Fatal("unexpected error:", err)
			}
			if test.expectConfig && config == nil {
				t.Fatal("expected previous capacity config to be loaded")
			}
			if !test.expectConfig && config != nil {
				t.Fatalf("expected no previous capacity config, got %s/%s", config.Namespace, config.Name)
			}
		})
	}
}

func TestEnsureMissingResources(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	newCluster := func() *v1beta1.KafkaCluster {
		return &v1beta1.KafkaCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "kafka",
				Namespace: "default",
				UID:       types.UID("cluster-uid"),
			},
			Spec: v1beta1.KafkaClusterSpec{
				CruiseControlConfig: v1beta1.CruiseControlConfig{
					Image:  "cruisecontrol:v2",
					Config: "metric.sampling.interval.ms=60000",
				},
				ListenersConfig: v1beta1.ListenersConfig{
					InternalListeners: []v1beta1.InternalListenerConfig{{
						CommonListenerSpec: v1beta1.CommonListenerSpec{
							Name:                            "internal",
							Type:                            v1beta1.SecurityProtocolPlaintext,
							ContainerPort:                   29092,
							UsedForInnerBrokerCommunication: true,
						},
					}},
				},
				Brokers: []v1beta1.Broker{{Id: 0}},
			},
			Status: v1beta1.KafkaClusterStatus{
				CruiseControlTopicStatus: v1beta1.CruiseControlTopicReady,
			},
		}
	}

	newScheme := func(t *testing.T) *runtime.Scheme {
		t.Helper()
		scheme := runtime.NewScheme()
		require.NoError(t, corev1.AddToScheme(scheme))
		require.NoError(t, appsv1.AddToScheme(scheme))
		require.NoError(t, v1beta1.AddToScheme(scheme))
		return scheme
	}

	t.Run("creates missing Service, ConfigMap, and Deployment", func(t *testing.T) {
		t.Parallel()
		cluster := newCluster()
		c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(cluster).Build()
		r := New(c, cluster, nil)

		require.NoError(t, r.EnsureMissingResources(ctx, logr.Discard()))

		var svc corev1.Service
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: fmt.Sprintf(serviceNameTemplate, cluster.Name)}, &svc))
		var cm corev1.ConfigMap
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: fmt.Sprintf(configAndVolumeNameTemplate, cluster.Name)}, &cm))
		var dep appsv1.Deployment
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: fmt.Sprintf(deploymentNameTemplate, cluster.Name)}, &dep))
		require.Equal(t, "cruisecontrol:v2", dep.Spec.Template.Spec.Containers[0].Image)
	})

	t.Run("recreates missing Deployment using existing ConfigMap data without modifying existing ConfigMap or Service", func(t *testing.T) {
		t.Parallel()
		cluster := newCluster()
		existingCM := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf(configAndVolumeNameTemplate, cluster.Name),
				Namespace: cluster.Namespace,
			},
			Data: map[string]string{
				"cruisecontrol.properties": "metric.sampling.interval.ms=120000",
				"capacity.json":            `{"brokerCapacities":[]}`,
			},
		}
		existingSvc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:        fmt.Sprintf(serviceNameTemplate, cluster.Name),
				Namespace:   cluster.Namespace,
				Annotations: map[string]string{"sentinel": "keep"},
			},
		}
		c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(cluster, existingCM, existingSvc).Build()
		r := New(c, cluster, nil)

		require.NoError(t, r.EnsureMissingResources(ctx, logr.Discard()))

		// Existing ConfigMap and Service must remain untouched.
		var gotCM corev1.ConfigMap
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(existingCM), &gotCM))
		require.Equal(t, existingCM.Data, gotCM.Data)
		var gotSvc corev1.Service
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(existingSvc), &gotSvc))
		require.Equal(t, "keep", gotSvc.Annotations["sentinel"])

		// Missing Deployment is created with pod annotations hashed from existing ConfigMap data.
		var gotDep appsv1.Deployment
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: fmt.Sprintf(deploymentNameTemplate, cluster.Name)}, &gotDep))
		expectedAnnotations := GeneratePodAnnotations(
			cluster.Spec.CruiseControlConfig.GetCruiseControlAnnotations(),
			existingCM.Data,
		)
		require.Equal(t, expectedAnnotations, gotDep.Spec.Template.Annotations)
	})

	t.Run("leaves existing Deployment unchanged even when desired Cruise Control spec differs", func(t *testing.T) {
		t.Parallel()
		cluster := newCluster()
		existingCM := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf(configAndVolumeNameTemplate, cluster.Name),
				Namespace: cluster.Namespace,
			},
			Data: map[string]string{"cruisecontrol.properties": "old=true"},
		}
		existingSvc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf(serviceNameTemplate, cluster.Name),
				Namespace: cluster.Namespace,
			},
		}
		existingDep := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf(deploymentNameTemplate, cluster.Name),
				Namespace: cluster.Namespace,
			},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"old-hash": "keep"}},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "cruisecontrol", Image: "cruisecontrol:v1-old"}},
					},
				},
			},
		}
		c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(cluster, existingCM, existingSvc, existingDep).Build()
		r := New(c, cluster, nil)

		require.NoError(t, r.EnsureMissingResources(ctx, logr.Discard()))

		var gotDep appsv1.Deployment
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(existingDep), &gotDep))
		require.Equal(t, "cruisecontrol:v1-old", gotDep.Spec.Template.Spec.Containers[0].Image)
		require.Equal(t, map[string]string{"old-hash": "keep"}, gotDep.Spec.Template.Annotations)
	})

	t.Run("no-op when external CruiseControlEndpoint is set", func(t *testing.T) {
		t.Parallel()
		cluster := newCluster()
		cluster.Spec.CruiseControlConfig.CruiseControlEndpoint = "cc.external:8090"
		c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(cluster).Build()
		r := New(c, cluster, nil)

		require.NoError(t, r.EnsureMissingResources(ctx, logr.Discard()))

		var deps appsv1.DeploymentList
		require.NoError(t, c.List(ctx, &deps, client.InNamespace(cluster.Namespace)))
		require.Empty(t, deps.Items)
		var cms corev1.ConfigMapList
		require.NoError(t, c.List(ctx, &cms, client.InNamespace(cluster.Namespace)))
		require.Empty(t, cms.Items)
		var svcs corev1.ServiceList
		require.NoError(t, c.List(ctx, &svcs, client.InNamespace(cluster.Namespace)))
		require.Empty(t, svcs.Items)
	})

	t.Run("rechecks stale NotReady topic status and restores missing Deployment when topic exists", func(t *testing.T) {
		t.Parallel()
		cluster := newCluster()
		cluster.Status.CruiseControlTopicStatus = v1beta1.CruiseControlTopicNotReady
		c := fake.NewClientBuilder().WithScheme(newScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster).Build()

		kafkaClient, closeFn, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
		require.NoError(t, err)
		require.NoError(t, kafkaClient.CreateTopic(&kafkaclient.CreateTopicOptions{
			Name:              cruiseControlTopicName,
			Partitions:        12,
			ReplicationFactor: 3,
		}))
		provider := &kafkaclient.MockedProvider{}
		provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeFn, nil)

		r := New(c, cluster, provider)
		require.NoError(t, r.EnsureMissingResources(ctx, logr.Discard()))

		var gotCluster v1beta1.KafkaCluster
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &gotCluster))
		require.Equal(t, v1beta1.CruiseControlTopicReady, gotCluster.Status.CruiseControlTopicStatus)

		var dep appsv1.Deployment
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: fmt.Sprintf(deploymentNameTemplate, cluster.Name)}, &dep))
	})

	t.Run("topic check error keeps NotReady, restores nothing, and returns CruiseControlNotReady", func(t *testing.T) {
		t.Parallel()
		cluster := newCluster()
		cluster.Status.CruiseControlTopicStatus = v1beta1.CruiseControlTopicNotReady
		c := fake.NewClientBuilder().WithScheme(newScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster).Build()

		stubClient, closeFn, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
		require.NoError(t, err)
		provider := &kafkaclient.MockedProvider{}
		provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(stubClient, closeFn, errors.New("brokers unreachable"))

		r := New(c, cluster, provider)
		err = r.EnsureMissingResources(ctx, logr.Discard())
		require.ErrorAs(t, err, &errorfactory.CruiseControlNotReady{})

		var gotCluster v1beta1.KafkaCluster
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &gotCluster))
		require.Equal(t, v1beta1.CruiseControlTopicNotReady, gotCluster.Status.CruiseControlTopicStatus)

		var deps appsv1.DeploymentList
		require.NoError(t, c.List(ctx, &deps, client.InNamespace(cluster.Namespace)))
		require.Empty(t, deps.Items)
		var cms corev1.ConfigMapList
		require.NoError(t, c.List(ctx, &cms, client.InNamespace(cluster.Namespace)))
		require.Empty(t, cms.Items)
		var svcs corev1.ServiceList
		require.NoError(t, c.List(ctx, &svcs, client.InNamespace(cluster.Namespace)))
		require.Empty(t, svcs.Items)
	})

	t.Run("recreates missing ConfigMap with draining disk in capacity config without touching existing Deployment", func(t *testing.T) {
		t.Parallel()
		cluster := newCluster()
		cluster.Spec.Brokers[0].BrokerConfig = &v1beta1.BrokerConfig{
			StorageConfigs: []v1beta1.StorageConfig{{
				MountPath: "/kafka-logs-0",
				PvcSpec: &corev1.PersistentVolumeClaimSpec{
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
					},
				},
			}},
		}
		cluster.Status.BrokersState = map[string]v1beta1.BrokerState{
			"0": {
				GracefulActionState: v1beta1.GracefulActionState{
					VolumeStates: map[string]v1beta1.VolumeState{
						"/kafka-logs-0": {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded},
						"/kafka-logs-1": {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRunning},
					},
				},
			},
		}
		existingSvc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf(serviceNameTemplate, cluster.Name),
				Namespace: cluster.Namespace,
			},
		}
		existingDep := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf(deploymentNameTemplate, cluster.Name),
				Namespace: cluster.Namespace,
			},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"sentinel": "keep"}},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "cruisecontrol", Image: "cruisecontrol:v1-existing"}},
					},
				},
			},
		}
		c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(cluster, existingSvc, existingDep).Build()
		r := New(c, cluster, nil)

		require.NoError(t, r.EnsureMissingResources(ctx, logr.Discard()))

		var gotCM corev1.ConfigMap
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: fmt.Sprintf(configAndVolumeNameTemplate, cluster.Name)}, &gotCM))
		require.Contains(t, gotCM.Data["capacity.json"], "/kafka-logs-0/kafka")
		require.Contains(t, gotCM.Data["capacity.json"], "/kafka-logs-1/kafka")

		var gotDep appsv1.Deployment
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(existingDep), &gotDep))
		require.Equal(t, "cruisecontrol:v1-existing", gotDep.Spec.Template.Spec.Containers[0].Image)
		require.Equal(t, map[string]string{"sentinel": "keep"}, gotDep.Spec.Template.Annotations)
	})

	t.Run("uses stored ConfigMap data for Deployment annotations when ConfigMap Create hits AlreadyExists", func(t *testing.T) {
		t.Parallel()
		cluster := newCluster()
		cmName := fmt.Sprintf(configAndVolumeNameTemplate, cluster.Name)
		storedCM := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      cmName,
				Namespace: cluster.Namespace,
			},
			Data: map[string]string{
				"cruisecontrol.properties": "stored.concurrent=true",
				"capacity.json":            `{"brokerCapacities":[]}`,
			},
		}
		injected := false
		c := fake.NewClientBuilder().WithScheme(newScheme(t)).
			WithObjects(cluster).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if cm, ok := obj.(*corev1.ConfigMap); ok && cm.Name == cmName && !injected {
						injected = true
						if err := cl.Create(ctx, storedCM.DeepCopy()); err != nil {
							return err
						}
						return apierrors.NewAlreadyExists(schema.GroupResource{Resource: "configmaps"}, cm.Name)
					}
					return cl.Create(ctx, obj, opts...)
				},
			}).Build()

		r := New(c, cluster, nil)
		require.NoError(t, r.EnsureMissingResources(ctx, logr.Discard()))

		var gotDep appsv1.Deployment
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: fmt.Sprintf(deploymentNameTemplate, cluster.Name)}, &gotDep))
		expectedAnnotations := GeneratePodAnnotations(
			cluster.Spec.CruiseControlConfig.GetCruiseControlAnnotations(),
			storedCM.Data,
		)
		require.Equal(t, expectedAnnotations, gotDep.Spec.Template.Annotations)
	})
}

//nolint:funlen
func TestRemovedBrokerCapacityFromPVCs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	newScheme := func(t *testing.T) *runtime.Scheme {
		t.Helper()
		scheme := runtime.NewScheme()
		require.NoError(t, corev1.AddToScheme(scheme))
		require.NoError(t, appsv1.AddToScheme(scheme))
		require.NoError(t, v1beta1.AddToScheme(scheme))
		return scheme
	}

	makePVC := func(cluster *v1beta1.KafkaCluster, name, brokerID, mountPath, size string) *corev1.PersistentVolumeClaim {
		isController := true
		blockOwnerDeletion := true
		return &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: cluster.Namespace,
				Labels: map[string]string{
					v1beta1.AppLabelKey:      "kafka",
					v1beta1.KafkaCRLabelKey:  cluster.Name,
					v1beta1.BrokerIdLabelKey: brokerID,
				},
				Annotations: map[string]string{
					kafkautils.MountPathAnnotationKey: mountPath,
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion:         v1beta1.GroupVersion.String(),
					Kind:               "KafkaCluster",
					Name:               cluster.Name,
					UID:                cluster.UID,
					Controller:         &isController,
					BlockOwnerDeletion: &blockOwnerDeletion,
				}},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)},
				},
			},
		}
	}

	newClusterWithRemovedBroker := func() *v1beta1.KafkaCluster {
		return &v1beta1.KafkaCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "kafka",
				Namespace: "default",
				UID:       types.UID("cluster-uid"),
			},
			Spec: v1beta1.KafkaClusterSpec{
				CruiseControlConfig: v1beta1.CruiseControlConfig{
					Image:  "cruisecontrol:v2",
					Config: "metric.sampling.interval.ms=60000",
				},
				ListenersConfig: v1beta1.ListenersConfig{
					InternalListeners: []v1beta1.InternalListenerConfig{{
						CommonListenerSpec: v1beta1.CommonListenerSpec{
							Name:                            "internal",
							Type:                            v1beta1.SecurityProtocolPlaintext,
							ContainerPort:                   29092,
							UsedForInnerBrokerCommunication: true,
						},
					}},
				},
				Brokers: []v1beta1.Broker{{
					Id: 0,
					BrokerConfig: &v1beta1.BrokerConfig{
						StorageConfigs: []v1beta1.StorageConfig{{
							MountPath: "/kafka-logs-0",
							PvcSpec: &corev1.PersistentVolumeClaimSpec{
								Resources: corev1.VolumeResourceRequirements{
									Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
								},
							},
						}},
					},
				}},
			},
			Status: v1beta1.KafkaClusterStatus{
				CruiseControlTopicStatus: v1beta1.CruiseControlTopicReady,
				BrokersState: map[string]v1beta1.BrokerState{
					"0": {
						GracefulActionState: v1beta1.GracefulActionState{
							CruiseControlState: v1beta1.GracefulUpscaleSucceeded,
						},
					},
					"1": {
						GracefulActionState: v1beta1.GracefulActionState{
							CruiseControlState: v1beta1.GracefulDownscaleRunning,
						},
					},
				},
			},
		}
	}

	parseBrokerDisks := func(t *testing.T, capacityJSON string) map[string]map[string]string {
		t.Helper()
		var parsed struct {
			BrokerCapacities []struct {
				BrokerID string `json:"brokerId"`
				Capacity struct {
					DISK map[string]string `json:"DISK"`
				} `json:"capacity"`
			} `json:"brokerCapacities"`
		}
		require.NoError(t, json.Unmarshal([]byte(capacityJSON), &parsed))
		out := make(map[string]map[string]string, len(parsed.BrokerCapacities))
		for _, bc := range parsed.BrokerCapacities {
			out[bc.BrokerID] = bc.Capacity.DISK
		}
		return out
	}

	newReconciler := func(t *testing.T, c client.Client, cluster *v1beta1.KafkaCluster) *Reconciler {
		t.Helper()
		kafkaClient, closeFn, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
		require.NoError(t, err)
		require.NoError(t, kafkaClient.CreateTopic(&kafkaclient.CreateTopicOptions{
			Name:              cruiseControlTopicName,
			Partitions:        12,
			ReplicationFactor: 3,
		}))
		provider := &kafkaclient.MockedProvider{}
		provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeFn, nil)
		return New(c, cluster, provider)
	}

	for _, caller := range []struct {
		name string
		run  func(r *Reconciler) error
	}{
		{
			name: "EnsureMissingResources",
			run:  func(r *Reconciler) error { return r.EnsureMissingResources(ctx, logr.Discard()) },
		},
		{
			name: "Reconcile",
			run:  func(r *Reconciler) error { return r.Reconcile(logr.Discard()) },
		},
	} {
		caller := caller
		t.Run(caller.name+"/removed broker with two disks and no ConfigMap gets real paths and sizes", func(t *testing.T) {
			t.Parallel()
			cluster := newClusterWithRemovedBroker()
			pvc0 := makePVC(cluster, "kafka-1-storage-0", "1", "/data-a", "20Gi")
			pvc1 := makePVC(cluster, "kafka-1-storage-1", "1", "/data-b", "30Gi")
			c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithStatusSubresource(cluster).WithObjects(cluster, pvc0, pvc1).Build()
			r := newReconciler(t, c, cluster)

			require.NoError(t, caller.run(r))

			var cm corev1.ConfigMap
			require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: fmt.Sprintf(configAndVolumeNameTemplate, cluster.Name)}, &cm))
			disks := parseBrokerDisks(t, cm.Data["capacity.json"])
			require.Equal(t, map[string]string{
				"/data-a/kafka": "21474",
				"/data-b/kafka": "32212",
			}, disks["1"])
		})

		t.Run(caller.name+"/removed broker without PVCs falls back to placeholder", func(t *testing.T) {
			t.Parallel()
			cluster := newClusterWithRemovedBroker()
			c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithStatusSubresource(cluster).WithObjects(cluster).Build()
			r := newReconciler(t, c, cluster)

			require.NoError(t, caller.run(r))

			var cm corev1.ConfigMap
			require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: fmt.Sprintf(configAndVolumeNameTemplate, cluster.Name)}, &cm))
			disks := parseBrokerDisks(t, cm.Data["capacity.json"])
			require.Equal(t, map[string]string{
				"/kafka-logs/kafka": "10737",
			}, disks["1"])
		})

		t.Run(caller.name+"/PVC list error fails generation and creates no ConfigMap", func(t *testing.T) {
			t.Parallel()
			cluster := newClusterWithRemovedBroker()
			listErr := errors.New("pvc list failed")
			c := fake.NewClientBuilder().WithScheme(newScheme(t)).
				WithStatusSubresource(cluster).
				WithObjects(cluster).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if _, ok := list.(*corev1.PersistentVolumeClaimList); ok {
							return listErr
						}
						return cl.List(ctx, list, opts...)
					},
				}).Build()
			r := newReconciler(t, c, cluster)

			err := caller.run(r)
			require.ErrorIs(t, err, listErr)

			var cm corev1.ConfigMap
			err = c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: fmt.Sprintf(configAndVolumeNameTemplate, cluster.Name)}, &cm)
			require.True(t, apierrors.IsNotFound(err), "ConfigMap must not be created when PVC list fails")
		})
	}

	t.Run("Reconcile/previous ConfigMap entry wins over PVCs for removed broker", func(t *testing.T) {
		t.Parallel()
		cluster := newClusterWithRemovedBroker()
		pvc := makePVC(cluster, "kafka-1-storage-0", "1", "/data-from-pvc", "20Gi")
		existingCM := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf(configAndVolumeNameTemplate, cluster.Name),
				Namespace: cluster.Namespace,
			},
			Data: map[string]string{
				"capacity.json": `{"brokerCapacities":[{"brokerId":"1","capacity":{"DISK":{"/from-previous/kafka":"55555"},"CPU":"100","NW_IN":"125000","NW_OUT":"125000"},"doc":"previous"}]}`,
			},
		}
		c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithStatusSubresource(cluster).WithObjects(cluster, pvc, existingCM).Build()
		r := newReconciler(t, c, cluster)

		require.NoError(t, r.Reconcile(logr.Discard()))

		var cm corev1.ConfigMap
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(existingCM), &cm))
		disks := parseBrokerDisks(t, cm.Data["capacity.json"])
		require.Equal(t, map[string]string{
			"/kafka-logs-0/kafka": "10737",
		}, disks["0"])
		require.Equal(t, map[string]string{
			"/from-previous/kafka": "55555",
		}, disks["1"])
	})

	t.Run("EnsureMissingResources/PVC controlled by old cluster UID is ignored and placeholder stays", func(t *testing.T) {
		t.Parallel()
		cluster := newClusterWithRemovedBroker()
		isCtrl := true
		oldClusterPVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "kafka-1-storage-0-old",
				Namespace: cluster.Namespace,
				Labels: map[string]string{
					v1beta1.AppLabelKey:      "kafka",
					v1beta1.KafkaCRLabelKey:  cluster.Name,
					v1beta1.BrokerIdLabelKey: "1",
				},
				Annotations: map[string]string{
					kafkautils.MountPathAnnotationKey: "/old-cluster-data",
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: v1beta1.GroupVersion.String(),
					Kind:       "KafkaCluster",
					Name:       cluster.Name,
					UID:        "old-cluster-uid",
					Controller: &isCtrl,
				}},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("50Gi")},
				},
			},
		}
		c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithStatusSubresource(cluster).WithObjects(cluster, oldClusterPVC).Build()
		r := newReconciler(t, c, cluster)

		require.NoError(t, r.EnsureMissingResources(ctx, logr.Discard()))

		var cm corev1.ConfigMap
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: fmt.Sprintf(configAndVolumeNameTemplate, cluster.Name)}, &cm))
		disks := parseBrokerDisks(t, cm.Data["capacity.json"])
		require.Equal(t, map[string]string{
			"/kafka-logs/kafka": "10737",
		}, disks["1"], "PVC controlled by another cluster UID must be ignored so the default placeholder stays")
	})

	t.Run("EnsureMissingResources/ownerless PVC for removed broker is accepted", func(t *testing.T) {
		t.Parallel()
		cluster := newClusterWithRemovedBroker()
		ownerlessPVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "kafka-1-storage-0-restored",
				Namespace: cluster.Namespace,
				Labels: map[string]string{
					v1beta1.AppLabelKey:      "kafka",
					v1beta1.KafkaCRLabelKey:  cluster.Name,
					v1beta1.BrokerIdLabelKey: "1",
				},
				Annotations: map[string]string{
					kafkautils.MountPathAnnotationKey: "/restored-data",
				},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("50Gi")},
				},
			},
		}
		c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithStatusSubresource(cluster).WithObjects(cluster, ownerlessPVC).Build()
		r := newReconciler(t, c, cluster)

		require.NoError(t, r.EnsureMissingResources(ctx, logr.Discard()))

		var cm corev1.ConfigMap
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: fmt.Sprintf(configAndVolumeNameTemplate, cluster.Name)}, &cm))
		disks := parseBrokerDisks(t, cm.Data["capacity.json"])
		require.Equal(t, map[string]string{
			"/restored-data/kafka": "53687",
		}, disks["1"], "ownerless PVC must be accepted as a cluster data PVC")
	})

	t.Run("EnsureMissingResources/removed broker PVCs and concurrent disk removal on another broker", func(t *testing.T) {
		t.Parallel()
		cluster := newClusterWithRemovedBroker()
		cluster.Status.BrokersState["0"] = v1beta1.BrokerState{
			GracefulActionState: v1beta1.GracefulActionState{
				CruiseControlState: v1beta1.GracefulUpscaleSucceeded,
				VolumeStates: map[string]v1beta1.VolumeState{
					"/kafka-logs-0": {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded},
					"/kafka-logs-1": {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRunning},
				},
			},
		}
		pvc0 := makePVC(cluster, "kafka-1-storage-0", "1", "/data-a", "20Gi")
		pvc1 := makePVC(cluster, "kafka-1-storage-1", "1", "/data-b", "30Gi")
		c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithStatusSubresource(cluster).WithObjects(cluster, pvc0, pvc1).Build()
		r := newReconciler(t, c, cluster)

		require.NoError(t, r.EnsureMissingResources(ctx, logr.Discard()))

		var cm corev1.ConfigMap
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: fmt.Sprintf(configAndVolumeNameTemplate, cluster.Name)}, &cm))
		disks := parseBrokerDisks(t, cm.Data["capacity.json"])
		require.Contains(t, disks["0"], "/kafka-logs-0/kafka")
		require.Contains(t, disks["0"], "/kafka-logs-1/kafka")
		require.Equal(t, map[string]string{
			"/data-a/kafka": "21474",
			"/data-b/kafka": "32212",
		}, disks["1"])
	})
}

// The operator waits for the secret that it generates. A wrong secret of the user is an error.
func TestClientSecret(t *testing.T) {
	complete := map[string][]byte{v1alpha1.TLSJKSKeyStore: []byte("k"), v1alpha1.TLSJKSTrustStore: []byte("t"), v1alpha1.PasswordKey: []byte("p")}
	const generated, own = "kafka-controller", "own-secret"
	for name, tc := range map[string]struct {
		custom  bool
		secrets map[string]map[string][]byte
		uses    string
		waits   bool
	}{
		"generated":           {secrets: map[string]map[string][]byte{generated: complete}, uses: generated},
		"not generated yet":   {waits: true},
		"generated later":     {secrets: map[string]map[string][]byte{generated: nil}, waits: true},
		"own":                 {custom: true, secrets: map[string]map[string][]byte{generated: complete, own: complete}, uses: own},
		"own is missing":      {custom: true, secrets: map[string]map[string][]byte{generated: complete}},
		"own is not complete": {custom: true, secrets: map[string]map[string][]byte{generated: complete, own: nil}},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := &v1beta1.KafkaCluster{ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka"}}
			if tc.custom {
				cluster.Spec.ClientSSLCertSecret = &corev1.LocalObjectReference{Name: own}
			}
			builder := fake.NewClientBuilder()
			for name, data := range tc.secrets {
				builder.WithObjects(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kafka"}, Data: data})
			}

			secret, err := New(builder.Build(), cluster, nil).getClientSecret()
			if tc.uses == "" {
				require.Equal(t, tc.waits, errors.As(err, &errorfactory.ResourceNotReady{}), "got: %v", err)
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.uses, secret.Name)
			require.Equal(t, tc.uses, generateVolumesForSSL(cluster)[0].Secret.SecretName)
		})
	}
}
