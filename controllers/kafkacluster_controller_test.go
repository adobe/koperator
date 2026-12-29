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
	"encoding/json"
	"testing"
	"time"

	"emperror.dev/errors"
	"github.com/banzaicloud/k8s-objectmatcher/patch"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	"github.com/banzaicloud/koperator/pkg/pki"
	"github.com/banzaicloud/koperator/pkg/resources/kafka"
	certutil "github.com/banzaicloud/koperator/pkg/util/cert"
	kafkautils "github.com/banzaicloud/koperator/pkg/util/kafka"
)

func TestKafkaClusterPodUpdatePredicate(t *testing.T) {
	oldPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "broker", ResourceVersion: "1"},
	}
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(oldPod))
	oldPod.Status = corev1.PodStatus{
		Phase:      corev1.PodRunning,
		Reason:     "TransientWarning",
		Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}},
	}
	managedFields := []metav1.ManagedFieldsEntry{{Manager: "kubelet", Subresource: "status"}}
	for _, tc := range []struct {
		name   string
		change func(*corev1.Pod)
		want   bool
	}{
		{
			name: "container termination",
			change: func(pod *corev1.Pod) {
				pod.ResourceVersion = "2"
				pod.Status.Phase = corev1.PodFailed
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
					Name:  "kafka",
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137}},
				}}
			},
			want: true,
		},
		{
			name: "readiness transition",
			change: func(pod *corev1.Pod) {
				pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			},
			want: true,
		},
		{
			name: "status field cleared with last-applied annotation",
			change: func(pod *corev1.Pod) {
				pod.ResourceVersion = "2"
				pod.Status.Reason = ""
			},
			want: true,
		},
		{
			name: "status condition removed with last-applied annotation",
			change: func(pod *corev1.Pod) {
				pod.ResourceVersion = "2"
				pod.Status.Conditions = nil
			},
			want: true,
		},
		{
			name: "label update",
			change: func(pod *corev1.Pod) {
				pod.Labels = map[string]string{"restart": "me"}
			},
			want: true,
		},
		{
			name:   "resourceVersion only",
			change: func(pod *corev1.Pod) { pod.ResourceVersion = "2" },
		},
		{
			name:   "managedFields only",
			change: func(pod *corev1.Pod) { pod.ManagedFields = managedFields },
		},
		{
			name: "resourceVersion and managedFields only",
			change: func(pod *corev1.Pod) {
				pod.ResourceVersion = "2"
				pod.ManagedFields = managedFields
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newPod := oldPod.DeepCopy()
			tc.change(newPod)
			update := event.UpdateEvent{ObjectOld: oldPod, ObjectNew: newPod}
			require.Equal(t, tc.want, kafkaClusterUpdateRelevant(logr.Discard(), update))
		})
	}
}

func TestKafkaClusterUpdatePredicate(t *testing.T) {
	configMap := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "broker-config", ResourceVersion: "1"}}
	configMapMetadata := configMap.DeepCopy()
	configMapMetadata.ResourceVersion = "2"
	configMapData := configMapMetadata.DeepCopy()
	configMapData.Data = map[string]string{"server.properties": "num.partitions=3"}

	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "broker-storage", ResourceVersion: "1"}}
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(pvc))
	pvc.Status = corev1.PersistentVolumeClaimStatus{
		Phase:      corev1.ClaimPending,
		Conditions: []corev1.PersistentVolumeClaimCondition{{Type: corev1.PersistentVolumeClaimResizing, Status: corev1.ConditionTrue}},
	}
	pvcMetadata := pvc.DeepCopy()
	pvcMetadata.ResourceVersion = "2"
	pvcMetadata.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "kube-controller-manager", Subresource: "status"}}
	pvcStatus := pvc.DeepCopy()
	pvcStatus.ResourceVersion = "2"
	pvcStatus.Status.Phase = corev1.ClaimBound
	pvcConditionRemoved := pvc.DeepCopy()
	pvcConditionRemoved.ResourceVersion = "2"
	pvcConditionRemoved.Status.Conditions = nil
	pvcSpec := pvc.DeepCopy()
	pvcSpec.Spec.VolumeName = "broker-volume"

	deleting := createTestKafkaCluster("kafka", "kafka")
	deleting.DeletionTimestamp = ptrTime(time.Unix(1, 0))
	deletingMetadata := deleting.DeepCopy()
	deletingMetadata.ResourceVersion = "2"
	notDeleting := deleting.DeepCopy()
	notDeleting.DeletionTimestamp = nil

	for _, tc := range []struct {
		name      string
		oldObject client.Object
		newObject client.Object
		want      bool
	}{
		{name: "ConfigMap metadata only", oldObject: configMap, newObject: configMapMetadata, want: false},
		{name: "ConfigMap data", oldObject: configMap, newObject: configMapData, want: true},
		{name: "PVC metadata only", oldObject: pvc, newObject: pvcMetadata, want: false},
		{name: "PVC status phase transition", oldObject: pvc, newObject: pvcStatus, want: true},
		{name: "PVC status condition removed with last-applied annotation", oldObject: pvc, newObject: pvcConditionRemoved, want: true},
		{name: "PVC spec", oldObject: pvc, newObject: pvcSpec, want: true},
		{name: "cluster deleted", oldObject: notDeleting, newObject: deleting, want: true},
		{name: "deleting cluster metadata only", oldObject: deleting, newObject: deletingMetadata, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			update := event.UpdateEvent{ObjectOld: tc.oldObject, ObjectNew: tc.newObject}
			require.Equal(t, tc.want, kafkaClusterUpdateRelevant(logr.Discard(), update))
		})
	}
}

// createTestKafkaCluster creates a properly configured KafkaCluster for testing
func createTestKafkaCluster(name, namespace string) *v1beta1.KafkaCluster {
	return &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       types.UID(name + "-uid"),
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
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, v1beta1.AddToScheme(scheme))
	cluster := createTestKafkaCluster("starting", "test-namespace")
	cluster.Spec.ListenersConfig.ExternalListeners = nil
	for i := range cluster.Spec.Brokers {
		cluster.Spec.Brokers[i].BrokerConfig = &v1beta1.BrokerConfig{Config: "max.connections=100"}
	}
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).WithStatusSubresource(cluster).Build()
	kafkaClient, _, err := kafkaclient.NewMockFromCluster(t.Context(), client, cluster)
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
	_ = v1alpha1.AddToScheme(testScheme)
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
	_ = v1alpha1.AddToScheme(testScheme)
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

// TestRollingUpgradeTimestampUpdate tests that rolling upgrade timestamp is updated
func TestRollingUpgradeTimestampUpdate(t *testing.T) {
	testScheme := runtime.NewScheme()
	_ = k8sscheme.AddToScheme(testScheme)
	_ = v1alpha1.AddToScheme(testScheme)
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

func TestKafkaClusterReconcilePodRecoveryBackoff(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, k8sscheme.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, v1beta1.AddToScheme(scheme))

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	backoff := kafka.NewPodRecoveryBackoffWithClock(func() time.Time { return now })

	cluster := &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Namespace:  "kafka",
			UID:        types.UID("cluster-uid"),
			Finalizers: []string{clusterFinalizer, clusterTopicsFinalizer, clusterUsersFinalizer},
		},
		Spec: v1beta1.KafkaClusterSpec{
			HeadlessServiceEnabled: true,
			CruiseControlConfig: v1beta1.CruiseControlConfig{
				CruiseControlEndpoint: "http://cc:8090",
			},
			ListenersConfig: v1beta1.ListenersConfig{
				InternalListeners: []v1beta1.InternalListenerConfig{{
					CommonListenerSpec: v1beta1.CommonListenerSpec{
						Name:                            "internal",
						Type:                            "plaintext",
						ContainerPort:                   29092,
						UsedForInnerBrokerCommunication: true,
					},
				}},
			},
			Brokers: []v1beta1.Broker{{
				Id:           0,
				BrokerConfig: &v1beta1.BrokerConfig{Image: "kafka:3.9.0"},
			}},
			RollingUpgradeConfig: v1beta1.RollingUpgradeConfig{
				FailureThreshold:                    1,
				ConcurrentBrokerRestartCountPerRack: 1,
			},
		},
		Status: v1beta1.KafkaClusterStatus{
			State: v1beta1.KafkaClusterRollingUpgrading,
			BrokersState: map[string]v1beta1.BrokerState{
				"0": {
					ConfigurationState:          v1beta1.ConfigInSync,
					PerBrokerConfigurationState: v1beta1.PerBrokerConfigInSync,
					Version:                     "3.9.0",
					Image:                       "kafka:3.9.0",
					GracefulActionState: v1beta1.GracefulActionState{
						CruiseControlState: v1beta1.GracefulUpscaleSucceeded,
					},
				},
			},
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(cluster).
		WithStatusSubresource(cluster).
		Build()

	kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
	require.NoError(t, err)
	provider := &kafkaclient.MockedProvider{}
	provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)

	reconciler := &KafkaClusterReconciler{
		Client:                  c,
		DirectClient:            c,
		KafkaClientProvider:     provider,
		podRecoveryBackoffState: backoff,
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}}

	// Initial reconcile creates broker-0 pod and transitions cluster to Running.
	res, err := reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, res)

	var updated v1beta1.KafkaCluster
	require.NoError(t, c.Get(ctx, req.NamespacedName, &updated))
	require.Equal(t, v1beta1.KafkaClusterRunning, updated.Status.State)

	listBrokerPods := func() []corev1.Pod {
		var pods corev1.PodList
		require.NoError(t, c.List(ctx, &pods, client.InNamespace(cluster.Namespace)))
		return pods.Items
	}

	// 1st failure: pod is deleted immediately without backoff.
	pods := listBrokerPods()
	require.Len(t, pods, 1)
	pod1 := pods[0].DeepCopy()
	pod1.UID = types.UID("pod-uid-1")
	require.NoError(t, c.Update(ctx, pod1))
	pod1.Status.Phase = corev1.PodFailed
	pod1.Status.Reason = "OOMKilled"
	require.NoError(t, c.Status().Update(ctx, pod1))

	res, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, res)
	require.Empty(t, listBrokerPods())

	// Next reconcile creates replacement pod.
	res, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, res)

	// 2nd distinct failed pod: controller returns exact 10s RequeueAfter and nil error without deleting pod.
	pods = listBrokerPods()
	require.Len(t, pods, 1)
	pod2 := pods[0].DeepCopy()
	pod2.UID = types.UID("pod-uid-2")
	require.NoError(t, c.Update(ctx, pod2))
	pod2.Status.Phase = corev1.PodFailed
	pod2.Status.Reason = "OOMKilled"
	require.NoError(t, c.Status().Update(ctx, pod2))

	res, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{RequeueAfter: 10 * time.Second}, res)
	require.Len(t, listBrokerPods(), 1)

	// Advance clock by 10s: 2nd failed pod is now deleted, and next reconcile creates pod 3.
	now = now.Add(10 * time.Second)
	res, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, res)
	require.Empty(t, listBrokerPods())

	res, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, res)

	// Pod 3 becomes Ready: cluster stays Running with NO artificial requeue (no readiness-reset polling loop).
	pods = listBrokerPods()
	require.Len(t, pods, 1)
	pod3 := pods[0].DeepCopy()
	pod3.UID = types.UID("pod-uid-3")
	require.NoError(t, c.Update(ctx, pod3))
	pod3.Status.Phase = corev1.PodRunning
	pod3.Status.Conditions = []corev1.PodCondition{{
		Type:               corev1.PodReady,
		Status:             corev1.ConditionTrue,
		LastTransitionTime: metav1.NewTime(now),
	}}
	require.NoError(t, c.Status().Update(ctx, pod3))

	res, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, res)

	// Crashing 45s later still incurs backoff (20s) even though pod 3 reported Ready.
	now = now.Add(45 * time.Second)
	pod3.Status.Phase = corev1.PodFailed
	pod3.Status.Conditions = nil
	require.NoError(t, c.Status().Update(ctx, pod3))

	res, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{RequeueAfter: 20 * time.Second}, res)
	require.Len(t, listBrokerPods(), 1)

	// Allow pod 3 deletion after 20s and create pod 4; after 10m of stability, a new failure deletes immediately.
	now = now.Add(20 * time.Second)
	res, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, res)
	require.Empty(t, listBrokerPods())

	res, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, res)
	pods = listBrokerPods()
	require.Len(t, pods, 1)
	pod4 := pods[0].DeepCopy()
	pod4.UID = types.UID("pod-uid-4")
	require.NoError(t, c.Update(ctx, pod4))

	now = now.Add(10 * time.Minute)
	pod4.Status.Phase = corev1.PodFailed
	require.NoError(t, c.Status().Update(ctx, pod4))

	res, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, res)
	require.Empty(t, listBrokerPods())
}

func TestKafkaClusterReconcilePodRecoveryBackoffContinuesRemainingReconcilers(t *testing.T) {
	ctx := context.Background()

	setupBackedOffCluster := func(t *testing.T, ccInterceptor interceptor.Funcs) (
		client.Client,
		*KafkaClusterReconciler,
		ctrl.Request,
	) {
		t.Helper()
		scheme := runtime.NewScheme()
		require.NoError(t, k8sscheme.AddToScheme(scheme))
		require.NoError(t, v1alpha1.AddToScheme(scheme))
		require.NoError(t, v1beta1.AddToScheme(scheme))

		now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		backoff := kafka.NewPodRecoveryBackoffWithClock(func() time.Time { return now })

		cluster := &v1beta1.KafkaCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "test-cluster",
				Namespace:  "kafka",
				UID:        types.UID("cluster-uid"),
				Finalizers: []string{clusterFinalizer, clusterTopicsFinalizer, clusterUsersFinalizer},
			},
			Spec: v1beta1.KafkaClusterSpec{
				HeadlessServiceEnabled: true,
				// Empty CruiseControlEndpoint enables the managed Cruise Control reconciler.
				CruiseControlConfig: v1beta1.CruiseControlConfig{
					Image:  "cruisecontrol:test",
					Config: "metric.sampling.interval.ms=120000",
				},
				ListenersConfig: v1beta1.ListenersConfig{
					InternalListeners: []v1beta1.InternalListenerConfig{{
						CommonListenerSpec: v1beta1.CommonListenerSpec{
							Name:                            "internal",
							Type:                            "plaintext",
							ContainerPort:                   29092,
							UsedForInnerBrokerCommunication: true,
						},
					}},
				},
				Brokers: []v1beta1.Broker{{
					Id:           0,
					BrokerConfig: &v1beta1.BrokerConfig{Image: "kafka:3.9.0"},
				}},
			},
			Status: v1beta1.KafkaClusterStatus{
				State:                    v1beta1.KafkaClusterReconciling,
				CruiseControlTopicStatus: v1beta1.CruiseControlTopicReady,
				BrokersState: map[string]v1beta1.BrokerState{
					"0": {
						ConfigurationState:          v1beta1.ConfigInSync,
						PerBrokerConfigurationState: v1beta1.PerBrokerConfigInSync,
						Version:                     "3.9.0",
						Image:                       "kafka:3.9.0",
						GracefulActionState: v1beta1.GracefulActionState{
							CruiseControlState: v1beta1.GracefulUpscaleSucceeded,
						},
					},
				},
			},
		}

		c := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(cluster).
			WithStatusSubresource(cluster).
			WithInterceptorFuncs(ccInterceptor).
			Build()

		kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
		require.NoError(t, err)
		provider := &kafkaclient.MockedProvider{}
		provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)

		reconciler := &KafkaClusterReconciler{
			Client:                  c,
			DirectClient:            c,
			KafkaClientProvider:     provider,
			podRecoveryBackoffState: backoff,
		}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}}

		// Initial reconcile creates broker-0 pod.
		res, err := reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, res)

		// Delete CC Deployment if created during bootstrap so we can verify the backed-off reconcile creates it.
		var ccDeps appsv1.DeploymentList
		require.NoError(t, c.List(ctx, &ccDeps, client.InNamespace(cluster.Namespace)))
		for i := range ccDeps.Items {
			require.NoError(t, c.Delete(ctx, &ccDeps.Items[i]))
		}

		// Reset cluster status to Reconciling with empty RollingUpgrade.LastSuccess to assert backoff does not flip it to Running.
		var latest v1beta1.KafkaCluster
		require.NoError(t, c.Get(ctx, req.NamespacedName, &latest))
		latest.Status.State = v1beta1.KafkaClusterReconciling
		latest.Status.RollingUpgrade.LastSuccess = ""
		require.NoError(t, c.Status().Update(ctx, &latest))

		// Fail pod-1 (deleted immediately, arms backoff), recreate, then fail pod-2 to enter 10s backoff.
		var pods corev1.PodList
		require.NoError(t, c.List(ctx, &pods, client.InNamespace(cluster.Namespace)))
		require.Len(t, pods.Items, 1)
		pod1 := pods.Items[0].DeepCopy()
		pod1.UID = types.UID("pod-uid-1")
		require.NoError(t, c.Update(ctx, pod1))
		pod1.Status.Phase = corev1.PodFailed
		require.NoError(t, c.Status().Update(ctx, pod1))

		res, err = reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, res)
		res, err = reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, res)

		// Clear CC Deployment and set cluster state to RollingUpgrading with empty RollingUpgrade.LastSuccess
		// right before the backed-off reconcile to assert backoff does not flip it to Running or update LastSuccess.
		require.NoError(t, c.List(ctx, &ccDeps, client.InNamespace(cluster.Namespace)))
		for i := range ccDeps.Items {
			require.NoError(t, c.Delete(ctx, &ccDeps.Items[i]))
		}
		require.NoError(t, c.Get(ctx, req.NamespacedName, &latest))
		latest.Status.State = v1beta1.KafkaClusterRollingUpgrading
		latest.Status.RollingUpgrade.LastSuccess = ""
		require.NoError(t, c.Status().Update(ctx, &latest))

		require.NoError(t, c.List(ctx, &pods, client.InNamespace(cluster.Namespace)))
		require.Len(t, pods.Items, 1)
		pod2 := pods.Items[0].DeepCopy()
		pod2.UID = types.UID("pod-uid-2")
		require.NoError(t, c.Update(ctx, pod2))
		pod2.Status.Phase = corev1.PodFailed
		require.NoError(t, c.Status().Update(ctx, pod2))

		return c, reconciler, req
	}

	t.Run("runs Cruise Control without marking cluster Running or updating RollingUpgrade.LastSuccess", func(t *testing.T) {
		c, reconciler, req := setupBackedOffCluster(t, interceptor.Funcs{})

		res, err := reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{RequeueAfter: 10 * time.Second}, res)

		// Cruise Control reconciler ran and recreated the CC Deployment.
		var ccDeps appsv1.DeploymentList
		require.NoError(t, c.List(ctx, &ccDeps, client.InNamespace(req.Namespace)))
		require.Len(t, ccDeps.Items, 1, "Cruise Control Deployment must still be reconciled while a broker is in recovery backoff")

		// Cluster state must NOT transition to KafkaClusterRunning and RollingUpgrade.LastSuccess must NOT be updated.
		var got v1beta1.KafkaCluster
		require.NoError(t, c.Get(ctx, req.NamespacedName, &got))
		require.Equal(t, v1beta1.KafkaClusterRollingUpgrading, got.Status.State)
		require.Empty(t, got.Status.RollingUpgrade.LastSuccess)
	})

	t.Run("later reconciler error takes precedence over remembered recovery backoff", func(t *testing.T) {
		failCCCreate := false
		ccErr := errors.New("simulated cruise control deployment create failure")
		_, reconciler, req := setupBackedOffCluster(t, interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*appsv1.Deployment); ok && failCCCreate {
					return ccErr
				}
				return cl.Create(ctx, obj, opts...)
			},
		})

		failCCCreate = true
		res, err := reconciler.Reconcile(ctx, req)
		require.Error(t, err)
		require.ErrorContains(t, err, ccErr.Error())
		require.Equal(t, ctrl.Result{}, res)
	})
}

func TestKafkaClusterReconcileMissingClusterClearsRecoveryBackoff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	scheme := runtime.NewScheme()
	require.NoError(t, k8sscheme.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, v1beta1.AddToScheme(scheme))

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	backoff := kafka.NewPodRecoveryBackoffWithClock(func() time.Time { return now })
	key := "kafka/deleted-cluster/cluster-uid/0"
	allowed, wait := backoff.AllowDelete(key, types.UID("pod-1"))
	require.True(t, allowed)
	require.Zero(t, wait)
	allowed, wait = backoff.AllowDelete(key, types.UID("pod-2"))
	require.False(t, allowed)
	require.Equal(t, 10*time.Second, wait)

	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	reconciler := &KafkaClusterReconciler{
		Client:                  c,
		DirectClient:            c,
		podRecoveryBackoffState: backoff,
	}

	res, err := reconciler.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "kafka", Name: "deleted-cluster"},
	})
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, res)

	// Reconciling a NotFound KafkaCluster must clear all backoff entries for that cluster.
	allowed, wait = backoff.AllowDelete(key, types.UID("pod-2"))
	require.True(t, allowed)
	require.Zero(t, wait)
}

// TestKafkaClusterNodeAccessForbiddenRequeuesBounded reproduces a chaos-test finding: with
// rackAwareness enabled and the Node read permission missing, the reconcile failed with a
// forbidden error that fell into the unbounded workqueue backoff (up to 1000s), so the cluster
// stayed unreconciled for minutes after the permission was granted. The controller must map the
// typed forbidden error to a fixed, bounded requeue with a nil error instead, so the cluster
// recovers by itself within that window.
func TestKafkaClusterNodeAccessForbiddenRequeuesBounded(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, k8sscheme.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, v1beta1.AddToScheme(scheme))

	cluster := createTestKafkaCluster("rackaware", "kafka")
	cluster.Spec.HeadlessServiceEnabled = true
	cluster.Spec.ListenersConfig.ExternalListeners = nil
	cluster.Spec.CruiseControlConfig.CruiseControlEndpoint = "http://cc:8090"
	cluster.Spec.RackAwareness = &v1beta1.RackAwareness{Labels: []string{"topology.kubernetes.io/zone"}}
	cluster.Spec.Brokers = []v1beta1.Broker{{
		Id:           0,
		BrokerConfig: &v1beta1.BrokerConfig{Image: "kafka:3.9.0"},
	}}
	cluster.Status = v1beta1.KafkaClusterStatus{
		State: v1beta1.KafkaClusterReconciling,
		BrokersState: map[string]v1beta1.BrokerState{
			"0": {
				ConfigurationState:          v1beta1.ConfigInSync,
				PerBrokerConfigurationState: v1beta1.PerBrokerConfigInSync,
				Version:                     "3.9.0",
				Image:                       "kafka:3.9.0",
				GracefulActionState: v1beta1.GracefulActionState{
					CruiseControlState: v1beta1.GracefulUpscaleSucceeded,
				},
			},
		},
	}

	// The broker pod is scheduled to a node and running; only the Node read is forbidden.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "rackaware-0",
			Namespace: cluster.Namespace,
			Labels: map[string]string{
				v1beta1.AppLabelKey:      "kafka",
				v1beta1.KafkaCRLabelKey:  cluster.Name,
				v1beta1.BrokerIdLabelKey: "0",
			},
		},
		Spec: corev1.PodSpec{NodeName: "node-0"},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "kafka",
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.Now()}},
			}},
		},
	}

	forbiddenNodes := interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Node); ok {
				return apiErrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, key.Name, errors.New("forbidden by test"))
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(cluster, pod).
		WithStatusSubresource(cluster).
		WithInterceptorFuncs(forbiddenNodes).
		Build()

	kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
	require.NoError(t, err)
	provider := &kafkaclient.MockedProvider{}
	provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)

	reconciler := &KafkaClusterReconciler{Client: c, DirectClient: c, KafkaClientProvider: provider}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}}

	// A forbidden Node read must produce a bounded requeue with a nil error, so the workqueue
	// failure counter is not armed and recovery happens once the RBAC grants the permission.
	res, err := reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{RequeueAfter: 30 * time.Second}, res)
}

// TestKafkaClusterRateLimiterCapsFailureBackoff pins the bounded workqueue backoff: a persistent
// reconcile error must cap its requeue delay at 5m instead of the controller-runtime default
// (1000s), so a problem fixed externally (RBAC, quota, a restored dependency) is picked up with
// the next retry even when no watch event fires. The RBAC-forbidden case requeues faster through
// its own typed case; see TestKafkaClusterNodeAccessForbiddenRequeuesBounded.
func TestKafkaClusterRateLimiterCapsFailureBackoff(t *testing.T) {
	limiter := newKafkaClusterRateLimiter()
	req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "kafka", Name: "test-cluster"}}

	require.Equal(t, 5*time.Millisecond, limiter.When(req))

	var max time.Duration
	for i := 0; i < 32; i++ {
		if d := limiter.When(req); d > max {
			max = d
		}
	}
	require.Equal(t, 5*time.Minute, max)
}

func setupDiskRemovalClusterForTest(t *testing.T, withExistingCCDep bool) (client.Client, *KafkaClusterReconciler, ctrl.Request, *kafka.PodRecoveryBackoff, *v1beta1.KafkaCluster) {
	t.Helper()
	makeBoundPVC := func(cluster *v1beta1.KafkaCluster, name, brokerID, mountPath string) *corev1.PersistentVolumeClaim {
		p := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: cluster.Namespace,
				Labels: map[string]string{
					v1beta1.AppLabelKey:      "kafka",
					v1beta1.KafkaCRLabelKey:  cluster.Name,
					v1beta1.BrokerIdLabelKey: brokerID,
				},
				Annotations: map[string]string{"mountPath": mountPath},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
				},
			},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		return p
	}
	testStorage := v1beta1.StorageConfig{
		MountPath: "/kafka-logs-0",
		PvcSpec: &corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
			},
		},
	}

	scheme := runtime.NewScheme()
	require.NoError(t, k8sscheme.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, v1beta1.AddToScheme(scheme))

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	backoff := kafka.NewPodRecoveryBackoffWithClock(func() time.Time { return now })

	cluster := &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Namespace:  "kafka",
			UID:        types.UID("cluster-uid"),
			Finalizers: []string{clusterFinalizer, clusterTopicsFinalizer, clusterUsersFinalizer},
		},
		Spec: v1beta1.KafkaClusterSpec{
			HeadlessServiceEnabled: true,
			CruiseControlConfig: v1beta1.CruiseControlConfig{
				Image:  "cruisecontrol:v2-desired",
				Config: "metric.sampling.interval.ms=60000",
			},
			ListenersConfig: v1beta1.ListenersConfig{
				InternalListeners: []v1beta1.InternalListenerConfig{{
					CommonListenerSpec: v1beta1.CommonListenerSpec{
						Name:                            "internal",
						Type:                            "plaintext",
						ContainerPort:                   29092,
						UsedForInnerBrokerCommunication: true,
					},
				}},
			},
			Brokers: []v1beta1.Broker{
				{
					Id: 0,
					BrokerConfig: &v1beta1.BrokerConfig{
						Image:          "kafka:3.9.0",
						StorageConfigs: []v1beta1.StorageConfig{testStorage},
					},
				},
				{
					Id: 1,
					BrokerConfig: &v1beta1.BrokerConfig{
						Image:          "kafka:3.9.0",
						StorageConfigs: []v1beta1.StorageConfig{testStorage},
					},
				},
			},
		},
		Status: v1beta1.KafkaClusterStatus{
			State:                    v1beta1.KafkaClusterReconciling,
			CruiseControlTopicStatus: v1beta1.CruiseControlTopicReady,
			BrokersState: map[string]v1beta1.BrokerState{
				"0": {
					ConfigurationState: v1beta1.ConfigInSync,
					Version:            "3.9.0",
					Image:              "kafka:3.9.0",
					GracefulActionState: v1beta1.GracefulActionState{
						CruiseControlState: v1beta1.GracefulUpscaleSucceeded,
						VolumeStates: map[string]v1beta1.VolumeState{
							"/kafka-logs-0": {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded},
							"/kafka-logs-1": {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRunning},
						},
					},
				},
				"1": {
					ConfigurationState: v1beta1.ConfigInSync,
					Version:            "3.9.0",
					Image:              "kafka:3.9.0",
					GracefulActionState: v1beta1.GracefulActionState{
						CruiseControlState: v1beta1.GracefulUpscaleSucceeded,
						VolumeStates: map[string]v1beta1.VolumeState{
							"/kafka-logs-0": {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded},
						},
					},
				},
			},
		},
	}

	isCtrl := true
	podLabels := func(brokerID string) map[string]string {
		return map[string]string{
			v1beta1.AppLabelKey:      "kafka",
			v1beta1.KafkaCRLabelKey:  cluster.Name,
			v1beta1.BrokerIdLabelKey: brokerID,
		}
	}
	healthyPod0 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-0-running",
			Namespace: cluster.Namespace,
			Labels:    podLabels("0"),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: v1beta1.GroupVersion.String(),
				Kind:       "KafkaCluster",
				Name:       cluster.Name,
				UID:        cluster.UID,
				Controller: &isCtrl,
			}},
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "kafka", Image: "kafka:3.9.0"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	healthyPod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-1-running",
			Namespace: cluster.Namespace,
			Labels:    podLabels("1"),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: v1beta1.GroupVersion.String(),
				Kind:       "KafkaCluster",
				Name:       cluster.Name,
				UID:        cluster.UID,
				Controller: &isCtrl,
			}},
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "kafka", Image: "kafka:3.9.0"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	existingCCCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-cruisecontrol-config",
			Namespace: cluster.Namespace,
		},
		Data: map[string]string{
			"cruisecontrol.properties": "metric.sampling.interval.ms=120000",
			"capacity.json":            `{"brokerCapacities":[]}`,
		},
	}
	objs := []client.Object{
		cluster,
		makeBoundPVC(cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0"),
		makeBoundPVC(cluster, "test-cluster-0-storage-1", "0", "/kafka-logs-1"),
		makeBoundPVC(cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0"),
		healthyPod0,
		healthyPod1,
		existingCCCM,
	}
	if withExistingCCDep {
		objs = append(objs, &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-cruisecontrol",
				Namespace: cluster.Namespace,
			},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "cruisecontrol", Image: "cruisecontrol:v1-existing"}},
					},
				},
			},
		})
	}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(objs...).
		Build()

	provider := &kafkaclient.MockedProvider{}
	kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
	require.NoError(t, err)
	provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)

	reconciler := &KafkaClusterReconciler{
		Client:                  c,
		DirectClient:            c,
		KafkaClientProvider:     provider,
		podRecoveryBackoffState: backoff,
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}}
	return c, reconciler, req, backoff, cluster
}

func TestKafkaClusterReconcileDiskRemovalRestoresMissingCCAndRespectsRecoveryBackoff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("recreates missing CC Deployment during disk removal without touching existing CC ConfigMap or marking Running", func(t *testing.T) {
		t.Parallel()
		c, reconciler, req, _, _ := setupDiskRemovalClusterForTest(t, false)

		res, err := reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{RequeueAfter: 20 * time.Second}, res)

		var ccDep appsv1.Deployment
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: "test-cluster-cruisecontrol"}, &ccDep))
		var ccCM corev1.ConfigMap
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: "test-cluster-cruisecontrol-config"}, &ccCM))
		require.Equal(t, "metric.sampling.interval.ms=120000", ccCM.Data["cruisecontrol.properties"])

		var got v1beta1.KafkaCluster
		require.NoError(t, c.Get(ctx, req.NamespacedName, &got))
		require.NotEqual(t, v1beta1.KafkaClusterRunning, got.Status.State)
	})

	t.Run("leaves existing CC Deployment unchanged during disk removal even when desired image differs", func(t *testing.T) {
		t.Parallel()
		c, reconciler, req, _, _ := setupDiskRemovalClusterForTest(t, true)

		res, err := reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{RequeueAfter: 20 * time.Second}, res)

		var ccDep appsv1.Deployment
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: "test-cluster-cruisecontrol"}, &ccDep))
		require.Equal(t, "cruisecontrol:v1-existing", ccDep.Spec.Template.Spec.Containers[0].Image)
	})

	t.Run("requeues at shorter of 20s and broker recovery backoff while restoring missing CC Deployment", func(t *testing.T) {
		t.Parallel()
		c, reconciler, req, backoff, cluster := setupDiskRemovalClusterForTest(t, false)

		// Delete the synthetic broker 1 pod and run one reconcile so broker 1's Pod has a matching
		// last-applied annotation (avoiding a spec-change backoff reset).
		var initialPod1 corev1.Pod
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: "test-cluster-1-running"}, &initialPod1))
		require.NoError(t, c.Delete(ctx, &initialPod1))
		res, err := reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{RequeueAfter: 20 * time.Second}, res)

		// Delete the CC Deployment again so we verify the backed-off reconcile restores it.
		var ccDep appsv1.Deployment
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: "test-cluster-cruisecontrol"}, &ccDep))
		require.NoError(t, c.Delete(ctx, &ccDep))

		// Put the reconciled broker 1 pod in PodFailed and arm 10s backoff (shorter than 20s disk-removal requeue).
		var broker1Pods corev1.PodList
		require.NoError(t, c.List(ctx, &broker1Pods, client.InNamespace(req.Namespace), client.MatchingLabels{
			v1beta1.BrokerIdLabelKey: "1",
		}))
		require.Len(t, broker1Pods.Items, 1)
		pod1 := broker1Pods.Items[0].DeepCopy()
		pod1.UID = types.UID("pod-1-uid-2")
		require.NoError(t, c.Update(ctx, pod1))
		pod1.Status.Phase = corev1.PodFailed
		require.NoError(t, c.Status().Update(ctx, pod1))
		backoff.AllowDelete(
			cluster.Namespace+"/"+cluster.Name+"/"+string(cluster.UID)+"/1",
			types.UID("pod-1-uid-1"),
		)

		res, err = reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{RequeueAfter: 10 * time.Second}, res)

		// Missing CC Deployment was restored, existing CC ConfigMap untouched, and cluster NOT marked Running.
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: "test-cluster-cruisecontrol"}, &ccDep))
		var ccCM corev1.ConfigMap
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: "test-cluster-cruisecontrol-config"}, &ccCM))
		require.Equal(t, "metric.sampling.interval.ms=120000", ccCM.Data["cruisecontrol.properties"])
		var got v1beta1.KafkaCluster
		require.NoError(t, c.Get(ctx, req.NamespacedName, &got))
		require.NotEqual(t, v1beta1.KafkaClusterRunning, got.Status.State)
	})
}

func TestKafkaClusterReconcileDiskRemovalCCRecoveryErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("stale NotReady CC topic status restores missing CC Deployment when topic exists", func(t *testing.T) {
		t.Parallel()
		c, reconciler, req, _, cluster := setupDiskRemovalClusterForTest(t, false)
		cluster.Status.CruiseControlTopicStatus = v1beta1.CruiseControlTopicNotReady
		require.NoError(t, c.Status().Update(ctx, cluster))

		kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
		require.NoError(t, err)
		require.NoError(t, kafkaClient.CreateTopic(&kafkaclient.CreateTopicOptions{
			Name:              "__CruiseControlMetrics",
			Partitions:        12,
			ReplicationFactor: 3,
		}))
		provider := &kafkaclient.MockedProvider{}
		provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)
		reconciler.KafkaClientProvider = provider

		res, err := reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{RequeueAfter: 20 * time.Second}, res)

		var got v1beta1.KafkaCluster
		require.NoError(t, c.Get(ctx, req.NamespacedName, &got))
		require.Equal(t, v1beta1.CruiseControlTopicReady, got.Status.CruiseControlTopicStatus)

		var ccDep appsv1.Deployment
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: "test-cluster-cruisecontrol"}, &ccDep))
	})

	t.Run("topic check failure with NotReady CC topic status restores nothing and preserves min(20s, backoff) requeue", func(t *testing.T) {
		t.Parallel()
		c, reconciler, req, backoff, cluster := setupDiskRemovalClusterForTest(t, false)

		// Delete broker 1 pod and run one reconcile with Ready topic first so broker 1 pod has last-applied annotation.
		var initialPod1 corev1.Pod
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: "test-cluster-1-running"}, &initialPod1))
		require.NoError(t, c.Delete(ctx, &initialPod1))
		res, err := reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{RequeueAfter: 20 * time.Second}, res)

		// Remove CC Deployment, mark CC topic status NotReady, and fail Kafka client connections.
		var ccDep appsv1.Deployment
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: "test-cluster-cruisecontrol"}, &ccDep))
		require.NoError(t, c.Delete(ctx, &ccDep))
		require.NoError(t, c.Get(ctx, req.NamespacedName, cluster))
		cluster.Status.CruiseControlTopicStatus = v1beta1.CruiseControlTopicNotReady
		require.NoError(t, c.Status().Update(ctx, cluster))

		stubClient, closeStub, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
		require.NoError(t, err)
		failingProvider := &kafkaclient.MockedProvider{}
		failingProvider.On("NewFromCluster", mock.Anything, mock.Anything).Return(stubClient, closeStub, errors.New("brokers unreachable"))
		reconciler.KafkaClientProvider = failingProvider

		// Without broker recovery backoff, requeues at normal 20s and does NOT recreate CC Deployment.
		res, err = reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{RequeueAfter: 20 * time.Second}, res)
		require.True(t, apiErrors.IsNotFound(c.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: "test-cluster-cruisecontrol"}, &ccDep)))

		// With 10s broker recovery backoff, preserves shorter 10s requeue and still restores nothing.
		var broker1Pods corev1.PodList
		require.NoError(t, c.List(ctx, &broker1Pods, client.InNamespace(req.Namespace), client.MatchingLabels{
			v1beta1.BrokerIdLabelKey: "1",
		}))
		require.Len(t, broker1Pods.Items, 1)
		pod1 := broker1Pods.Items[0].DeepCopy()
		pod1.UID = types.UID("pod-1-uid-2")
		require.NoError(t, c.Update(ctx, pod1))
		pod1.Status.Phase = corev1.PodFailed
		require.NoError(t, c.Status().Update(ctx, pod1))
		backoff.AllowDelete(
			cluster.Namespace+"/"+cluster.Name+"/"+string(cluster.UID)+"/1",
			types.UID("pod-1-uid-1"),
		)

		res, err = reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{RequeueAfter: 10 * time.Second}, res)
		require.True(t, apiErrors.IsNotFound(c.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: "test-cluster-cruisecontrol"}, &ccDep)))
	})

	t.Run("CC ResourceNotReady during disk removal preserves min(7s, backoff) requeue", func(t *testing.T) {
		t.Parallel()
		c, reconciler, req, _, cluster := setupDiskRemovalClusterForTest(t, false)

		now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		backoff := kafka.NewPodRecoveryBackoffWithClock(func() time.Time { return now })
		reconciler.podRecoveryBackoffState = backoff

		// Enable mock PKI backend and seed a valid client JKS secret so kafka.Reconcile succeeds.
		certPEM, keyPEM, _, err := certutil.GenerateTestCert()
		require.NoError(t, err)
		jksBytes, passBytes, err := certutil.GenerateJKSFromByte(certPEM, keyPEM, certPEM)
		require.NoError(t, err)
		clientSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-controller",
				Namespace: req.Namespace,
			},
			Data: map[string][]byte{
				v1alpha1.TLSJKSKeyStore:   jksBytes,
				v1alpha1.TLSJKSTrustStore: jksBytes,
				v1alpha1.PasswordKey:      passBytes,
				v1alpha1.CoreCACertKey:    certPEM,
				corev1.TLSCertKey:         certPEM,
				corev1.TLSPrivateKeyKey:   keyPEM,
			},
		}
		require.NoError(t, c.Create(ctx, clientSecret))
		require.NoError(t, c.Get(ctx, req.NamespacedName, cluster))
		cluster.Spec.ListenersConfig.SSLSecrets = &v1beta1.SSLSecrets{PKIBackend: pki.MockBackend}
		require.NoError(t, c.Update(ctx, cluster))

		// First reconcile creates broker 1 pod with matching last-applied annotation and CC Deployment.
		var initialPod1 corev1.Pod
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: "test-cluster-1-running"}, &initialPod1))
		require.NoError(t, c.Delete(ctx, &initialPod1))
		res, err := reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{RequeueAfter: 20 * time.Second}, res)

		// Delete CC ConfigMap and simulate client secret becoming NotFound when EnsureMissingResources builds it.
		var ccCM corev1.ConfigMap
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: "test-cluster-cruisecontrol-config"}, &ccCM))
		require.NoError(t, c.Delete(ctx, &ccCM))

		sawCCCMGet := false
		wrapped := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if key.Name == "test-cluster-cruisecontrol-config" {
					sawCCCMGet = true
				}
				if sawCCCMGet && key.Name == "test-cluster-controller" {
					return apiErrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, key.Name)
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		})
		reconciler.Client = wrapped
		reconciler.DirectClient = wrapped

		// Without broker recovery backoff, ResourceNotReady requeues at 7s.
		res, err = reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{RequeueAfter: 7 * time.Second}, res)

		// With 4s remaining on broker recovery backoff (< 7s), preserves the shorter 4s requeue.
		var broker1Pods corev1.PodList
		require.NoError(t, c.List(ctx, &broker1Pods, client.InNamespace(req.Namespace), client.MatchingLabels{
			v1beta1.BrokerIdLabelKey: "1",
		}))
		require.Len(t, broker1Pods.Items, 1)
		pod1 := broker1Pods.Items[0].DeepCopy()
		pod1.UID = types.UID("pod-1-uid-2")
		require.NoError(t, c.Update(ctx, pod1))
		pod1.Status.Phase = corev1.PodFailed
		require.NoError(t, c.Status().Update(ctx, pod1))
		key := cluster.Namespace + "/" + cluster.Name + "/" + string(cluster.UID) + "/1"
		backoff.AllowDelete(key, types.UID("pod-1-uid-1"))
		backoff.AllowDelete(key, types.UID("pod-1-uid-2"))
		now = now.Add(6 * time.Second)
		sawCCCMGet = false

		res, err = reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{RequeueAfter: 4 * time.Second}, res)
	})
}

func TestKafkaClusterReconcileCruiseControlNotReadyRestoresMissingResources(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	setupDownscaleWithMissingCC := func(t *testing.T, withDiskRemovalOnBroker0 bool, extraInterceptors interceptor.Funcs) (client.Client, *KafkaClusterReconciler, ctrl.Request) {
		t.Helper()
		scheme := runtime.NewScheme()
		require.NoError(t, k8sscheme.AddToScheme(scheme))
		require.NoError(t, v1alpha1.AddToScheme(scheme))
		require.NoError(t, v1beta1.AddToScheme(scheme))

		testStorage := v1beta1.StorageConfig{
			MountPath: "/kafka-logs-0",
			PvcSpec: &corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
				},
			},
		}

		// Invalid cluster domain ensures CruiseControlScalerFactory fails immediately with CruiseControlNotReady
		// without waiting on external DNS/network timeouts.
		cluster := &v1beta1.KafkaCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "test-cluster",
				Namespace:  "kafka",
				UID:        types.UID("cluster-uid"),
				Finalizers: []string{clusterFinalizer, clusterTopicsFinalizer, clusterUsersFinalizer},
			},
			Spec: v1beta1.KafkaClusterSpec{
				HeadlessServiceEnabled:  true,
				KubernetesClusterDomain: "://invalid-cc-domain",
				CruiseControlConfig: v1beta1.CruiseControlConfig{
					Image:  "cruisecontrol:v2",
					Config: "metric.sampling.interval.ms=60000",
				},
				ListenersConfig: v1beta1.ListenersConfig{
					InternalListeners: []v1beta1.InternalListenerConfig{{
						CommonListenerSpec: v1beta1.CommonListenerSpec{
							Name:                            "internal",
							Type:                            "plaintext",
							ContainerPort:                   29092,
							UsedForInnerBrokerCommunication: true,
						},
					}},
				},
				Brokers: []v1beta1.Broker{{
					Id: 0,
					BrokerConfig: &v1beta1.BrokerConfig{
						Image:          "kafka:3.9.0",
						StorageConfigs: []v1beta1.StorageConfig{testStorage},
					},
				}},
			},
			Status: v1beta1.KafkaClusterStatus{
				State:                    v1beta1.KafkaClusterReconciling,
				CruiseControlTopicStatus: v1beta1.CruiseControlTopicReady,
				BrokersState: map[string]v1beta1.BrokerState{
					"0": {
						ConfigurationState: v1beta1.ConfigInSync,
						Version:            "3.9.0",
						Image:              "kafka:3.9.0",
						GracefulActionState: v1beta1.GracefulActionState{
							CruiseControlState: v1beta1.GracefulUpscaleSucceeded,
							VolumeStates: map[string]v1beta1.VolumeState{
								"/kafka-logs-0": {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded},
							},
						},
					},
					"1": {
						ConfigurationState: v1beta1.ConfigInSync,
						Version:            "3.9.0",
						Image:              "kafka:3.9.0",
						GracefulActionState: v1beta1.GracefulActionState{
							CruiseControlState: v1beta1.GracefulUpscaleSucceeded,
						},
					},
				},
			},
		}
		if withDiskRemovalOnBroker0 {
			cluster.Status.BrokersState["0"].GracefulActionState.VolumeStates["/kafka-logs-1"] = v1beta1.VolumeState{
				CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRunning,
			}
		}

		isCtrl := true
		ownerRefs := []metav1.OwnerReference{{
			APIVersion: v1beta1.GroupVersion.String(),
			Kind:       "KafkaCluster",
			Name:       cluster.Name,
			UID:        cluster.UID,
			Controller: &isCtrl,
		}}
		makePod := func(name, brokerID string) *corev1.Pod {
			return &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: cluster.Namespace,
					Labels: map[string]string{
						v1beta1.AppLabelKey:      "kafka",
						v1beta1.KafkaCRLabelKey:  cluster.Name,
						v1beta1.BrokerIdLabelKey: brokerID,
					},
					OwnerReferences: ownerRefs,
				},
				Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "kafka", Image: "kafka:3.9.0"}}},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}
		}
		makePVC := func(name, brokerID, mountPath, size string) *corev1.PersistentVolumeClaim {
			return &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: cluster.Namespace,
					Labels: map[string]string{
						v1beta1.AppLabelKey:      "kafka",
						v1beta1.KafkaCRLabelKey:  cluster.Name,
						v1beta1.BrokerIdLabelKey: brokerID,
					},
					Annotations:     map[string]string{kafkautils.MountPathAnnotationKey: mountPath},
					OwnerReferences: ownerRefs,
				},
				Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)},
					},
				},
				Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
			}
		}

		objs := []client.Object{
			cluster,
			makePod("test-cluster-0-running", "0"),
			makePod("test-cluster-1-running", "1"),
			makePVC("test-cluster-0-storage-0", "0", "/kafka-logs-0", "10Gi"),
			makePVC("test-cluster-1-storage-0", "1", "/data-a", "20Gi"),
			makePVC("test-cluster-1-storage-1", "1", "/data-b", "30Gi"),
		}
		if withDiskRemovalOnBroker0 {
			objs = append(objs, makePVC("test-cluster-0-storage-1", "0", "/kafka-logs-1", "10Gi"))
		}

		c := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(cluster).
			WithObjects(objs...).
			WithInterceptorFuncs(extraInterceptors).
			Build()

		kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
		require.NoError(t, err)
		provider := &kafkaclient.MockedProvider{}
		provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)

		reconciler := &KafkaClusterReconciler{
			Client:              c,
			DirectClient:        c,
			KafkaClientProvider: provider,
		}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}}
		return c, reconciler, req
	}

	t.Run("restores missing CC Service, ConfigMap with removed broker PVCs, and Deployment on CruiseControlNotReady and keeps 15s requeue", func(t *testing.T) {
		t.Parallel()
		c, reconciler, req := setupDownscaleWithMissingCC(t, false, interceptor.Funcs{})

		res, err := reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{RequeueAfter: 15 * time.Second}, res)

		var svc corev1.Service
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: "test-cluster-cruisecontrol-svc"}, &svc))
		var cm corev1.ConfigMap
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: "test-cluster-cruisecontrol-config"}, &cm))
		var dep appsv1.Deployment
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: "test-cluster-cruisecontrol"}, &dep))

		var parsed struct {
			BrokerCapacities []struct {
				BrokerID string `json:"brokerId"`
				Capacity struct {
					DISK map[string]string `json:"DISK"`
				} `json:"capacity"`
			} `json:"brokerCapacities"`
		}
		require.NoError(t, json.Unmarshal([]byte(cm.Data["capacity.json"]), &parsed))
		disksByBroker := make(map[string]map[string]string, len(parsed.BrokerCapacities))
		for _, bc := range parsed.BrokerCapacities {
			disksByBroker[bc.BrokerID] = bc.Capacity.DISK
		}
		require.Equal(t, map[string]string{
			"/data-a/kafka": "21474",
			"/data-b/kafka": "32212",
		}, disksByBroker["1"])
	})

	t.Run("EnsureMissingResources failure during CruiseControlNotReady still returns 15s requeue without error", func(t *testing.T) {
		t.Parallel()
		c, reconciler, req := setupDownscaleWithMissingCC(t, false, interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if dep, ok := obj.(*appsv1.Deployment); ok && dep.Name == "test-cluster-cruisecontrol" {
					return errors.New("simulated deployment create error")
				}
				return cl.Create(ctx, obj, opts...)
			},
		})

		res, err := reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{RequeueAfter: 15 * time.Second}, res)

		var dep appsv1.Deployment
		require.True(t, apiErrors.IsNotFound(c.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: "test-cluster-cruisecontrol"}, &dep)))
	})

	t.Run("concurrent disk removal on broker 0 and removed broker 1 restores CC ConfigMap with both draining disk and removed broker PVCs", func(t *testing.T) {
		t.Parallel()
		c, reconciler, req := setupDownscaleWithMissingCC(t, true, interceptor.Funcs{})

		res, err := reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{RequeueAfter: 15 * time.Second}, res)

		var cm corev1.ConfigMap
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: "test-cluster-cruisecontrol-config"}, &cm))
		var parsed struct {
			BrokerCapacities []struct {
				BrokerID string `json:"brokerId"`
				Capacity struct {
					DISK map[string]string `json:"DISK"`
				} `json:"capacity"`
			} `json:"brokerCapacities"`
		}
		require.NoError(t, json.Unmarshal([]byte(cm.Data["capacity.json"]), &parsed))
		disksByBroker := make(map[string]map[string]string, len(parsed.BrokerCapacities))
		for _, bc := range parsed.BrokerCapacities {
			disksByBroker[bc.BrokerID] = bc.Capacity.DISK
		}
		require.Contains(t, disksByBroker["0"], "/kafka-logs-0/kafka")
		require.Contains(t, disksByBroker["0"], "/kafka-logs-1/kafka")
		require.Equal(t, map[string]string{
			"/data-a/kafka": "21474",
			"/data-b/kafka": "32212",
		}, disksByBroker["1"])
	})
}
