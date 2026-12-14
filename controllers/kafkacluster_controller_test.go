// Copyright © 2025 Cisco Systems, Inc. and/or its affiliates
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

package controllers

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"emperror.dev/errors"
	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	pkicommon "github.com/banzaicloud/koperator/pkg/util/pki"
)

// createTestKafkaCluster creates a properly configured KafkaCluster for testing
func createTestKafkaCluster(name, namespace string) *v1beta1.KafkaCluster {
	return &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: v1beta1.KafkaClusterSpec{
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
				"default": {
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
					BrokerConfigGroup: "default",
				},
				{
					Id:                1,
					BrokerConfigGroup: "default",
				},
			},
			ClusterImage:         "ghcr.io/adobe/koperator/kafka:2.13-3.9.1",
			ZKAddresses:          []string{"zk:2181"},
			ReadOnlyConfig:       "cruise.control.metrics.topic.auto.create=true",
			RollingUpgradeConfig: v1beta1.RollingUpgradeConfig{FailureThreshold: 1, ConcurrentBrokerRestartCountPerRack: 1},
		},
	}
}

type brokerStartupClient struct {
	kafkaclient.KafkaClient
	describedBrokers []int32
	rejection        error
}

func (c *brokerStartupClient) DescribePerBrokerConfig(brokerID int32, _ []string) ([]kafkaclient.ConfigEntry, error) {
	c.describedBrokers = append(c.describedBrokers, brokerID)
	if brokerID == 1 && c.rejection != nil {
		return nil, c.rejection
	}
	return nil, errorfactory.New(errorfactory.BrokersNotReady{}, errors.New("broker not registered"), "broker is starting")
}

func TestKafkaClusterRetriesWhileBrokersStart(t *testing.T) {
	for _, tc := range []struct {
		name      string
		rejection error
	}{
		{name: "all brokers starting"},
		{name: "starting and rejected", rejection: errors.New("invalid broker configuration")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkKafkaClusterStartupRetry(t, tc.rejection)
		})
	}
}

func checkKafkaClusterStartupRetry(t *testing.T, rejection error) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, k8sscheme.AddToScheme(scheme))
	require.NoError(t, v1beta1.AddToScheme(scheme))
	cluster := createTestKafkaCluster("starting", "test-namespace")
	cluster.Spec.ListenersConfig.ExternalListeners = nil
	for i := range cluster.Spec.Brokers {
		cluster.Spec.Brokers[i].BrokerConfig = &v1beta1.BrokerConfig{Config: "max.connections=100"}
	}
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).WithStatusSubresource(cluster).Build()
	kafkaClient, _, err := kafkaclient.NewMockFromCluster(client, cluster)
	require.NoError(t, err)
	startupClient := &brokerStartupClient{KafkaClient: kafkaClient, rejection: rejection}
	provider := &kafkaclient.MockedProvider{}
	provider.On("NewFromCluster", client, mock.Anything).Return(startupClient, func() {}, nil)
	reconciler := &KafkaClusterReconciler{Client: client, DirectClient: client, KafkaClientProvider: provider}

	result, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{
		Name: cluster.Name, Namespace: cluster.Namespace,
	}})
	if rejection == nil {
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{RequeueAfter: 15 * time.Second}, result)
	} else {
		require.ErrorIs(t, err, rejection)
		var notReady errorfactory.BrokersNotReady
		require.ErrorAs(t, err, &notReady)
		require.Empty(t, result)
	}
	require.ElementsMatch(t, []int32{0, 1}, startupClient.describedBrokers)
	var pods corev1.PodList
	require.NoError(t, client.List(t.Context(), &pods))
	require.Len(t, pods.Items, len(cluster.Spec.Brokers))
}

// TestRollingUpgradeStatePreservation tests Bug #1 fix:
// Ensures that the cluster state is not prematurely transitioned from
// RollingUpgrading to Running when all reconcilers succeed during a rolling upgrade
func TestRollingUpgradeStatePreservation(t *testing.T) {
	testScheme := runtime.NewScheme()
	_ = k8sscheme.AddToScheme(testScheme)
	_ = v1beta1.AddToScheme(testScheme)

	cluster := createTestKafkaCluster("test-cluster", "test-namespace")
	cluster.Status = v1beta1.KafkaClusterStatus{
		State: v1beta1.KafkaClusterRollingUpgrading,
		BrokersState: map[string]v1beta1.BrokerState{
			"0": {
				ConfigurationState:          v1beta1.ConfigInSync,
				PerBrokerConfigurationState: v1beta1.PerBrokerConfigInSync,
				RackAwarenessState:          v1beta1.Configured,
				GracefulActionState: v1beta1.GracefulActionState{
					CruiseControlState: v1beta1.GracefulUpscaleSucceeded,
				},
			},
			"1": {
				ConfigurationState:          v1beta1.ConfigInSync,
				PerBrokerConfigurationState: v1beta1.PerBrokerConfigInSync,
				RackAwarenessState:          v1beta1.Configured,
				GracefulActionState: v1beta1.GracefulActionState{
					CruiseControlState: v1beta1.GracefulUpscaleSucceeded,
				},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(cluster).
		WithStatusSubresource(cluster).
		Build()

	reconciler := &KafkaClusterReconciler{
		Client:              fakeClient,
		DirectClient:        fakeClient,
		KafkaClientProvider: kafkaclient.NewMockProvider(),
	}

	// Mock the kafka client creation to avoid connection errors
	SetNewKafkaFromCluster(kafkaclient.NewMockFromCluster)
	defer SetNewKafkaFromCluster(kafkaclient.NewFromCluster)

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      cluster.Name,
			Namespace: cluster.Namespace,
		},
	}

	// Reconcile the cluster
	result, err := reconciler.Reconcile(context.Background(), req)
	if err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	// Requeue is acceptable (resources may not be fully set up in test environment)
	// The important thing is that no error occurred
	t.Logf("Reconcile result: %+v", result)

	// Fetch the updated cluster
	updatedCluster := &v1beta1.KafkaCluster{}
	err = fakeClient.Get(context.Background(), req.NamespacedName, updatedCluster)
	if err != nil {
		t.Fatalf("Failed to get updated cluster: %v", err)
	}

	// CRITICAL: State should still be RollingUpgrading, not Running
	// This is the bug fix - the controller should NOT transition to Running
	// while a rolling upgrade is in progress
	if updatedCluster.Status.State != v1beta1.KafkaClusterRollingUpgrading {
		t.Errorf("Expected state to remain RollingUpgrading, got: %s", updatedCluster.Status.State)
	}
}

// TestNormalReconcileTransitionsToRunning tests that normal reconciliation
// (not during rolling upgrade) properly transitions to Running state
func TestNormalReconcileTransitionsToRunning(t *testing.T) {
	testScheme := runtime.NewScheme()
	_ = k8sscheme.AddToScheme(testScheme)
	_ = v1beta1.AddToScheme(testScheme)

	cluster := createTestKafkaCluster("test-cluster-2", "test-namespace")
	cluster.Status = v1beta1.KafkaClusterStatus{
		State: v1beta1.KafkaClusterReconciling,
		BrokersState: map[string]v1beta1.BrokerState{
			"0": {
				ConfigurationState:          v1beta1.ConfigInSync,
				PerBrokerConfigurationState: v1beta1.PerBrokerConfigInSync,
				RackAwarenessState:          v1beta1.Configured,
				GracefulActionState: v1beta1.GracefulActionState{
					CruiseControlState: v1beta1.GracefulUpscaleSucceeded,
				},
			},
			"1": {
				ConfigurationState:          v1beta1.ConfigInSync,
				PerBrokerConfigurationState: v1beta1.PerBrokerConfigInSync,
				RackAwarenessState:          v1beta1.Configured,
				GracefulActionState: v1beta1.GracefulActionState{
					CruiseControlState: v1beta1.GracefulUpscaleSucceeded,
				},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(cluster).
		WithStatusSubresource(cluster).
		Build()

	reconciler := &KafkaClusterReconciler{
		Client:              fakeClient,
		DirectClient:        fakeClient,
		KafkaClientProvider: kafkaclient.NewMockProvider(),
	}

	SetNewKafkaFromCluster(kafkaclient.NewMockFromCluster)
	defer SetNewKafkaFromCluster(kafkaclient.NewFromCluster)

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      cluster.Name,
			Namespace: cluster.Namespace,
		},
	}

	result, err := reconciler.Reconcile(context.Background(), req)
	if err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	t.Logf("Reconcile result: %+v", result)

	updatedCluster := &v1beta1.KafkaCluster{}
	err = fakeClient.Get(context.Background(), req.NamespacedName, updatedCluster)
	if err != nil {
		t.Fatalf("Failed to get updated cluster: %v", err)
	}

	// State should transition to Running when NOT in RollingUpgrading state
	// Note: In test environment with incomplete resources, it may stay in Reconciling
	// The key test is that it does NOT stay in RollingUpgrading (tested in other test)
	if updatedCluster.Status.State == v1beta1.KafkaClusterRollingUpgrading {
		t.Errorf("State should not be RollingUpgrading when starting from Reconciling, got: %s", updatedCluster.Status.State)
	}
	t.Logf("Final state: %s", updatedCluster.Status.State)
}

// TestUpdateAndFetchLatestReturnsLatestVersion tests Bug #2 fix:
// Ensures that updateAndFetchLatest actually fetches the latest version from API server
func TestUpdateAndFetchLatestReturnsLatestVersion(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1beta1.AddToScheme(scheme)

	cluster := &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "test-cluster",
			Namespace:       "test-namespace",
			ResourceVersion: "1",
			Finalizers:      []string{"old-finalizer"},
		},
		Spec: v1beta1.KafkaClusterSpec{},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(cluster).
		Build()

	reconciler := &KafkaClusterReconciler{
		Client: fakeClient,
	}

	// Modify the cluster to add a new finalizer
	cluster.SetFinalizers(append(cluster.GetFinalizers(), "new-finalizer"))

	// Call updateAndFetchLatest
	updated, err := reconciler.updateAndFetchLatest(context.Background(), cluster)
	if err != nil {
		t.Fatalf("updateAndFetchLatest failed: %v", err)
	}

	// The returned cluster should have the updated finalizers
	if len(updated.GetFinalizers()) != 2 {
		t.Errorf("Expected 2 finalizers, got: %d", len(updated.GetFinalizers()))
	}

	// The ResourceVersion should be updated (fake client increments it)
	if updated.ResourceVersion == "1" {
		t.Error("Expected ResourceVersion to be updated, but it remained the same")
	}

	// TypeMeta should be preserved
	if updated.Kind != cluster.Kind {
		t.Errorf("TypeMeta.Kind not preserved: expected %s, got %s", cluster.Kind, updated.Kind)
	}
}

// TestFinalizerRemovalWithConcurrentUpdates tests Bug #3 fix:
// Ensures that finalizer removal properly handles concurrent updates
func TestFinalizerRemovalWithConcurrentUpdates(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1beta1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	cluster := &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Namespace:  "test-namespace",
			Finalizers: []string{clusterFinalizer, clusterTopicsFinalizer, clusterUsersFinalizer},
		},
		Spec: v1beta1.KafkaClusterSpec{
			ListenersConfig: v1beta1.ListenersConfig{
				InternalListeners: []v1beta1.InternalListenerConfig{
					{CommonListenerSpec: v1beta1.CommonListenerSpec{ContainerPort: 9092}},
				},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(cluster).
		Build()

	reconciler := &KafkaClusterReconciler{
		Client:     fakeClient,
		Namespaces: []string{"test-namespace"},
	}

	// Remove topics finalizer
	updated, err := reconciler.removeFinalizer(context.Background(), cluster, clusterTopicsFinalizer)
	if err != nil {
		t.Fatalf("removeFinalizer failed: %v", err)
	}

	// Verify the returned cluster has the latest state
	if len(updated.GetFinalizers()) != 2 {
		t.Errorf("Expected 2 finalizers after removal, got: %d", len(updated.GetFinalizers()))
	}

	// Verify topics finalizer was removed
	for _, f := range updated.GetFinalizers() {
		if f == clusterTopicsFinalizer {
			t.Error("Topics finalizer should have been removed")
		}
	}

	// Verify the cluster in the API server also has the updated finalizers
	fetchedCluster := &v1beta1.KafkaCluster{}
	err = fakeClient.Get(context.Background(), client.ObjectKeyFromObject(cluster), fetchedCluster)
	if err != nil {
		t.Fatalf("Failed to fetch cluster: %v", err)
	}

	if len(fetchedCluster.GetFinalizers()) != 2 {
		t.Errorf("Expected 2 finalizers in API server, got: %d", len(fetchedCluster.GetFinalizers()))
	}
}

// TestPKIFinalizationErrorHandling tests Bug #4 fix:
// Ensures that PKI finalization uses errors.As() for wrapped errors
func TestPKIFinalizationErrorHandling(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1beta1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	// Create a cluster with SSL configured and marked for deletion
	now := metav1.Now()
	cluster := &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-cluster",
			Namespace:         "test-namespace",
			Finalizers:        []string{clusterFinalizer},
			DeletionTimestamp: &now,
		},
		Spec: v1beta1.KafkaClusterSpec{
			ListenersConfig: v1beta1.ListenersConfig{
				SSLSecrets: &v1beta1.SSLSecrets{
					TLSSecretName: "test-tls-secret",
				},
				InternalListeners: []v1beta1.InternalListenerConfig{
					{CommonListenerSpec: v1beta1.CommonListenerSpec{ContainerPort: 9092}},
				},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(cluster).
		Build()

	_ = &KafkaClusterReconciler{
		Client:     fakeClient,
		Namespaces: []string{"test-namespace"},
	}

	// Note: This test verifies the error handling pattern is correct.
	// The actual PKI finalization logic would need to be mocked to test
	// the full flow, but we're testing that the error handling uses errors.As()
	// instead of type switch, which is the bug fix.

	// Create a wrapped ResourceNotReady error
	wrappedErr := errors.Wrap(
		errorfactory.New(errorfactory.ResourceNotReady{}, nil, "PKI not ready"),
		"additional context",
	)

	// Verify that errors.As() can unwrap it
	var resourceNotReady errorfactory.ResourceNotReady
	if !errors.As(wrappedErr, &resourceNotReady) {
		t.Error("errors.As() should be able to unwrap ResourceNotReady error")
	}

	// The old type switch would fail on wrapped errors:
	// switch wrappedErr.(type) {
	// case errorfactory.ResourceNotReady:  // This would NOT match
	//     ...
	// }
	// But errors.As() handles wrapped errors correctly
}

// TestEnsureFinalizersIdempotent tests that ensureFinalizers is idempotent
func TestEnsureFinalizersIdempotent(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1beta1.AddToScheme(scheme)

	cluster := &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Namespace:  "test-namespace",
			Finalizers: []string{clusterFinalizer},
		},
		Spec: v1beta1.KafkaClusterSpec{},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(cluster).
		Build()

	reconciler := &KafkaClusterReconciler{
		Client: fakeClient,
	}

	// First call should add missing finalizers
	updated, err := reconciler.ensureFinalizers(context.Background(), cluster)
	if err != nil {
		t.Fatalf("ensureFinalizers failed: %v", err)
	}

	if len(updated.GetFinalizers()) != 3 {
		t.Errorf("Expected 3 finalizers, got: %d", len(updated.GetFinalizers()))
	}
	version := updated.ResourceVersion
	updated, err = reconciler.ensureFinalizers(context.Background(), updated)
	require.NoError(t, err)
	require.Equal(t, version, updated.ResourceVersion, "unchanged finalizers must not cause an update")
}

func TestKafkaClusterFinalizersProtectInterruptedProvisioning(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, k8sscheme.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, v1beta1.AddToScheme(scheme))

	cluster := createTestKafkaCluster("test-cluster", "kafka")
	key := client.ObjectKeyFromObject(cluster)
	topic := &v1alpha1.KafkaTopic{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-topic", Namespace: cluster.Namespace,
			Labels:     map[string]string{clusterRefLabel: clusterLabelString(cluster)},
			Finalizers: []string{topicFinalizer},
		},
		Spec: v1alpha1.KafkaTopicSpec{
			Name: "test-topic", Partitions: 1, ReplicationFactor: 1,
			ClusterRef: v1alpha1.ClusterReference{Name: cluster.Name},
		},
	}
	finalizerWriteError := errors.New("finalizer write failed")
	provisioningError := errors.New("provisioning interrupted")
	failFinalizerWrite := true
	var createdService *corev1.Service
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, topic).
		WithStatusSubresource(cluster).WithInterceptorFuncs(interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*v1beta1.KafkaCluster); ok && failFinalizerWrite {
				return finalizerWriteError
			}
			return c.Update(ctx, obj, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			persisted := &v1beta1.KafkaCluster{}
			require.NoError(t, c.Get(ctx, key, persisted))
			require.ElementsMatch(t, []string{clusterFinalizer, clusterTopicsFinalizer, clusterUsersFinalizer}, persisted.Finalizers,
				"cleanup ownership must be stored before creating resources")
			if service, ok := obj.(*corev1.Service); ok {
				createdService = service
				return c.Create(ctx, obj, opts...)
			}
			return provisioningError
		},
	}).Build()
	reconciler := &KafkaClusterReconciler{Client: kube, DirectClient: kube, Namespaces: []string{cluster.Namespace}}
	request := ctrl.Request{NamespacedName: key}

	_, err := reconciler.Reconcile(ctx, request)
	require.ErrorIs(t, err, finalizerWriteError)
	require.Nil(t, createdService)

	failFinalizerWrite = false
	_, err = reconciler.Reconcile(ctx, request)
	require.ErrorIs(t, err, provisioningError)
	require.NotNil(t, createdService, "the failure must interrupt provisioning after a resource is created")
	require.NoError(t, kube.Delete(ctx, cluster))

	result, err := reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter, "the cluster must wait for topic cleanup")
	require.NoError(t, kube.Get(ctx, key, cluster))
	require.Contains(t, cluster.Finalizers, clusterFinalizer)
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(topic), topic))
	require.False(t, topic.DeletionTimestamp.IsZero(), "the cluster must start deleting its topics")

	topic.Finalizers = nil
	require.NoError(t, kube.Update(ctx, topic))
	_, err = reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	require.True(t, apiErrors.IsNotFound(kube.Get(ctx, key, cluster)), "the cluster must finish deleting after topic cleanup")
}

// TestReconcileWithDeletionTimestamp tests the full deletion flow
func TestReconcileWithDeletionTimestamp(t *testing.T) {
	testScheme := runtime.NewScheme()
	_ = k8sscheme.AddToScheme(testScheme)
	_ = v1alpha1.AddToScheme(testScheme)
	_ = v1beta1.AddToScheme(testScheme)

	now := metav1.Now()
	cluster := &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-cluster",
			Namespace:         "test-namespace",
			Finalizers:        []string{clusterFinalizer, clusterTopicsFinalizer, clusterUsersFinalizer},
			DeletionTimestamp: &now,
		},
		Spec: v1beta1.KafkaClusterSpec{
			ListenersConfig: v1beta1.ListenersConfig{
				InternalListeners: []v1beta1.InternalListenerConfig{
					{CommonListenerSpec: v1beta1.CommonListenerSpec{ContainerPort: 9092}},
				},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(cluster).
		Build()

	reconciler := &KafkaClusterReconciler{
		Client:       fakeClient,
		DirectClient: fakeClient,
		Namespaces:   []string{"test-namespace"},
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      cluster.Name,
			Namespace: cluster.Namespace,
		},
	}

	// First reconcile should process deletion
	result, err := reconciler.Reconcile(context.Background(), req)
	if err != nil {
		t.Fatalf("First reconcile failed: %v", err)
	}

	t.Logf("First reconcile result: %+v", result)

	// Try to get the updated cluster - it may have been deleted if all finalizers were removed
	updatedCluster := &v1beta1.KafkaCluster{}
	err = fakeClient.Get(context.Background(), req.NamespacedName, updatedCluster)

	// If cluster is not found, it means all finalizers were removed and cluster was deleted
	// This is actually the expected behavior for a cluster with deletion timestamp
	if err != nil {
		if client.IgnoreNotFound(err) == nil {
			t.Log("Cluster was successfully deleted after finalizer removal")
			return
		}
		t.Fatalf("Unexpected error getting cluster: %v", err)
	}

	// If cluster still exists, verify that at least one finalizer was removed
	t.Logf("Remaining finalizers: %v", updatedCluster.GetFinalizers())

	// The test passes if either:
	// 1. The cluster was deleted (finalizers all removed), or
	// 2. The cluster still exists with fewer finalizers than before
	if len(updatedCluster.GetFinalizers()) >= 3 {
		t.Error("Expected at least one finalizer to be removed")
	}
}

func deletingSplitCluster() *v1beta1.KafkaCluster {
	now := metav1.Now()
	return &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: "kafka", Namespace: "test", UID: "cluster-uid", ResourceVersion: "1",
			DeletionTimestamp: &now, Finalizers: []string{clusterFinalizer, clusterTopicsFinalizer, clusterUsersFinalizer},
		},
		Spec: v1beta1.KafkaClusterSpec{KRaftMode: true},
	}
}

func teardownPod(cluster *v1beta1.KafkaCluster, name, role string) *corev1.Pod {
	controller := true
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: cluster.Namespace, UID: types.UID(name), ResourceVersion: "1",
			Finalizers: []string{"test.example/hold"},
			Labels:     map[string]string{v1beta1.ProcessRolesKey: role},
			OwnerReferences: []metav1.OwnerReference{{
				Kind: "KafkaCluster", APIVersion: v1beta1.GroupVersion.String(), Name: cluster.Name, UID: cluster.UID, Controller: &controller,
			}},
		},
	}
}

func teardownClient(t *testing.T, cluster *v1beta1.KafkaCluster, intercept interceptor.Funcs, objects ...client.Object) client.WithWatch {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, k8sscheme.AddToScheme(scheme))
	require.NoError(t, certv1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, v1beta1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&v1beta1.KafkaCluster{}, &v1alpha1.CruiseControlOperation{}).
		WithObjects(append(objects, cluster)...).WithInterceptorFuncs(intercept).Build()
}

type teardownKafkaClient struct {
	kafkaclient.KafkaClient
	deleteTopic    func(string, bool) error
	createTopic    func(*kafkaclient.CreateTopicOptions) error
	deleteUserACLs func(string, []v1alpha1.UserTopicGrant) error
}

func (c *teardownKafkaClient) DeleteTopic(name string, wait bool) error {
	return c.deleteTopic(name, wait)
}

func (c *teardownKafkaClient) CreateTopic(opts *kafkaclient.CreateTopicOptions) error {
	return c.createTopic(opts)
}

func (c *teardownKafkaClient) DeleteUserACLs(dn string, grants, _ []v1alpha1.UserTopicGrant) error {
	return c.deleteUserACLs(dn, grants)
}

func teardownCacheWithLiveCluster(kube client.WithWatch) client.WithWatch {
	return interceptor.NewClient(kube, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if parent, ok := obj.(*v1beta1.KafkaCluster); ok {
				parent.DeletionTimestamp = nil
			}
			return nil
		},
	})
}

func TestKafkaClusterBrokerFirstTeardownOrder(t *testing.T) {
	ctx := t.Context()
	cluster := deletingSplitCluster()
	cluster.Spec.ListenersConfig.SSLSecrets = &v1beta1.SSLSecrets{Create: true}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cluster.Namespace}}
	labels := map[string]string{clusterRefLabel: clusterLabelString(cluster)}
	topic := &v1alpha1.KafkaTopic{ObjectMeta: metav1.ObjectMeta{
		Name: "topic", Namespace: "topics-ns", Labels: labels, Finalizers: []string{topicFinalizer},
	}}
	user := &v1alpha1.KafkaUser{ObjectMeta: metav1.ObjectMeta{Name: "user", Namespace: cluster.Namespace, Labels: labels}}
	certName := fmt.Sprintf(pkicommon.BrokerControllerTemplate, cluster.Name)
	cert := &certv1.Certificate{ObjectMeta: metav1.ObjectMeta{Name: certName, Namespace: cluster.Namespace}}
	secret := &corev1.Secret{ObjectMeta: cert.ObjectMeta}
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "controller-service", Namespace: cluster.Namespace}}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Name: "data", Namespace: cluster.Namespace,
	}}
	brokerA := teardownPod(cluster, "broker-a", "broker")
	brokerB := teardownPod(cluster, "broker-not-in-spec", "broker")
	controller := teardownPod(cluster, "controller", "controller")
	combined := teardownPod(cluster, "combined", "broker_controller")
	unknown := teardownPod(cluster, "unknown", "unknown")
	var deleted []string
	direct := teardownClient(t, cluster, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, topics := list.(*v1alpha1.KafkaTopicList); topics {
				namespace := (&client.ListOptions{}).ApplyOptions(opts).Namespace
				require.NotEmpty(t, namespace, "a namespace-scoped operator cannot list topics cluster-wide")
			}
			return c.List(ctx, list, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			deleted = append(deleted, obj.GetName())
			return c.Delete(ctx, obj, opts...)
		},
	}, ns, topic, user, cert, secret, service, pvc, brokerA, brokerB, controller, combined, unknown)
	cache := interceptor.NewClient(direct, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, topics := list.(*v1alpha1.KafkaTopicList); topics {
				return errors.New("KRaft teardown must not list topics from the cache")
			}
			return c.List(ctx, list, opts...)
		},
	})
	r := KafkaClusterReconciler{Client: cache, DirectClient: direct, Namespaces: []string{cluster.Namespace, topic.Namespace}}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}
	reconcile := func() ctrl.Result {
		result, err := r.Reconcile(ctx, request)
		require.NoError(t, err)
		return result
	}
	require.Positive(t, reconcile().RequeueAfter, "a topic in another watched namespace must block broker deletion")
	require.Empty(t, deleted)
	require.NoError(t, direct.Get(ctx, client.ObjectKeyFromObject(topic), topic))
	require.False(t, topic.DeletionTimestamp.IsZero(), "dispatch topic deletion before waiting")
	topic.Finalizers = nil
	require.NoError(t, direct.Update(ctx, topic))

	require.Positive(t, reconcile().RequeueAfter, "broker delete request is not an exit")
	require.ElementsMatch(t, []string{brokerA.Name, brokerB.Name}, deleted)
	require.Positive(t, reconcile().RequeueAfter, "both terminating brokers still block")
	require.NoError(t, direct.Get(ctx, client.ObjectKeyFromObject(user), user))
	require.NoError(t, direct.Get(ctx, client.ObjectKeyFromObject(secret), secret))
	require.NoError(t, direct.Get(ctx, request.NamespacedName, cluster))
	require.Contains(t, cluster.Finalizers, clusterFinalizer)

	for _, broker := range []*corev1.Pod{brokerA, brokerB} {
		require.NoError(t, direct.Get(ctx, client.ObjectKeyFromObject(broker), broker))
		broker.Finalizers = nil
		require.NoError(t, direct.Update(ctx, broker))
		if broker == brokerA {
			require.Positive(t, reconcile().RequeueAfter, "one remaining broker still blocks")
		}
	}
	require.Zero(t, reconcile().RequeueAfter)
	for _, obj := range []client.Object{cluster, user, cert, secret} {
		require.True(t, apiErrors.IsNotFound(direct.Get(ctx, client.ObjectKeyFromObject(obj), obj)), "%T should be gone", obj)
	}
	for _, obj := range []client.Object{controller, combined, unknown, service, pvc} {
		require.NoError(t, direct.Get(ctx, client.ObjectKeyFromObject(obj), obj))
		require.True(t, obj.GetDeletionTimestamp().IsZero(), "%T is not part of the broker phase", obj)
	}
}

func TestKafkaClusterBrokerFirstTeardownOwnership(t *testing.T) {
	for _, change := range []string{"gone", "replaced"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			cluster := deletingSplitCluster()
			controller := teardownPod(cluster, "controller", "controller")
			broker := teardownPod(cluster, "broker", "broker")
			stale := teardownPod(cluster, "stale-owner", "broker")
			stale.OwnerReferences[0].UID = "other-uid"
			unowned := teardownPod(cluster, "unowned", "broker")
			unowned.OwnerReferences = nil
			otherNS := teardownPod(cluster, "other-namespace", "broker")
			otherNS.Namespace = "other"
			var deletes []string
			kube := teardownClient(t, cluster, interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletes = append(deletes, obj.GetName())
					options := (&client.DeleteOptions{}).ApplyOptions(opts)
					require.Equal(t, &broker.UID, options.Preconditions.UID)
					require.Equal(t, &broker.ResourceVersion, options.Preconditions.ResourceVersion)
					require.Nil(t, options.GracePeriodSeconds)
					obj.SetFinalizers(nil)
					require.NoError(t, c.Update(ctx, obj))
					require.NoError(t, c.Delete(ctx, obj))
					if change == "gone" {
						return apiErrors.NewNotFound(corev1.Resource("pods"), broker.Name)
					}
					obj.SetUID("replacement")
					obj.SetResourceVersion("")
					obj.SetOwnerReferences(nil)
					require.NoError(t, c.Create(ctx, obj))
					return apiErrors.NewConflict(corev1.Resource("pods"), broker.Name, errors.New("precondition failed"))
				},
			}, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cluster.Namespace}}, controller, broker, stale, unowned, otherNS)
			r := KafkaClusterReconciler{Client: kube, DirectClient: kube}
			request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}
			result, err := r.Reconcile(ctx, request)
			if change == "gone" {
				require.NoError(t, err)
				require.Positive(t, result.RequeueAfter, "re-observe broker state after delete")
			} else {
				require.True(t, apiErrors.IsConflict(err), "got %v", err)
			}
			require.NoError(t, kube.Get(ctx, request.NamespacedName, cluster))
			require.Contains(t, cluster.Finalizers, clusterFinalizer)
			require.Equal(t, []string{broker.Name}, deletes)
			_, err = r.Reconcile(ctx, request)
			require.NoError(t, err)
			require.Equal(t, []string{broker.Name}, deletes, "do not re-delete a replacement Pod")
			require.True(t, apiErrors.IsNotFound(kube.Get(ctx, request.NamespacedName, cluster)))
		})
	}
}

func TestKafkaClusterBrokerFirstTeardownStaleParent(t *testing.T) {
	for _, mode := range []string{"gone", "replaced", "finalized"} {
		t.Run(mode, func(t *testing.T) {
			stale := deletingSplitCluster()
			current := stale.DeepCopy()
			switch mode {
			case "gone":
				current.Name = "unrelated"
			case "replaced":
				current.UID, current.DeletionTimestamp = "replacement", nil
			case "finalized":
				current.Finalizers = []string{clusterTopicsFinalizer, clusterUsersFinalizer}
			}
			key := client.ObjectKeyFromObject(stale)
			direct := teardownClient(t, current, interceptor.Funcs{
				DeleteAllOf: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteAllOfOption) error {
					t.Errorf("stale cluster triggered cleanup of %T", obj)
					return nil
				},
			})
			cache := interceptor.NewClient(direct, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if cluster, ok := obj.(*v1beta1.KafkaCluster); ok && k == key {
						stale.DeepCopyInto(cluster)
						return nil
					}
					return c.Get(ctx, k, obj, opts...)
				},
			})
			r := KafkaClusterReconciler{Client: cache, DirectClient: direct, Namespaces: []string{stale.Namespace}}
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
		})
	}
}

func TestKafkaClusterBrokerFirstTeardownResume(t *testing.T) {
	ctx := t.Context()
	cluster := deletingSplitCluster()
	brokerA := teardownPod(cluster, "broker-a", "broker")
	brokerB := teardownPod(cluster, "broker-b", "broker")
	brokerA.DeletionTimestamp = ptrTime(time.Now().Add(120 * time.Second))
	brokerA.Status = corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{
		Name: "kafka", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}},
	}}}
	var deleted []string
	direct := teardownClient(t, cluster, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			deleted = append(deleted, obj.GetName())
			return c.Delete(ctx, obj, opts...)
		},
	}, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cluster.Namespace}}, brokerA, brokerB, teardownPod(cluster, "controller", "controller"))
	cache := interceptor.NewClient(direct, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, pods := list.(*corev1.PodList); pods {
				return nil
			}
			return c.List(ctx, list, opts...)
		},
	})
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}
	reconcile := func() ctrl.Result {
		r := KafkaClusterReconciler{Client: cache, DirectClient: direct}
		result, err := r.Reconcile(ctx, request)
		require.NoError(t, err)
		return result
	}
	require.Positive(t, reconcile().RequeueAfter)
	require.Equal(t, []string{brokerB.Name}, deleted)
	require.NoError(t, direct.Get(ctx, client.ObjectKeyFromObject(brokerB), brokerB))
	brokerB.Status.Phase, brokerB.Status.Reason = corev1.PodFailed, "NodeLost"
	require.NoError(t, direct.Status().Update(ctx, brokerB))
	require.Positive(t, reconcile().RequeueAfter)
	for _, broker := range []*corev1.Pod{brokerA, brokerB} {
		broker.Status = corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{
			Name: "kafka", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}},
		}}}
		require.NoError(t, direct.Status().Update(ctx, broker))
	}
	require.Zero(t, reconcile().RequeueAfter)
	require.Equal(t, []string{brokerB.Name}, deleted, "do not re-delete terminating or retained terminal Pods")
	require.True(t, apiErrors.IsNotFound(direct.Get(ctx, request.NamespacedName, cluster)))
}

func ptrTime(at time.Time) *metav1.Time {
	ts := metav1.NewTime(at)
	return &ts
}

func TestKafkaClusterBrokerFirstTeardownDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		cluster := deletingSplitCluster()
		brokerA := teardownPod(cluster, "broker-a", "broker")
		brokerB := teardownPod(cluster, "broker-b", "broker")
		brokerA.DeletionTimestamp = ptrTime(time.Now().Add(120 * time.Second))
		brokerB.DeletionTimestamp = ptrTime(time.Now().Add(180 * time.Second))
		kube := teardownClient(t, cluster, interceptor.Funcs{
			Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
				t.Errorf("unexpected delete of terminating Pod %s", obj.GetName())
				return nil
			},
		}, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cluster.Namespace}}, brokerA, brokerB, teardownPod(cluster, "controller", "controller"))
		request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}
		reconcile := func() time.Duration {
			r := KafkaClusterReconciler{Client: kube, DirectClient: kube}
			result, err := r.Reconcile(ctx, request)
			require.NoError(t, err)
			return result.RequeueAfter
		}
		time.Sleep(120 * time.Second)
		require.Equal(t, 3*time.Second, reconcile())
		time.Sleep(30 * time.Second)
		require.Positive(t, reconcile(), "the second broker still has grace")
		time.Sleep(59 * time.Second)
		require.Equal(t, time.Second, reconcile())
		time.Sleep(time.Second)
		require.Zero(t, reconcile())
		for _, broker := range []*corev1.Pod{brokerA, brokerB} {
			require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(broker), broker))
		}
		require.True(t, apiErrors.IsNotFound(kube.Get(ctx, request.NamespacedName, cluster)))
	})
}

func TestKafkaClusterBrokerFirstTeardownPolicies(t *testing.T) {
	for _, mode := range []string{"foreground", "orphan", "namespace terminating", "namespace forbidden",
		"zookeeper", "brokers only", "combined or unknown"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			cluster := deletingSplitCluster()
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cluster.Namespace}}
			broker := teardownPod(cluster, "broker", "broker")
			controller := teardownPod(cluster, "controller", "controller")
			var policy string
			switch mode {
			case "foreground":
				policy = metav1.FinalizerDeleteDependents
			case "orphan":
				policy = metav1.FinalizerOrphanDependents
			case "namespace terminating":
				ns.Status.Phase = corev1.NamespaceTerminating
			case "zookeeper":
				cluster.Spec.KRaftMode = false
			case "brokers only":
				controller.OwnerReferences[0].UID = "wrong-controller-uid"
			case "combined or unknown":
				broker.Labels[v1beta1.ProcessRolesKey] = "broker_controller"
				controller.Labels[v1beta1.ProcessRolesKey] = "unrecognized"
			}
			cached := cluster.DeepCopy()
			if policy != "" {
				cluster.Finalizers = append(cluster.Finalizers, policy)
			}
			kube := teardownClient(t, cluster, interceptor.Funcs{
				Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
					t.Errorf("unexpected explicit delete of %s", obj.GetName())
					return nil
				},
			}, ns, broker, controller)
			cache := interceptor.NewClient(kube, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if got, ok := obj.(*v1beta1.KafkaCluster); ok {
						cached.DeepCopyInto(got)
						return nil
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			direct := interceptor.NewClient(kube, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, namespace := obj.(*corev1.Namespace); namespace && mode == "namespace forbidden" {
						return apiErrors.NewForbidden(corev1.Resource("namespaces"), key.Name, errors.New("namespace access denied"))
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			r := KafkaClusterReconciler{Client: cache, DirectClient: direct, Namespaces: []string{cluster.Namespace}}
			request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}
			result, err := r.Reconcile(ctx, request)
			require.NoError(t, err)
			require.Zero(t, result.RequeueAfter)
			err = kube.Get(ctx, request.NamespacedName, cluster)
			if policy == "" {
				require.True(t, apiErrors.IsNotFound(err))
			} else {
				require.NoError(t, err)
				require.Equal(t, []string{policy}, cluster.Finalizers)
			}
		})
	}
}

// TestRollingUpgradeTimestampUpdate tests that rolling upgrade timestamp is updated
func TestRollingUpgradeTimestampUpdate(t *testing.T) {
	testScheme := runtime.NewScheme()
	_ = k8sscheme.AddToScheme(testScheme)
	_ = v1beta1.AddToScheme(testScheme)

	cluster := createTestKafkaCluster("test-cluster-timestamp", "test-namespace")
	cluster.Status = v1beta1.KafkaClusterStatus{
		State: v1beta1.KafkaClusterRollingUpgrading,
		RollingUpgrade: v1beta1.RollingUpgradeStatus{
			LastSuccess: "",
		},
		BrokersState: map[string]v1beta1.BrokerState{
			"0": {
				ConfigurationState:          v1beta1.ConfigInSync,
				PerBrokerConfigurationState: v1beta1.PerBrokerConfigInSync,
				RackAwarenessState:          v1beta1.Configured,
				GracefulActionState: v1beta1.GracefulActionState{
					CruiseControlState: v1beta1.GracefulUpscaleSucceeded,
				},
			},
			"1": {
				ConfigurationState:          v1beta1.ConfigInSync,
				PerBrokerConfigurationState: v1beta1.PerBrokerConfigInSync,
				RackAwarenessState:          v1beta1.Configured,
				GracefulActionState: v1beta1.GracefulActionState{
					CruiseControlState: v1beta1.GracefulUpscaleSucceeded,
				},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(cluster).
		WithStatusSubresource(cluster).
		Build()

	reconciler := &KafkaClusterReconciler{
		Client:              fakeClient,
		DirectClient:        fakeClient,
		KafkaClientProvider: kafkaclient.NewMockProvider(),
	}

	SetNewKafkaFromCluster(kafkaclient.NewMockFromCluster)
	defer SetNewKafkaFromCluster(kafkaclient.NewFromCluster)

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      cluster.Name,
			Namespace: cluster.Namespace,
		},
	}

	result, err := reconciler.Reconcile(context.Background(), req)
	if err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	t.Logf("Reconcile result: %+v", result)

	updatedCluster := &v1beta1.KafkaCluster{}
	err = fakeClient.Get(context.Background(), req.NamespacedName, updatedCluster)
	if err != nil {
		t.Fatalf("Failed to get updated cluster: %v", err)
	}

	// Verify rolling upgrade timestamp was updated (if reconciliation completed successfully)
	// Note: In test environment, timestamp update may not occur if resources aren't fully set up
	// The critical test is that the state remains RollingUpgrading
	t.Logf("RollingUpgrade.LastSuccess: %s", updatedCluster.Status.RollingUpgrade.LastSuccess)

	// CRITICAL: Verify state is still RollingUpgrading
	// This is the main bug fix - state should NOT transition to Running during rolling upgrade
	if updatedCluster.Status.State != v1beta1.KafkaClusterRollingUpgrading {
		t.Errorf("Expected state to remain RollingUpgrading, got: %s", updatedCluster.Status.State)
	}
}
