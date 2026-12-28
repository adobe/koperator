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

package kafka

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"emperror.dev/errors"
	"github.com/banzaicloud/k8s-objectmatcher/patch"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/banzaicloud/koperator/api/v1beta1"
	controllerMocks "github.com/banzaicloud/koperator/internal/testutil/scalemocks"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	"github.com/banzaicloud/koperator/pkg/resources"
	"github.com/banzaicloud/koperator/pkg/scale"
	"github.com/banzaicloud/koperator/pkg/util"
	kafkautils "github.com/banzaicloud/koperator/pkg/util/kafka"
)

func TestDownscaleCruiseControlNotReadyRecoversFailedBrokerInRecoveryOnlyMode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runCase := func(t *testing.T, withDiskRemoval bool) {
		// Brokers 0 and 1 are in spec; broker 2 was removed from spec (downscale).
		cluster := newRecoveryTestCluster(0, 1)
		cluster.Status.BrokersState["2"] = v1beta1.BrokerState{
			ConfigurationState:  v1beta1.ConfigInSync,
			GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleSucceeded},
		}
		if withDiskRemoval {
			setVolumeState(cluster, "0", "/kafka-logs-1", v1beta1.GracefulDiskRemovalRunning)
		}

		// Broker 0 is healthy, with an outdated image compared to cluster spec (must stay untouched).
		healthyPod0 := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-0-healthy",
				Namespace: cluster.Namespace,
				UID:       "uid-0",
				Labels:    brokerTestLabels(cluster.Name, "0"),
			},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:old"}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
		setClusterControllerOwnerRef(healthyPod0, cluster)
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(healthyPod0))

		// Broker 1 is Failed (must be deleted in this reconcile).
		failedPod1 := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-1-failed",
				Namespace: cluster.Namespace,
				UID:       "uid-1",
				Labels:    brokerTestLabels(cluster.Name, "1"),
			},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
			Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
		}
		setClusterControllerOwnerRef(failedPod1, cluster)
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(failedPod1))

		// Broker 2 was removed from spec and still has a running pod, triggering CC call in reconcileKafkaPodDelete.
		removedPod2 := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-2-removed",
				Namespace: cluster.Namespace,
				UID:       "uid-2",
				Labels:    brokerTestLabels(cluster.Name, "2"),
			},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
		setClusterControllerOwnerRef(removedPod2, cluster)

		objs := []client.Object{
			cluster,
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0"),
			makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0"),
			healthyPod0,
			failedPod1,
			removedPod2,
		}
		if withDiskRemoval {
			objs = append(objs, makeBoundTestPVC(t, cluster, "test-cluster-0-storage-1", "0", "/kafka-logs-1"))
		}

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(objs...).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		r := New(c, c, cluster, kafkaclient.NewMockProvider())
		r.CruiseControlScalerFactory = func(ctx context.Context, kc *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
			return nil, errors.New("cruise control unreachable")
		}

		err := r.Reconcile(logr.Discard())
		require.ErrorAs(t, err, &errorfactory.CruiseControlNotReady{},
			"must return CruiseControlNotReady even when recovering failed broker or when disk removal is pending")
		require.False(t, errors.As(err, &errorfactory.CruiseControlTaskRunning{}),
			"must not return CruiseControlTaskRunning instead of CruiseControlNotReady")

		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(failedPod1), &corev1.Pod{})),
			"failed broker 1 must be deleted in the same reconcile")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(healthyPod0), &corev1.Pod{}),
			"healthy broker 0 with changed spec must stay untouched in recovery-only mode")
	}

	t.Run("without concurrent disk removal", func(t *testing.T) {
		t.Parallel()
		runCase(t, false)
	})

	t.Run("with concurrent disk removal still returns CruiseControlNotReady", func(t *testing.T) {
		t.Parallel()
		runCase(t, true)
	})
}

func TestFailedPodOfRemovedBrokerRecoveredToContinueDownscale(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Broker 0 is in spec; broker 1 was removed from spec and is mid-downscale with a Failed pod.
	cluster := newRecoveryTestCluster(0, 1)
	removedBrokerSpec := cluster.Spec.Brokers[1]
	backup, err := util.GzipAndBase64BrokerConfiguration(&removedBrokerSpec)
	require.NoError(t, err)
	cluster.Spec.Brokers = cluster.Spec.Brokers[:1]
	cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
		ConfigurationState: v1beta1.ConfigInSync,
		Version:            "3.9.0",
		Image:              "kafka:3.9.0",
		GracefulActionState: v1beta1.GracefulActionState{
			CruiseControlState: v1beta1.GracefulDownscaleRunning,
		},
		ConfigurationBackup: backup,
	}

	healthyPod0 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-0-healthy",
			Namespace: cluster.Namespace,
			UID:       "uid-0",
			Labels:    brokerTestLabels(cluster.Name, "0"),
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	setClusterControllerOwnerRef(healthyPod0, cluster)
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(healthyPod0))

	failedPod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-1-failed",
			Namespace: cluster.Namespace,
			UID:       "uid-1",
			Labels:    brokerTestLabels(cluster.Name, "1"),
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
		Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
	}
	setClusterControllerOwnerRef(failedPod1, cluster)
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(failedPod1))

	pvc0 := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0")
	pvc1 := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
	cm1 := newTestBrokerConfigMap(cluster, "1", "broker.id=1\nadvertised.listeners=INTERNAL://test-cluster-1.kafka.svc.cluster.local:29092\nlog.dirs=/kafka-logs-0/kafka\n")

	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
		WithStatusSubresource(cluster).
		WithObjects(cluster, cm1, pvc0, pvc1, healthyPod0, failedPod1).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	ctrl := gomock.NewController(t)
	ccScaler := controllerMocks.NewMockCruiseControlScaler(ctrl)
	ccScaler.EXPECT().BrokersWithState(gomock.Any(), gomock.Any()).Return([]string{"0", "1"}, nil).AnyTimes()

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	backoff := NewPodRecoveryBackoffWithClock(func() time.Time { return now })
	kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
	require.NoError(t, err)
	provider := &kafkaclient.MockedProvider{}
	provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)
	r := New(c, c, cluster, provider).WithPodRecoveryBackoff(backoff)
	r.CruiseControlScalerFactory = controllerMocks.NewMockScaleFactory(ccScaler)

	// Align healthyPod0 with desiredPodForBroker so healthy broker 0 needs no update.
	brokerConfig0, err := cluster.Spec.Brokers[0].GetBrokerConfig(cluster.Spec)
	require.NoError(t, err)
	desired0, err := r.desiredPodForBroker(ctx, cluster.Spec.Brokers[0], brokerConfig0, nil, -1, cluster.Spec.HeadlessServiceEnabled, false, logr.Discard())
	require.NoError(t, err)
	healthyPod0.Spec = desired0.Spec
	healthyPod0.Labels = desired0.Labels
	healthyPod0.Annotations = desired0.Annotations
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(healthyPod0))
	require.NoError(t, c.Update(ctx, healthyPod0))

	// Pass 1: Failed pod of broker 1 is deleted; PVC and downscale state remain intact.
	require.NoError(t, r.Reconcile(logr.Discard()))
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(failedPod1), &corev1.Pod{})),
		"failed pod of downscaling broker 1 must be deleted")
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pvc1), &corev1.PersistentVolumeClaim{}),
		"PVC of downscaling broker 1 must remain intact")
	var latest v1beta1.KafkaCluster
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
	require.Equal(t, v1beta1.GracefulDownscaleRunning, latest.Status.BrokersState["1"].GracefulActionState.CruiseControlState)

	// Pass 2: with the failed pod gone, broker 1 is re-created from backup to continue downscale.
	r.KafkaCluster = &latest
	require.NoError(t, r.Reconcile(logr.Discard()))
	var pods corev1.PodList
	require.NoError(t, c.List(ctx, &pods, client.InNamespace(cluster.Namespace), client.MatchingLabels(brokerTestLabels(cluster.Name, "1"))))
	require.Len(t, pods.Items, 1, "replacement pod for downscaling broker 1 must be created on the next pass")
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pvc1), &corev1.PersistentVolumeClaim{}),
		"PVC of downscaling broker 1 must remain intact after recreation")
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
	require.Equal(t, v1beta1.GracefulDownscaleRunning, latest.Status.BrokersState["1"].GracefulActionState.CruiseControlState,
		"downscale state must stay unchanged after recreation")
}

func TestFailedBrokerRemovedFromSpecTransitionsToGracefulDownscaleRequired(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name             string
		ccUnreachable    bool
		expectCCNotReady bool
	}{
		{
			name:             "broker failed before removal transitions from GracefulUpscaleSucceeded to GracefulDownscaleRequired and recovers",
			ccUnreachable:    false,
			expectCCNotReady: false,
		},
		{
			name:             "broker failed before removal transitions to GracefulDownscaleRequired and recovers when Cruise Control is unreachable",
			ccUnreachable:    true,
			expectCCNotReady: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cluster := newRecoveryTestCluster(0, 1)
			removedBroker := cluster.Spec.Brokers[1]
			backup1, err := util.GzipAndBase64BrokerConfiguration(&removedBroker)
			require.NoError(t, err)
			cluster.Spec.Brokers = cluster.Spec.Brokers[:1]
			cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
				ConfigurationState:  v1beta1.ConfigInSync,
				GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleSucceeded},
				ConfigurationBackup: backup1,
				Version:             "3.9.0",
				Image:               "kafka:3.9.0",
			}

			pvc0 := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0")
			pvc1 := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
			healthyPod0 := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster-0-ok",
					Namespace: cluster.Namespace,
					UID:       "uid-0",
					Labels:    brokerTestLabels(cluster.Name, "0"),
				},
				Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
				Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
			}
			setClusterControllerOwnerRef(healthyPod0, cluster)

			failedPod1 := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster-1-failed",
					Namespace: cluster.Namespace,
					UID:       "uid-1-failed",
					Labels:    brokerTestLabels(cluster.Name, "1"),
				},
				Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
				Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
			}
			setClusterControllerOwnerRef(failedPod1, cluster)
			require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(failedPod1))

			cm1 := newTestBrokerConfigMap(cluster, "1", "broker.id=1\nadvertised.listeners=INTERNAL://test-cluster-1.kafka.svc.cluster.local:29092\nlog.dirs=/kafka-logs-0/kafka\n")

			c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
				WithStatusSubresource(cluster).
				WithObjects(cluster, cm1, pvc0, pvc1, healthyPod0, failedPod1).Build()
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

			now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
			backoff := NewPodRecoveryBackoffWithClock(func() time.Time { return now })
			kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
			require.NoError(t, err)
			provider := &kafkaclient.MockedProvider{}
			provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)
			r := New(c, c, cluster, provider).WithPodRecoveryBackoff(backoff)
			if tc.ccUnreachable {
				r.CruiseControlScalerFactory = func(ctx context.Context, kc *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
					return nil, errors.New("cruise control unreachable")
				}
			} else {
				// Cruise Control does NOT return broker 1 (it is DEAD in CC).
				ctrl := gomock.NewController(t)
				ccScaler := controllerMocks.NewMockCruiseControlScaler(ctrl)
				ccScaler.EXPECT().BrokersWithState(gomock.Any(), gomock.Any()).Return([]string{"0"}, nil).AnyTimes()
				r.CruiseControlScalerFactory = controllerMocks.NewMockScaleFactory(ccScaler)
			}

			brokerConfig0, err := cluster.Spec.Brokers[0].GetBrokerConfig(cluster.Spec)
			require.NoError(t, err)
			desired0, err := r.desiredPodForBroker(ctx, cluster.Spec.Brokers[0], brokerConfig0, nil, -1, cluster.Spec.HeadlessServiceEnabled, false, logr.Discard())
			require.NoError(t, err)
			healthyPod0.Spec = desired0.Spec
			healthyPod0.Labels = desired0.Labels
			healthyPod0.Annotations = desired0.Annotations
			require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(healthyPod0))
			require.NoError(t, c.Update(ctx, healthyPod0))

			// Pass 1: status transitions to GracefulDownscaleRequired and failed Pod is deleted; PVC and status stay.
			err = r.Reconcile(logr.Discard())
			if tc.expectCCNotReady {
				require.ErrorAs(t, err, &errorfactory.CruiseControlNotReady{})
			} else {
				require.NoError(t, err)
			}
			var latest v1beta1.KafkaCluster
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
			require.Equal(t, v1beta1.GracefulDownscaleRequired, latest.Status.BrokersState["1"].GracefulActionState.CruiseControlState)
			require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(failedPod1), &corev1.Pod{})),
				"failed pod of removed broker 1 must be deleted for recovery")
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pvc1), &corev1.PersistentVolumeClaim{}),
				"PVC of removed broker 1 must remain intact")

			// Pass 2: replacement Pod is created; state stays GracefulDownscaleRequired and PVC stays.
			r.KafkaCluster = &latest
			require.NoError(t, r.Reconcile(logr.Discard()))
			var pods corev1.PodList
			require.NoError(t, c.List(ctx, &pods, client.InNamespace(cluster.Namespace), client.MatchingLabels(brokerTestLabels(cluster.Name, "1"))))
			require.Len(t, pods.Items, 1, "replacement pod for removed broker 1 must be created")
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pvc1), &corev1.PersistentVolumeClaim{}),
				"PVC of removed broker 1 must remain intact after replacement")
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
			require.Equal(t, v1beta1.GracefulDownscaleRequired, latest.Status.BrokersState["1"].GracefulActionState.CruiseControlState)
		})
	}
}

func TestFailedRemovedBrokerDeletedDirectly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name           string
		kraftMode      bool
		controllerOnly bool
		initialState   v1beta1.CruiseControlState
	}{
		{
			name:           "failed controller-only node outside spec is deleted directly",
			kraftMode:      true,
			controllerOnly: true,
			initialState:   v1beta1.GracefulUpscaleSucceeded,
		},
		{
			name:         "failed removed broker in GracefulUpscaleRequired absent from CC is deleted directly",
			initialState: v1beta1.GracefulUpscaleRequired,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cluster := newRecoveryTestCluster(0)
			cluster.Spec.KRaftMode = tc.kraftMode
			cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
				ConfigurationState:  v1beta1.ConfigInSync,
				GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: tc.initialState},
			}

			pvc1 := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
			setClusterControllerOwnerRef(pvc1, cluster)
			cm1 := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster-config-1",
					Namespace: cluster.Namespace,
				},
			}
			labels := brokerTestLabels(cluster.Name, "1")
			if tc.controllerOnly {
				labels[v1beta1.ProcessRolesKey] = v1beta1.ControllerNodeProcessRole
			}
			failedPod1 := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster-1-failed",
					Namespace: cluster.Namespace,
					UID:       "uid-1-failed",
					Labels:    labels,
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}},
					Volumes: []corev1.Volume{{
						Name: kafkaDataVolumeMount + "0",
						VolumeSource: corev1.VolumeSource{
							PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvc1.Name},
						},
					}},
				},
				Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
			}
			setClusterControllerOwnerRef(failedPod1, cluster)

			var sawDownscaleRequired bool
			c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
				WithStatusSubresource(cluster).
				WithObjects(cluster, pvc1, cm1, failedPod1).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceUpdate: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						if kc, ok := obj.(*v1beta1.KafkaCluster); ok {
							if bs, exists := kc.Status.BrokersState["1"]; exists && bs.GracefulActionState.CruiseControlState == v1beta1.GracefulDownscaleRequired {
								sawDownscaleRequired = true
							}
						}
						return cl.Status().Update(ctx, obj, opts...)
					},
				}).Build()
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

			ctrl := gomock.NewController(t)
			ccScaler := controllerMocks.NewMockCruiseControlScaler(ctrl)
			ccScaler.EXPECT().BrokersWithState(gomock.Any(), gomock.Any()).Return([]string{"0"}, nil).AnyTimes()

			r := New(c, c, cluster, kafkaclient.NewMockProvider())
			r.CruiseControlScalerFactory = controllerMocks.NewMockScaleFactory(ccScaler)

			require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))
			require.False(t, sawDownscaleRequired, "node must never be marked GracefulDownscaleRequired")
			require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(failedPod1), &corev1.Pod{})),
				"failed pod outside spec must be deleted directly")
			require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pvc1), &corev1.PersistentVolumeClaim{})),
				"PVC of directly deleted broker must be deleted")
			// In KRaft mode, the status goes once the pod is gone.
			require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))
			var latest v1beta1.KafkaCluster
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
			_, stillInStatus := latest.Status.BrokersState["1"]
			require.False(t, stillInStatus, "status of directly deleted broker must be removed")
		})
	}
}

func TestReconcileKafkaPodDeleteOwnershipAndUIDPrecondition(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("ignores pod controlled by another owner matching cluster labels", func(t *testing.T) {
		t.Parallel()
		cluster := newRecoveryTestCluster(0)
		cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
			ConfigurationState:  v1beta1.ConfigInSync,
			GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleSucceeded},
		}
		otherCluster := cluster.DeepCopy()
		otherCluster.UID = "other-cluster-uid"
		foreignPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-1-foreign",
				Namespace: cluster.Namespace,
				UID:       "foreign-uid",
				Labels:    brokerTestLabels(cluster.Name, "1"),
			},
		}
		setClusterControllerOwnerRef(foreignPod, otherCluster)

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, foreignPod).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		r := New(c, c, cluster, kafkaclient.NewMockProvider())
		r.CruiseControlScalerFactory = func(ctx context.Context, kc *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
			t.Fatal("must not call Cruise Control when only foreign-controlled pods match")
			return nil, nil
		}

		require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(foreignPod), &corev1.Pod{}),
			"pod controlled by another owner must not be deleted")
	})

	t.Run("deletes ownerless pod of drained broker", func(t *testing.T) {
		t.Parallel()
		cluster := newRecoveryTestCluster(0)
		cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
			ConfigurationState:  v1beta1.ConfigInSync,
			GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleSucceeded},
		}
		ownerlessPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-1-ownerless",
				Namespace: cluster.Namespace,
				UID:       "ownerless-pod-uid",
				Labels:    brokerTestLabels(cluster.Name, "1"),
			},
		}

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, ownerlessPod).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		r := New(c, c, cluster, kafkaclient.NewMockProvider())
		require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(ownerlessPod), &corev1.Pod{})),
			"ownerless pod of drained broker must be deleted")
	})

	t.Run("deletes controlled pod with UID precondition", func(t *testing.T) {
		t.Parallel()
		cluster := newRecoveryTestCluster(0)
		cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
			ConfigurationState:  v1beta1.ConfigInSync,
			GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleSucceeded},
		}
		ownedPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-1-owned",
				Namespace: cluster.Namespace,
				UID:       "owned-pod-uid",
				Labels:    brokerTestLabels(cluster.Name, "1"),
			},
		}
		setClusterControllerOwnerRef(ownedPod, cluster)

		var seenPodUIDPrecondition *types.UID
		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, ownedPod).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*corev1.Pod); ok {
						deleteOpts := &client.DeleteOptions{}
						for _, opt := range opts {
							opt.ApplyToDelete(deleteOpts)
						}
						if deleteOpts.Preconditions != nil {
							seenPodUIDPrecondition = deleteOpts.Preconditions.UID
						}
					}
					return cl.Delete(ctx, obj, opts...)
				},
			}).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		r := New(c, c, cluster, kafkaclient.NewMockProvider())
		r.CruiseControlScalerFactory = func(ctx context.Context, cluster *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
			t.Fatal("Cruise Control must not be called for GracefulDownscaleSucceeded broker")
			return nil, nil
		}

		require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))
		require.NotNil(t, seenPodUIDPrecondition, "pod delete must pass UID precondition")
		require.Equal(t, ownedPod.UID, *seenPodUIDPrecondition)
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(ownedPod), &corev1.Pod{})))
	})
}

//nolint:funlen
func TestReconcileKafkaPodDeleteStorageCleanup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	newDownscaleCluster := func(headless bool) *v1beta1.KafkaCluster {
		cluster := newRecoveryTestCluster(0)
		cluster.Spec.HeadlessServiceEnabled = headless
		cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
			ConfigurationState:  v1beta1.ConfigInSync,
			GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleSucceeded},
		}
		return cluster
	}

	newCCFactory := func(t *testing.T) func(context.Context, *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
		return func(ctx context.Context, cluster *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
			t.Fatal("Cruise Control must not be called for GracefulDownscaleSucceeded broker")
			return nil, nil
		}
	}

	t.Run("broker with emptyDir storage finishes downscale and removes broker status", func(t *testing.T) {
		t.Parallel()
		cluster := newDownscaleCluster(true)
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-1-emptydir",
				Namespace: cluster.Namespace,
				UID:       "pod-uid-1",
				Labels:    brokerTestLabels(cluster.Name, "1"),
			},
			Spec: corev1.PodSpec{
				Volumes: []corev1.Volume{{
					Name:         kafkaDataVolumeMount + "0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
				}},
			},
		}
		setClusterControllerOwnerRef(pod, cluster)

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, pod).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		r := New(c, c, cluster, kafkaclient.NewMockProvider())
		r.CruiseControlScalerFactory = newCCFactory(t)

		require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))
		var latest v1beta1.KafkaCluster
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
		_, exists := latest.Status.BrokersState["1"]
		require.False(t, exists, "broker status must be removed after downscale with emptyDir")
	})

	t.Run("ownerless broker PVC and another broker's PVC referenced by extra volume stay while owned claim is deleted with UID precondition", func(t *testing.T) {
		t.Parallel()
		cluster := newDownscaleCluster(true)
		ownedPVC := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
		ownedPVC.UID = "owned-pvc-uid"
		setClusterControllerOwnerRef(ownedPVC, cluster)

		ownerlessPVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test-cluster-1-storage-1-restored",
				Namespace:   cluster.Namespace,
				UID:         "ownerless-pvc-uid",
				Labels:      brokerTestLabels(cluster.Name, "1"),
				Annotations: map[string]string{"mountPath": "/kafka-logs-1"},
			},
		}

		otherBrokerPVC := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0")
		otherBrokerPVC.UID = "other-broker-pvc-uid"
		setClusterControllerOwnerRef(otherBrokerPVC, cluster)

		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-1-volumes",
				Namespace: cluster.Namespace,
				UID:       "pod-uid-2",
				Labels:    brokerTestLabels(cluster.Name, "1"),
			},
			Spec: corev1.PodSpec{
				Volumes: []corev1.Volume{
					{
						Name: kafkaDataVolumeMount + "0",
						VolumeSource: corev1.VolumeSource{
							PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: ownedPVC.Name},
						},
					},
					{
						Name: kafkaDataVolumeMount + "99",
						VolumeSource: corev1.VolumeSource{
							PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: otherBrokerPVC.Name},
						},
					},
				},
			},
		}
		setClusterControllerOwnerRef(pod, cluster)

		var seenPVCUIDPrecondition *types.UID
		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, pod, ownedPVC, ownerlessPVC, otherBrokerPVC).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
						deleteOpts := &client.DeleteOptions{}
						for _, opt := range opts {
							opt.ApplyToDelete(deleteOpts)
						}
						if deleteOpts.Preconditions != nil {
							seenPVCUIDPrecondition = deleteOpts.Preconditions.UID
						}
					}
					return cl.Delete(ctx, obj, opts...)
				},
			}).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		r := New(c, c, cluster, kafkaclient.NewMockProvider())
		r.CruiseControlScalerFactory = newCCFactory(t)

		require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))
		require.NotNil(t, seenPVCUIDPrecondition, "owned PVC delete must pass UID precondition")
		require.Equal(t, ownedPVC.UID, *seenPVCUIDPrecondition)
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(ownedPVC), &corev1.PersistentVolumeClaim{})),
			"owned claim must be deleted")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ownerlessPVC), &corev1.PersistentVolumeClaim{}),
			"ownerless PVC must survive broker cleanup")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(otherBrokerPVC), &corev1.PersistentVolumeClaim{}),
			"another broker's controlled PVC referenced by an extra volume must not be deleted")
		var latest v1beta1.KafkaCluster
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
		_, exists := latest.Status.BrokersState["1"]
		require.False(t, exists, "broker status must be removed")
	})

	t.Run("missing Service or missing PVC does not stop cleanup", func(t *testing.T) {
		t.Parallel()
		cluster := newDownscaleCluster(false)
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-1-missing-deps",
				Namespace: cluster.Namespace,
				UID:       "pod-uid-3",
				Labels:    brokerTestLabels(cluster.Name, "1"),
			},
			Spec: corev1.PodSpec{
				Volumes: []corev1.Volume{{
					Name: kafkaDataVolumeMount + "0",
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "already-gone-pvc"},
					},
				}},
			},
		}
		setClusterControllerOwnerRef(pod, cluster)

		// Neither ConfigMap, Service, nor PVC exists.
		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, pod).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		r := New(c, c, cluster, kafkaclient.NewMockProvider())
		r.CruiseControlScalerFactory = newCCFactory(t)

		require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))
		var latest v1beta1.KafkaCluster
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
		_, exists := latest.Status.BrokersState["1"]
		require.False(t, exists, "broker status must still be removed when Service and PVC are already missing")
	})

	t.Run("transient PVC deletion failure keeps Pod until next pass removes PVC, status, and Pod", func(t *testing.T) {
		t.Parallel()
		cluster := newDownscaleCluster(false)
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf(brokerConfigTemplate+"-%s", cluster.Name, "1"),
				Namespace: cluster.Namespace,
			},
		}
		svc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-%s", cluster.Name, "1"),
				Namespace: cluster.Namespace,
			},
		}
		pvc := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
		pvc.UID = "pvc-uid-retry"
		setClusterControllerOwnerRef(pvc, cluster)

		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-1-pvc-retry",
				Namespace: cluster.Namespace,
				UID:       "pod-uid-pvc-retry",
				Labels:    brokerTestLabels(cluster.Name, "1"),
			},
			Spec: corev1.PodSpec{
				Volumes: []corev1.Volume{{
					Name: kafkaDataVolumeMount + "0",
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvc.Name},
					},
				}},
			},
		}
		setClusterControllerOwnerRef(pod, cluster)

		pvcDeleteAttempts := 0
		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, cm, svc, pvc, pod).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
						pvcDeleteAttempts++
						if pvcDeleteAttempts == 1 {
							return errors.New("transient pvc delete error")
						}
					}
					return cl.Delete(ctx, obj, opts...)
				},
			}).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		r := New(c, c, cluster, kafkaclient.NewMockProvider())
		r.CruiseControlScalerFactory = newCCFactory(t)

		// Pass 1: PVC delete fails; Pod, PVC, and broker status must still exist for retry.
		require.Error(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{}),
			"Pod must stay until PVC and status are deleted")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pvc), &corev1.PersistentVolumeClaim{}),
			"PVC must still exist after failed delete")
		var latest v1beta1.KafkaCluster
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
		_, exists := latest.Status.BrokersState["1"]
		require.True(t, exists, "broker status must stay until PVC deletion succeeds")

		// Pass 2: retry deletes PVC, broker status, and Pod.
		r.KafkaCluster = &latest
		require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(cm), &corev1.ConfigMap{})))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(svc), &corev1.Service{})))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pvc), &corev1.PersistentVolumeClaim{})))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{})))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
		_, exists = latest.Status.BrokersState["1"]
		require.False(t, exists, "broker status must be removed on retry")
	})

	t.Run("transient Pod deletion failure keeps drained broker status and finishes on next pass without Cruise Control", func(t *testing.T) {
		t.Parallel()
		cluster := newDownscaleCluster(false)
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf(brokerConfigTemplate+"-%s", cluster.Name, "1"),
				Namespace: cluster.Namespace,
			},
		}
		svc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-%s", cluster.Name, "1"),
				Namespace: cluster.Namespace,
			},
		}
		pvc := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
		pvc.UID = "pvc-uid-pod-retry"
		// Simulate kubernetes.io/pvc-protection holding the PVC in Terminating while the Pod still exists.
		pvc.Finalizers = []string{"kubernetes.io/pvc-protection"}
		setClusterControllerOwnerRef(pvc, cluster)

		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-1-pod-retry",
				Namespace: cluster.Namespace,
				UID:       "pod-uid-pod-retry",
				Labels:    brokerTestLabels(cluster.Name, "1"),
			},
			Spec: corev1.PodSpec{
				Volumes: []corev1.Volume{{
					Name: kafkaDataVolumeMount + "0",
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvc.Name},
					},
				}},
			},
		}
		setClusterControllerOwnerRef(pod, cluster)

		podDeleteAttempts := 0
		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, cm, svc, pvc, pod).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*corev1.Pod); ok {
						podDeleteAttempts++
						if podDeleteAttempts == 1 {
							return errors.New("transient pod delete error")
						}
					}
					return cl.Delete(ctx, obj, opts...)
				},
			}).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		r := New(c, c, cluster, kafkaclient.NewMockProvider())
		r.CruiseControlScalerFactory = newCCFactory(t)

		// Pass 1: ConfigMap, Service, and PVC (marked Terminating) are cleaned up, then Pod delete fails; drained status stays.
		require.Error(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(cm), &corev1.ConfigMap{})))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(svc), &corev1.Service{})))
		var gotPVC corev1.PersistentVolumeClaim
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pvc), &gotPVC))
		require.NotNil(t, gotPVC.DeletionTimestamp, "PVC must be marked terminating while Pod still exists")
		var latest v1beta1.KafkaCluster
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
		require.Equal(t, v1beta1.GracefulDownscaleSucceeded, latest.Status.BrokersState["1"].GracefulActionState.CruiseControlState,
			"drained broker status must stay until Pod deletion succeeds")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{}))

		// Pass 2: finishes without Cruise Control; terminating PVC is accepted, Pod is deleted, and status is removed.
		r.KafkaCluster = &latest
		require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{})))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
		_, exists := latest.Status.BrokersState["1"]
		require.False(t, exists, "drained broker status must be removed after Pod deletion")
	})

	t.Run("transient status deletion failure after drained Pod deletion is cleaned up on next pass", func(t *testing.T) {
		t.Parallel()
		cluster := newDownscaleCluster(false)
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf(brokerConfigTemplate+"-%s", cluster.Name, "1"),
				Namespace: cluster.Namespace,
			},
		}
		svc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-%s", cluster.Name, "1"),
				Namespace: cluster.Namespace,
			},
		}
		pvc := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
		pvc.UID = "pvc-uid-status-retry"
		setClusterControllerOwnerRef(pvc, cluster)

		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-1-status-retry",
				Namespace: cluster.Namespace,
				UID:       "pod-uid-status-retry",
				Labels:    brokerTestLabels(cluster.Name, "1"),
			},
			Spec: corev1.PodSpec{
				Volumes: []corev1.Volume{{
					Name: kafkaDataVolumeMount + "0",
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvc.Name},
					},
				}},
			},
		}
		setClusterControllerOwnerRef(pod, cluster)

		statusUpdateAttempts := 0
		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, cm, svc, pvc, pod).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					statusUpdateAttempts++
					if statusUpdateAttempts == 1 {
						return errors.New("transient status delete error")
					}
					return cl.Status().Update(ctx, obj, opts...)
				},
			}).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		r := New(c, c, cluster, kafkaclient.NewMockProvider())
		r.CruiseControlScalerFactory = newCCFactory(t)

		// Pass 1: Pod is deleted before status deletion fails; status stays for podless cleanup.
		require.Error(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{})),
			"drained broker Pod must be deleted before status removal")
		var latest v1beta1.KafkaCluster
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
		require.Equal(t, v1beta1.GracefulDownscaleSucceeded, latest.Status.BrokersState["1"].GracefulActionState.CruiseControlState,
			"drained broker status must stay after failed status delete")

		// Pass 2: podless cleanup removes the remaining status without Cruise Control.
		r.KafkaCluster = &latest
		require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
		_, exists := latest.Status.BrokersState["1"]
		require.False(t, exists, "podless cleanup must remove drained broker status on retry")
	})

	t.Run("non-drained broker is recorded as drained before its Pod is deleted, so a failed status update keeps the Pod for retry", func(t *testing.T) {
		t.Parallel()
		cluster := newRecoveryTestCluster(0)
		cluster.Spec.KRaftMode = true
		cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
			ConfigurationState:  v1beta1.ConfigInSync,
			GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleSucceeded},
		}
		labels := brokerTestLabels(cluster.Name, "1")
		labels[v1beta1.ProcessRolesKey] = v1beta1.ControllerNodeProcessRole
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-1-controller-status-retry",
				Namespace: cluster.Namespace,
				UID:       "pod-uid-controller-status-retry",
				Labels:    labels,
			},
		}
		setClusterControllerOwnerRef(pod, cluster)

		statusUpdateAttempts := 0
		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, pod).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					statusUpdateAttempts++
					if statusUpdateAttempts == 1 {
						return errors.New("transient status delete error")
					}
					return cl.Status().Update(ctx, obj, opts...)
				},
			}).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		r := New(c, c, cluster, kafkaclient.NewMockProvider())
		r.CruiseControlScalerFactory = newCCFactory(t)

		// Pass 1: the status update fails before the Pod delete; both Pod and status stay so the next pass can retry.
		require.Error(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{}),
			"non-drained broker Pod must stay when the status update fails")
		var latest v1beta1.KafkaCluster
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
		require.Contains(t, latest.Status.BrokersState, "1")

		// Pass 2: the retry deletes the Pod. Pass 3 finds it gone and deletes the status.
		r.KafkaCluster = &latest
		require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{})))
		require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
		require.NotContains(t, latest.Status.BrokersState, "1")
	})
}

func TestLeavingBrokerWithDrainingDiskPreservesVolumeAndLogDirsOnRecovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cluster := newRecoveryTestCluster(0, 1)
	removedBroker := cluster.Spec.Brokers[1]
	backup1, err := util.GzipAndBase64BrokerConfiguration(&removedBroker)
	require.NoError(t, err)
	cluster.Spec.Brokers = cluster.Spec.Brokers[:1]
	cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
		ConfigurationState:  v1beta1.ConfigInSync,
		ConfigurationBackup: backup1,
		Version:             "3.9.0",
		Image:               "kafka:3.9.0",
		GracefulActionState: v1beta1.GracefulActionState{
			CruiseControlState: v1beta1.GracefulUpscaleSucceeded,
			VolumeStates: map[string]v1beta1.VolumeState{
				"/kafka-logs-1": {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRunning},
			},
		},
	}

	pvc0 := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0")
	pvc1a := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
	pvc1b := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-1", "1", "/kafka-logs-1")
	healthyPod0 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-0-ok",
			Namespace: cluster.Namespace,
			UID:       "uid-0",
			Labels:    brokerTestLabels(cluster.Name, "0"),
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	setClusterControllerOwnerRef(healthyPod0, cluster)

	failedPod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-1-failed",
			Namespace: cluster.Namespace,
			UID:       "uid-1-failed",
			Labels:    brokerTestLabels(cluster.Name, "1"),
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
		Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
	}
	setClusterControllerOwnerRef(failedPod1, cluster)
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(failedPod1))

	cm1 := newTestBrokerConfigMap(cluster, "1", "broker.id=1\nadvertised.listeners=INTERNAL://test-cluster-1.kafka.svc.cluster.local:29092\nlog.dirs=/kafka-logs-0/kafka,/kafka-logs-1/kafka\n")

	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
		WithStatusSubresource(cluster).
		WithObjects(cluster, cm1, pvc0, pvc1a, pvc1b, healthyPod0, failedPod1).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	ctrl := gomock.NewController(t)
	ccScaler := controllerMocks.NewMockCruiseControlScaler(ctrl)
	ccScaler.EXPECT().BrokersWithState(gomock.Any(), gomock.Any()).Return([]string{"0", "1"}, nil).AnyTimes()

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	backoff := NewPodRecoveryBackoffWithClock(func() time.Time { return now })
	kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
	require.NoError(t, err)
	provider := &kafkaclient.MockedProvider{}
	provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)
	r := New(c, c, cluster, provider).WithPodRecoveryBackoff(backoff)
	r.CruiseControlScalerFactory = controllerMocks.NewMockScaleFactory(ccScaler)

	brokerConfig0, err := cluster.Spec.Brokers[0].GetBrokerConfig(cluster.Spec)
	require.NoError(t, err)
	desired0, err := r.desiredPodForBroker(ctx, cluster.Spec.Brokers[0], brokerConfig0, nil, -1, cluster.Spec.HeadlessServiceEnabled, false, logr.Discard())
	require.NoError(t, err)
	healthyPod0.Spec = desired0.Spec
	healthyPod0.Labels = desired0.Labels
	healthyPod0.Annotations = desired0.Annotations
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(healthyPod0))
	require.NoError(t, c.Update(ctx, healthyPod0))

	// Pass 1: transitions to GracefulDownscaleRequired (keeping VolumeStates) and deletes failed Pod.
	require.NoError(t, r.Reconcile(logr.Discard()))
	var latest v1beta1.KafkaCluster
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
	require.Equal(t, v1beta1.GracefulDownscaleRequired, latest.Status.BrokersState["1"].GracefulActionState.CruiseControlState)
	require.Contains(t, latest.Status.BrokersState["1"].GracefulActionState.VolumeStates, "/kafka-logs-1",
		"transitioning to GracefulDownscaleRequired must keep draining disk VolumeStates")

	// Pass 2: replacement Pod mounts both PVCs and ConfigMap includes /kafka-logs-1 in log.dirs.
	r.KafkaCluster = &latest
	require.NoError(t, r.Reconcile(logr.Discard()))
	var pods corev1.PodList
	require.NoError(t, c.List(ctx, &pods, client.InNamespace(cluster.Namespace), client.MatchingLabels(brokerTestLabels(cluster.Name, "1"))))
	require.Len(t, pods.Items, 1)
	var mountedClaims []string
	for _, v := range pods.Items[0].Spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			mountedClaims = append(mountedClaims, v.PersistentVolumeClaim.ClaimName)
		}
	}
	require.Contains(t, mountedClaims, pvc1a.Name)
	require.Contains(t, mountedClaims, pvc1b.Name, "replacement Pod of leaving broker must mount draining disk PVC")

	var latestCM1 corev1.ConfigMap
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: "test-cluster-config-1"}, &latestCM1))
	require.Contains(t, latestCM1.Data["broker-config"], "/kafka-logs-0/kafka")
	require.Contains(t, latestCM1.Data["broker-config"], "/kafka-logs-1/kafka", "replacement ConfigMap must keep draining disk in log.dirs")
}

func TestHeadlessRemovedBrokerWithStoppedHelperNotRestored(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cluster := newRecoveryTestCluster(0, 1)
	cluster.Spec.HeadlessServiceEnabled = true
	removedBroker := cluster.Spec.Brokers[1]
	backup1, err := util.GzipAndBase64BrokerConfiguration(&removedBroker)
	require.NoError(t, err)
	cluster.Spec.Brokers = cluster.Spec.Brokers[:1]
	cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
		ConfigurationState:  v1beta1.ConfigInSync,
		ConfigurationBackup: backup1,
		GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleRequired},
	}

	pvc0 := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0")
	pvc1 := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
	healthyPod0 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-0-ok",
			Namespace: cluster.Namespace,
			UID:       "uid-0",
			Labels:    brokerTestLabels(cluster.Name, "0"),
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	setClusterControllerOwnerRef(healthyPod0, cluster)

	stoppedHelperPod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-1-stopped-helper",
			Namespace: cluster.Namespace,
			UID:       "uid-1-stopped-helper",
			Labels:    brokerTestLabels(cluster.Name, "1"),
		},
		Spec: corev1.PodSpec{
			Subdomain:     fmt.Sprintf(kafkautils.HeadlessServiceTemplate, cluster.Name),
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{
				{Name: ContainerName, Image: "kafka:3.9.0"},
				{Name: "helper", Image: "helper:v1"},
			},
		},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}},
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: ContainerName, Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
				{Name: "helper", Ready: false, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"}}},
			},
		},
	}
	setClusterControllerOwnerRef(stoppedHelperPod1, cluster)
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(stoppedHelperPod1))

	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
		WithStatusSubresource(cluster).
		WithObjects(cluster, pvc0, pvc1, healthyPod0, stoppedHelperPod1).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
	require.NoError(t, err)
	provider := &kafkaclient.MockedProvider{}
	provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)
	r := New(c, c, cluster, provider)
	r.CruiseControlScalerFactory = func(ctx context.Context, cluster *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
		t.Fatal("Cruise Control should not be called when removed broker is already GracefulDownscaleRequired")
		return nil, nil
	}

	bCfg0, err := cluster.Spec.Brokers[0].GetBrokerConfig(cluster.Spec)
	require.NoError(t, err)
	desired0, err := r.desiredPodForBroker(ctx, cluster.Spec.Brokers[0], bCfg0, nil, -1, cluster.Spec.HeadlessServiceEnabled, false, logr.Discard())
	require.NoError(t, err)
	healthyPod0.Spec = desired0.Spec
	healthyPod0.Labels = desired0.Labels
	healthyPod0.Annotations = desired0.Annotations
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(healthyPod0))
	require.NoError(t, c.Update(ctx, healthyPod0))

	require.NoError(t, r.Reconcile(logr.Discard()))
	var gotPod1 corev1.Pod
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(stoppedHelperPod1), &gotPod1))
	require.Equal(t, stoppedHelperPod1.UID, gotPod1.UID,
		"removed broker in headless mode with only a stopped helper must not be restored or deleted")
}

// A leaving broker with a stopped helper keeps running and stays in its Service, so that Cruise Control can drain it.
// The Service can come from an older operator version, which did not publish brokers that are not ready.
func TestLeavingBrokerWithStoppedHelperStaysReachable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name                   string
		headlessServiceEnabled bool
		podSubdomain           string
		advertisedListeners    string
	}{
		{
			name:                   "headless pod while HeadlessServiceEnabled is false",
			headlessServiceEnabled: false,
			podSubdomain:           "test-cluster-headless",
			advertisedListeners:    "INTERNAL://test-cluster-1.test-cluster-headless.kafka.svc.cluster.local:29092",
		},
		{
			name:                   "pod with its own Service while HeadlessServiceEnabled is true",
			headlessServiceEnabled: true,
			advertisedListeners:    "INTERNAL://test-cluster-1.kafka.svc.cluster.local:29092",
		},
		{
			name:                "pod with its own Service",
			advertisedListeners: "INTERNAL://test-cluster-1.kafka.svc.cluster.local:29092",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cluster, _, healthyPod0, baseObjs := newLeavingBrokerClusterFixture(t, func(cluster *v1beta1.KafkaCluster) {
				cluster.Spec.HeadlessServiceEnabled = tc.headlessServiceEnabled
			})

			cm1 := newTestBrokerConfigMap(cluster, "1", "broker.id=1\nadvertised.listeners="+tc.advertisedListeners+"\nlog.dirs=/kafka-logs-0/kafka\n")
			stoppedHelperPod1 := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster-1-stopped-helper",
					Namespace: cluster.Namespace,
					UID:       "uid-1-stopped-helper",
					Labels:    brokerTestLabels(cluster.Name, "1"),
				},
				Spec: corev1.PodSpec{
					Subdomain:     tc.podSubdomain,
					RestartPolicy: corev1.RestartPolicyNever,
					Containers: []corev1.Container{
						{Name: ContainerName, Image: "kafka:3.9.0"},
						{Name: "helper", Image: "helper:v1"},
					},
				},
				Status: corev1.PodStatus{
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}},
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: ContainerName, Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
						{Name: "helper", Ready: false, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"}}},
					},
				},
			}
			setClusterControllerOwnerRef(stoppedHelperPod1, cluster)
			require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(stoppedHelperPod1))

			oldService := (&Reconciler{Reconciler: resources.Reconciler{KafkaCluster: cluster}}).service(1, nil)
			oldService.Spec.PublishNotReadyAddresses = false
			setClusterControllerOwnerRef(oldService, cluster)

			r, c := newLeavingBrokerReconciler(t, cluster, healthyPod0, append(baseObjs, cm1, stoppedHelperPod1, oldService)...)
			require.NoError(t, r.Reconcile(logr.Discard()))

			var gotPod1 corev1.Pod
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(stoppedHelperPod1), &gotPod1), "the pod must not be deleted")
			require.Equal(t, stoppedHelperPod1.UID, gotPod1.UID)
			var gotService corev1.Service
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(oldService), &gotService))
			require.True(t, gotService.Spec.PublishNotReadyAddresses)
		})
	}
}

func TestReconcileKafkaPodDeleteCruiseControlOutageAndSkip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("CC outage cleans controller-only and drained brokers, keeps GracefulUpscaleRequired, returns CC error", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name            string
			brokersStateErr bool
		}{
			{name: "factory error", brokersStateErr: false},
			{name: "BrokersWithState error", brokersStateErr: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				cluster := newRecoveryTestCluster(0)
				cluster.Spec.KRaftMode = true
				cluster.Status.BrokersState["10"] = v1beta1.BrokerState{
					GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleSucceeded},
				}
				cluster.Status.BrokersState["11"] = v1beta1.BrokerState{
					GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleSucceeded},
				}
				cluster.Status.BrokersState["12"] = v1beta1.BrokerState{
					GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleRequired},
				}

				ctrlPod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-cluster-10-ctrl",
						Namespace: cluster.Namespace,
						UID:       "uid-10",
						Labels: func() map[string]string {
							l := brokerTestLabels(cluster.Name, "10")
							l[v1beta1.ProcessRolesKey] = v1beta1.ControllerNodeProcessRole
							return l
						}(),
					},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName}}},
				}
				setClusterControllerOwnerRef(ctrlPod, cluster)

				drainedPod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-cluster-11-drained",
						Namespace: cluster.Namespace,
						UID:       "uid-11",
						Labels:    brokerTestLabels(cluster.Name, "11"),
					},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName}}},
				}
				setClusterControllerOwnerRef(drainedPod, cluster)

				upscalingPod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-cluster-12-upscaling",
						Namespace: cluster.Namespace,
						UID:       "uid-12",
						Labels:    brokerTestLabels(cluster.Name, "12"),
					},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName}}},
				}
				setClusterControllerOwnerRef(upscalingPod, cluster)

				noStatePod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-cluster-13-no-state",
						Namespace: cluster.Namespace,
						UID:       "uid-13",
						Labels:    brokerTestLabels(cluster.Name, "13"),
					},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName}}},
				}
				setClusterControllerOwnerRef(noStatePod, cluster)

				c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
					WithStatusSubresource(cluster).
					WithObjects(cluster, ctrlPod, drainedPod, upscalingPod, noStatePod).Build()
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

				ccCalls := 0
				r := New(c, c, cluster, kafkaclient.NewMockProvider())
				if tc.brokersStateErr {
					ctrl := gomock.NewController(t)
					ccScaler := controllerMocks.NewMockCruiseControlScaler(ctrl)
					ccScaler.EXPECT().BrokersWithState(gomock.Any(), gomock.Any()).Return(nil, errors.New("cruise control request failed")).Times(1)
					r.CruiseControlScalerFactory = func(ctx context.Context, cluster *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
						ccCalls++
						return ccScaler, nil
					}
				} else {
					r.CruiseControlScalerFactory = func(ctx context.Context, cluster *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
						ccCalls++
						return nil, errors.New("cruise control unreachable")
					}
				}

				err := r.reconcileKafkaPodDelete(ctx, logr.Discard())
				require.True(t, errors.As(err, &errorfactory.CruiseControlNotReady{}), "expected CruiseControlNotReady, got %v", err)
				require.Equal(t, 1, ccCalls)
				require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(ctrlPod), &corev1.Pod{})),
					"controller-only node must be cleaned despite CC outage")
				require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(drainedPod), &corev1.Pod{})),
					"GracefulDownscaleSucceeded broker must be cleaned despite CC outage")
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(upscalingPod), &corev1.Pod{}),
					"GracefulUpscaleRequired broker must NOT be deleted when CC is unreachable")
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(noStatePod), &corev1.Pod{}),
					"removed broker without BrokersState must NOT be deleted when CC is unreachable")

				var latest v1beta1.KafkaCluster
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
				for _, id := range []string{"10", "11"} {
					require.Equal(t, v1beta1.GracefulDownscaleSucceeded, latest.Status.BrokersState[id].GracefulActionState.CruiseControlState,
						"the status stays until the next pass finds the pod gone")
				}
				require.Contains(t, latest.Status.BrokersState, "12")
			})
		}
	})

	t.Run("does not call Cruise Control when no removed broker needs it", func(t *testing.T) {
		t.Parallel()
		cluster := newRecoveryTestCluster(0)
		cluster.Spec.KRaftMode = true
		cluster.Status.BrokersState["10"] = v1beta1.BrokerState{
			GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleSucceeded},
		}
		cluster.Status.BrokersState["11"] = v1beta1.BrokerState{
			GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleSucceeded},
		}

		ctrlPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-10-ctrl",
				Namespace: cluster.Namespace,
				UID:       "uid-10",
				Labels: func() map[string]string {
					l := brokerTestLabels(cluster.Name, "10")
					l[v1beta1.ProcessRolesKey] = v1beta1.ControllerNodeProcessRole
					return l
				}(),
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName}}},
		}
		setClusterControllerOwnerRef(ctrlPod, cluster)

		drainedPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-11-drained",
				Namespace: cluster.Namespace,
				UID:       "uid-11",
				Labels:    brokerTestLabels(cluster.Name, "11"),
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName}}},
		}
		setClusterControllerOwnerRef(drainedPod, cluster)

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, ctrlPod, drainedPod).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		r := New(c, c, cluster, kafkaclient.NewMockProvider())
		r.CruiseControlScalerFactory = func(ctx context.Context, cluster *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
			t.Fatal("Cruise Control must not be called when only controller-only and drained brokers are removed")
			return nil, nil
		}

		require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(ctrlPod), &corev1.Pod{})))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(drainedPod), &corev1.Pod{})))
	})

	t.Run("removed broker without BrokersState entry requires Cruise Control before deletion", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name             string
			includeCtrlOnly  bool
			ccAvailable      bool
			wantBrokerGone   bool
			wantCtrlOnlyGone bool
		}{
			{
				name:           "single broker without state is kept when CC is unavailable",
				ccAvailable:    false,
				wantBrokerGone: false,
			},
			{
				name:             "broker without state is kept while controller-only without state is deleted during CC outage",
				includeCtrlOnly:  true,
				ccAvailable:      false,
				wantBrokerGone:   false,
				wantCtrlOnlyGone: true,
			},
			{
				name:           "broker without state is deleted when CC lookup succeeds",
				ccAvailable:    true,
				wantBrokerGone: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				cluster := newRecoveryTestCluster(0)
				cluster.Spec.KRaftMode = true

				orphanPod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-cluster-13-orphan",
						Namespace: cluster.Namespace,
						UID:       "uid-13",
						Labels:    brokerTestLabels(cluster.Name, "13"),
					},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName}}},
				}
				setClusterControllerOwnerRef(orphanPod, cluster)

				objs := []client.Object{cluster, orphanPod}
				var ctrlPod *corev1.Pod
				if tc.includeCtrlOnly {
					ctrlPod = &corev1.Pod{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-cluster-14-ctrl",
							Namespace: cluster.Namespace,
							UID:       "uid-14",
							Labels: func() map[string]string {
								l := brokerTestLabels(cluster.Name, "14")
								l[v1beta1.ProcessRolesKey] = v1beta1.ControllerNodeProcessRole
								return l
							}(),
						},
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName}}},
					}
					setClusterControllerOwnerRef(ctrlPod, cluster)
					objs = append(objs, ctrlPod)
				}

				c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
					WithStatusSubresource(cluster).
					WithObjects(objs...).Build()
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

				ccCalls := 0
				r := New(c, c, cluster, kafkaclient.NewMockProvider())
				if tc.ccAvailable {
					ctrl := gomock.NewController(t)
					ccScaler := controllerMocks.NewMockCruiseControlScaler(ctrl)
					ccScaler.EXPECT().BrokersWithState(gomock.Any(), gomock.Any()).Return([]string{"0"}, nil).Times(1)
					r.CruiseControlScalerFactory = func(ctx context.Context, cluster *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
						ccCalls++
						return ccScaler, nil
					}
				} else {
					r.CruiseControlScalerFactory = func(ctx context.Context, cluster *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
						ccCalls++
						return nil, errors.New("cruise control unreachable")
					}
				}

				err := r.reconcileKafkaPodDelete(ctx, logr.Discard())
				require.Equal(t, 1, ccCalls, "Cruise Control must be queried for a removed broker without BrokersState")
				if tc.ccAvailable {
					require.NoError(t, err)
				} else {
					require.True(t, errors.As(err, &errorfactory.CruiseControlNotReady{}), "expected CruiseControlNotReady, got %v", err)
				}

				gotErr := c.Get(ctx, client.ObjectKeyFromObject(orphanPod), &corev1.Pod{})
				if tc.wantBrokerGone {
					require.True(t, apierrors.IsNotFound(gotErr), "removed broker without state should be deleted when CC is available")
				} else {
					require.NoError(t, gotErr, "removed broker without state must not be deleted when CC is unavailable")
				}
				if ctrlPod != nil {
					ctrlErr := c.Get(ctx, client.ObjectKeyFromObject(ctrlPod), &corev1.Pod{})
					require.Equal(t, tc.wantCtrlOnlyGone, apierrors.IsNotFound(ctrlErr))
				}
			})
		}
	})
}

func TestTerminatingRemovedBrokerMarkedAndRestoredForDownscale(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	newBrokerPod := func(cluster *v1beta1.KafkaCluster, name, brokerID string, finalizers ...string) *corev1.Pod {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:       name,
				Namespace:  cluster.Namespace,
				UID:        types.UID("uid-" + name),
				Labels:     brokerTestLabels(cluster.Name, brokerID),
				Finalizers: finalizers,
			},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
		setClusterControllerOwnerRef(p, cluster)
		return p
	}

	t.Run("single removed broker with terminating pod is marked, disappears, and is recreated with its PVC", func(t *testing.T) {
		t.Parallel()
		cluster := newRecoveryTestCluster(0, 1)
		removedBroker := cluster.Spec.Brokers[1]
		backup1, err := util.GzipAndBase64BrokerConfiguration(&removedBroker)
		require.NoError(t, err)
		cluster.Spec.Brokers = cluster.Spec.Brokers[:1]
		cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
			ConfigurationState:  v1beta1.ConfigInSync,
			ConfigurationBackup: backup1,
			Version:             "3.9.0",
			Image:               "kafka:3.9.0",
			GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleSucceeded},
		}

		pvc0 := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0")
		pvc1 := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
		healthyPod0 := newBrokerPod(cluster, "test-cluster-0-ok", "0")
		healthyPod0.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		terminatingPod1 := newBrokerPod(cluster, "test-cluster-1-terminating", "1", "test/hold-termination")
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(terminatingPod1))

		cm1 := newTestBrokerConfigMap(cluster, "1", "broker.id=1\nadvertised.listeners=INTERNAL://test-cluster-1.kafka.svc.cluster.local:29092\nlog.dirs=/kafka-logs-0/kafka\n")

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, cm1, pvc0, pvc1, healthyPod0, terminatingPod1).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		require.NoError(t, c.Delete(ctx, terminatingPod1))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(terminatingPod1), terminatingPod1))
		require.NotNil(t, terminatingPod1.DeletionTimestamp, "pod 1 must be terminating before Pass 1")

		ctrl := gomock.NewController(t)
		ccScaler := controllerMocks.NewMockCruiseControlScaler(ctrl)
		ccScaler.EXPECT().BrokersWithState(gomock.Any(), gomock.Any()).Return([]string{"0", "1"}, nil).Times(1)

		kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
		require.NoError(t, err)
		provider := &kafkaclient.MockedProvider{}
		provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)
		r := New(c, c, cluster, provider)
		r.CruiseControlScalerFactory = controllerMocks.NewMockScaleFactory(ccScaler)

		brokerConfig0, err := cluster.Spec.Brokers[0].GetBrokerConfig(cluster.Spec)
		require.NoError(t, err)
		desired0, err := r.desiredPodForBroker(ctx, cluster.Spec.Brokers[0], brokerConfig0, nil, -1, cluster.Spec.HeadlessServiceEnabled, false, logr.Discard())
		require.NoError(t, err)
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(desired0))
		healthyPod0.Spec = desired0.Spec
		healthyPod0.Labels = desired0.Labels
		healthyPod0.Annotations = desired0.Annotations
		require.NoError(t, c.Update(ctx, healthyPod0))

		// Pass 1: terminating removed broker 1 is marked GracefulDownscaleRequired; its Pod and PVC remain.
		require.NoError(t, r.Reconcile(logr.Discard()))
		var latest v1beta1.KafkaCluster
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
		require.Equal(t, v1beta1.GracefulDownscaleRequired, latest.Status.BrokersState["1"].GracefulActionState.CruiseControlState)
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(terminatingPod1), &corev1.Pod{}),
			"terminating pod must remain until termination completes")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pvc1), &corev1.PersistentVolumeClaim{}),
			"PVC of terminating removed broker must remain intact")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(healthyPod0), &corev1.Pod{}),
			"healthy broker 0 must stay untouched")

		// Terminating pod disappears.
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(terminatingPod1), terminatingPod1))
		terminatingPod1.Finalizers = nil
		require.NoError(t, c.Update(ctx, terminatingPod1))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(terminatingPod1), &corev1.Pod{})))

		// Pass 2: broker 1 is recreated from backup mounting its existing PVC.
		r.KafkaCluster = &latest
		require.NoError(t, r.Reconcile(logr.Discard()))
		var pods corev1.PodList
		require.NoError(t, c.List(ctx, &pods, client.InNamespace(cluster.Namespace), client.MatchingLabels(brokerTestLabels(cluster.Name, "1"))))
		require.Len(t, pods.Items, 1, "replacement pod for removed broker 1 must be created once terminating pod disappears")
		var mountedClaims []string
		for _, v := range pods.Items[0].Spec.Volumes {
			if v.PersistentVolumeClaim != nil {
				mountedClaims = append(mountedClaims, v.PersistentVolumeClaim.ClaimName)
			}
		}
		require.Contains(t, mountedClaims, pvc1.Name, "recreated pod must mount existing PVC")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(healthyPod0), &corev1.Pod{}),
			"healthy broker 0 must stay untouched across recreation")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
		require.Equal(t, v1beta1.GracefulDownscaleRequired, latest.Status.BrokersState["1"].GracefulActionState.CruiseControlState)
	})

	t.Run("mixed removed brokers mark both terminating and running candidates while cleaning drained broker", func(t *testing.T) {
		t.Parallel()
		cluster := newRecoveryTestCluster(0)
		cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
			GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleSucceeded},
		}
		cluster.Status.BrokersState["2"] = v1beta1.BrokerState{
			GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleSucceeded},
		}
		cluster.Status.BrokersState["3"] = v1beta1.BrokerState{
			GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleSucceeded},
		}

		terminatingPod1 := newBrokerPod(cluster, "test-cluster-1-terminating", "1", "test/hold-termination")
		runningPod2 := newBrokerPod(cluster, "test-cluster-2-running", "2")
		drainedPod3 := newBrokerPod(cluster, "test-cluster-3-drained", "3")

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, terminatingPod1, runningPod2, drainedPod3).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		require.NoError(t, c.Delete(ctx, terminatingPod1))

		ctrl := gomock.NewController(t)
		ccScaler := controllerMocks.NewMockCruiseControlScaler(ctrl)
		ccScaler.EXPECT().BrokersWithState(gomock.Any(), gomock.Any()).Return([]string{"0", "1", "2"}, nil).Times(1)

		r := New(c, c, cluster, kafkaclient.NewMockProvider())
		r.CruiseControlScalerFactory = controllerMocks.NewMockScaleFactory(ccScaler)

		require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))
		var latest v1beta1.KafkaCluster
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
		require.Equal(t, v1beta1.GracefulDownscaleRequired, latest.Status.BrokersState["1"].GracefulActionState.CruiseControlState)
		require.Equal(t, v1beta1.GracefulDownscaleRequired, latest.Status.BrokersState["2"].GracefulActionState.CruiseControlState)
		require.NotContains(t, latest.Status.BrokersState, "3")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(terminatingPod1), &corev1.Pod{}))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(runningPod2), &corev1.Pod{}))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(drainedPod3), &corev1.Pod{})))
	})

	t.Run("terminating pod without status entry is not marked and does not call Cruise Control", func(t *testing.T) {
		t.Parallel()
		cluster := newRecoveryTestCluster(0)
		terminatingPod1 := newBrokerPod(cluster, "test-cluster-1-terminating", "1", "test/hold-termination")

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, terminatingPod1).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		require.NoError(t, c.Delete(ctx, terminatingPod1))

		r := New(c, c, cluster, kafkaclient.NewMockProvider())
		r.CruiseControlScalerFactory = func(ctx context.Context, kc *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
			t.Fatal("Cruise Control must not be called for terminating pod without status entry")
			return nil, nil
		}

		require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))
		var latest v1beta1.KafkaCluster
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
		require.NotContains(t, latest.Status.BrokersState, "1")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(terminatingPod1), &corev1.Pod{}))
	})
}

func TestLeavingBrokerRecoveryKeepsConfigMapAndMountsLogDirsPVCs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const originalBrokerConfig = "broker.id=1\n" +
		"advertised.listeners=INTERNAL://test-cluster-1.kafka.svc.cluster.local:29092\n" +
		"log.dirs=/kafka-logs-0/kafka,/kafka-logs-1/kafka,/kafka-logs-3/kafka\n"

	runCase := func(t *testing.T, withFailedPod bool) {
		cluster := newRecoveryTestCluster(0, 1)
		removedBroker := cluster.Spec.Brokers[1]
		backup, err := util.GzipAndBase64BrokerConfiguration(&removedBroker)
		require.NoError(t, err)
		cluster.Spec.Brokers = cluster.Spec.Brokers[:1]
		// Broker 1 has no VolumeStates entry for /kafka-logs-1 (e.g. older operator dropped it),
		// yet its existing ConfigMap still lists /kafka-logs-1/kafka in log.dirs.
		// Leave Version/Image stale and PerBrokerConfigurationState out of sync to verify leaving
		// broker recovery skips version updates and per-broker dynamic config reconciliation.
		cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
			ConfigurationState:          v1beta1.ConfigInSync,
			PerBrokerConfigurationState: v1beta1.PerBrokerConfigOutOfSync,
			ConfigurationBackup:         backup,
			GracefulActionState: v1beta1.GracefulActionState{
				CruiseControlState: v1beta1.GracefulDownscaleRequired,
			},
			Version: "",
			Image:   "kafka:old",
		}

		pvc0 := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0")
		pvc1Main := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
		pvc1NoState := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-1", "1", "/kafka-logs-1")
		pvc1Drained := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-2", "1", "/kafka-logs-2")
		pvc1Terminating := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-3", "1", "/kafka-logs-3")
		pvc1Terminating.Finalizers = []string{"kubernetes.io/pvc-protection"}

		cm1 := newTestBrokerConfigMap(cluster, "1", originalBrokerConfig)
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(cm1))

		healthyPod0 := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-0-running",
				Namespace: cluster.Namespace,
				UID:       "uid-0",
				Labels:    brokerTestLabels(cluster.Name, "0"),
			},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		}
		setClusterControllerOwnerRef(healthyPod0, cluster)

		objs := []client.Object{cluster, pvc0, pvc1Main, pvc1NoState, pvc1Drained, pvc1Terminating, cm1, healthyPod0}
		var failedPod1 *corev1.Pod
		if withFailedPod {
			failedPod1 = &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster-1-failed",
					Namespace: cluster.Namespace,
					UID:       "uid-1-failed",
					Labels:    brokerTestLabels(cluster.Name, "1"),
				},
				Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
				Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
			}
			setClusterControllerOwnerRef(failedPod1, cluster)
			objs = append(objs, failedPod1)
		}

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(objs...).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		require.NoError(t, c.Delete(ctx, pvc1Terminating))

		kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
		require.NoError(t, err)
		provider := &kafkaclient.MockedProvider{}
		provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)

		r := New(c, c, cluster, provider)
		if withFailedPod {
			require.NoError(t, r.Reconcile(logr.Discard()))
			require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(failedPod1), &corev1.Pod{})),
				"failed pod of leaving broker must be deleted on pass 1")
			var cmAfterDelete corev1.ConfigMap
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cm1), &cmAfterDelete))
			require.Equal(t, originalBrokerConfig, cmAfterDelete.Data[kafkautils.ConfigPropertyName],
				"existing ConfigMap of leaving broker must remain byte-identical on delete pass")
		}

		require.NoError(t, r.Reconcile(logr.Discard()))

		var cmAfterCreate corev1.ConfigMap
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cm1), &cmAfterCreate))
		require.Equal(t, originalBrokerConfig, cmAfterCreate.Data[kafkautils.ConfigPropertyName],
			"existing ConfigMap of leaving broker must remain byte-identical with non-empty advertised.listeners")

		var pods1 corev1.PodList
		require.NoError(t, c.List(ctx, &pods1, client.InNamespace(cluster.Namespace), client.MatchingLabels(brokerTestLabels(cluster.Name, "1"))))
		require.Len(t, pods1.Items, 1)

		var mountedClaims []string
		for _, v := range pods1.Items[0].Spec.Volumes {
			if v.PersistentVolumeClaim != nil {
				mountedClaims = append(mountedClaims, v.PersistentVolumeClaim.ClaimName)
			}
		}
		require.ElementsMatch(t, []string{pvc1Main.Name, pvc1NoState.Name}, mountedClaims,
			"leaving broker Pod must mount non-terminating PVCs in log.dirs (including without VolumeState) and exclude drained/terminating PVCs")
	}

	t.Run("failed Pod of leaving broker keeps ConfigMap and mounts log.dirs PVCs", func(t *testing.T) {
		t.Parallel()
		runCase(t, true)
	})

	t.Run("missing Pod of leaving broker keeps ConfigMap and mounts log.dirs PVCs", func(t *testing.T) {
		t.Parallel()
		runCase(t, false)
	})

	t.Run("missing ConfigMap of leaving broker logs error, skips creation, and continues to recover spec broker", func(t *testing.T) {
		t.Parallel()
		cluster := newRecoveryTestCluster(0, 1)
		removedBroker := cluster.Spec.Brokers[1]
		backup, err := util.GzipAndBase64BrokerConfiguration(&removedBroker)
		require.NoError(t, err)
		cluster.Spec.Brokers = cluster.Spec.Brokers[:1]
		cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
			ConfigurationState:  v1beta1.ConfigInSync,
			ConfigurationBackup: backup,
			GracefulActionState: v1beta1.GracefulActionState{
				CruiseControlState: v1beta1.GracefulDownscaleRequired,
			},
			Version: "3.9.0",
			Image:   "kafka:3.9.0",
		}

		pvc0 := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0")
		pvc1 := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
		failedPod0 := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-0-failed",
				Namespace: cluster.Namespace,
				UID:       "uid-0-failed",
				Labels:    brokerTestLabels(cluster.Name, "0"),
			},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
			Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
		}
		setClusterControllerOwnerRef(failedPod0, cluster)

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, pvc0, pvc1, failedPod0).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
		require.NoError(t, err)
		provider := &kafkaclient.MockedProvider{}
		provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)

		var logLines []string
		r := New(c, c, cluster, provider)
		require.NoError(t, r.Reconcile(newRecordingLogger(0, &logLines)))

		require.True(t, apierrors.IsNotFound(c.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: "test-cluster-config-1"}, &corev1.ConfigMap{})),
			"missing ConfigMap must NOT be created for a leaving broker")
		var pods1 corev1.PodList
		require.NoError(t, c.List(ctx, &pods1, client.InNamespace(cluster.Namespace), client.MatchingLabels(brokerTestLabels(cluster.Name, "1"))))
		require.Empty(t, pods1.Items, "Pod must not be created for leaving broker without ConfigMap")
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(failedPod0), &corev1.Pod{})),
			"failed broker 0 in spec must still be recovered")
		require.True(t, func() bool {
			for _, line := range logLines {
				if strings.Contains(line, `"brokerId":1`) {
					return true
				}
			}
			return false
		}(), "expected error log naming broker ID 1, got %v", logLines)
	})
}

func TestLeavingBrokerWithPVCAndEmptyDirRestoresAndMountsBoth(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cluster := newRecoveryTestCluster(0, 1)
	cluster.Spec.Brokers[1].BrokerConfig.StorageConfigs = append(
		cluster.Spec.Brokers[1].BrokerConfig.StorageConfigs,
		v1beta1.StorageConfig{
			MountPath: "/kafka-logs-ephemeral",
			EmptyDir:  &corev1.EmptyDirVolumeSource{},
		},
	)
	removedBroker := cluster.Spec.Brokers[1]
	backup, err := util.GzipAndBase64BrokerConfiguration(&removedBroker)
	require.NoError(t, err)
	cluster.Spec.Brokers = cluster.Spec.Brokers[:1]
	cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
		ConfigurationState:  v1beta1.ConfigInSync,
		ConfigurationBackup: backup,
		GracefulActionState: v1beta1.GracefulActionState{
			CruiseControlState: v1beta1.GracefulDownscaleRequired,
		},
		Version: "3.9.0",
		Image:   "kafka:3.9.0",
	}

	pvc0 := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0")
	pvc1 := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
	cm1 := newTestBrokerConfigMap(cluster, "1", "broker.id=1\nlog.dirs=/kafka-logs-0/kafka,/kafka-logs-ephemeral/kafka\n")
	healthyPod0 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-0-running",
			Namespace: cluster.Namespace,
			UID:       "uid-0",
			Labels:    brokerTestLabels(cluster.Name, "0"),
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	setClusterControllerOwnerRef(healthyPod0, cluster)

	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
		WithStatusSubresource(cluster).
		WithObjects(cluster, pvc0, pvc1, cm1, healthyPod0).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
	require.NoError(t, err)
	provider := &kafkaclient.MockedProvider{}
	provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)

	r := New(c, c, cluster, provider)
	require.NoError(t, r.Reconcile(logr.Discard()))

	var pods1 corev1.PodList
	require.NoError(t, c.List(ctx, &pods1, client.InNamespace(cluster.Namespace), client.MatchingLabels(brokerTestLabels(cluster.Name, "1"))))
	require.Len(t, pods1.Items, 1, "leaving broker with PVC and emptyDir disks in log.dirs must be restored")

	pod1 := pods1.Items[0]
	volumesByName := make(map[string]corev1.Volume, len(pod1.Spec.Volumes))
	for _, v := range pod1.Spec.Volumes {
		volumesByName[v.Name] = v
	}
	var kafkaContainer *corev1.Container
	for i := range pod1.Spec.Containers {
		if pod1.Spec.Containers[i].Name == ContainerName {
			kafkaContainer = &pod1.Spec.Containers[i]
			break
		}
	}
	require.NotNil(t, kafkaContainer)

	var pvcMounted, emptyDirMounted bool
	for _, vm := range kafkaContainer.VolumeMounts {
		vol := volumesByName[vm.Name]
		if vm.MountPath == "/kafka-logs-0" && vol.PersistentVolumeClaim != nil && vol.PersistentVolumeClaim.ClaimName == pvc1.Name {
			pvcMounted = true
		}
		if vm.MountPath == "/kafka-logs-ephemeral" && vol.EmptyDir != nil {
			emptyDirMounted = true
		}
	}
	require.True(t, pvcMounted, "restored leaving broker Pod must mount its PVC disk")
	require.True(t, emptyDirMounted, "restored leaving broker Pod must mount its emptyDir disk")
}

func TestLeavingBrokerUnrestorableCasesAndAPIErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("configured disk not in log.dirs does not stop leaving broker restore", func(t *testing.T) {
		t.Parallel()
		cluster := newRecoveryTestCluster(0, 1)
		cluster.Spec.Brokers[1].BrokerConfig.StorageConfigs = append(
			cluster.Spec.Brokers[1].BrokerConfig.StorageConfigs,
			v1beta1.StorageConfig{
				MountPath: "/kafka-logs-unused",
				PvcSpec:   &corev1.PersistentVolumeClaimSpec{},
			},
		)
		removedBroker := cluster.Spec.Brokers[1]
		backup, err := util.GzipAndBase64BrokerConfiguration(&removedBroker)
		require.NoError(t, err)
		cluster.Spec.Brokers = cluster.Spec.Brokers[:1]
		cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
			ConfigurationState:  v1beta1.ConfigInSync,
			ConfigurationBackup: backup,
			GracefulActionState: v1beta1.GracefulActionState{
				CruiseControlState: v1beta1.GracefulDownscaleRequired,
			},
			Version: "3.9.0",
			Image:   "kafka:3.9.0",
		}

		pvc0 := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0")
		pvc0Unused := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-1", "0", "/kafka-logs-unused")
		// Broker 1 has only /kafka-logs-0 PVC; /kafka-logs-unused is in storageConfigs but NOT in log.dirs.
		pvc1 := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
		cm1 := newTestBrokerConfigMap(cluster, "1", "broker.id=1\nlog.dirs=/kafka-logs-0/kafka\n")
		healthyPod0 := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-0-running",
				Namespace: cluster.Namespace,
				UID:       "uid-0",
				Labels:    brokerTestLabels(cluster.Name, "0"),
			},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		}
		setClusterControllerOwnerRef(healthyPod0, cluster)

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, pvc0, pvc0Unused, pvc1, cm1, healthyPod0).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
		require.NoError(t, err)
		provider := &kafkaclient.MockedProvider{}
		provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)

		r := New(c, c, cluster, provider)
		require.NoError(t, r.Reconcile(logr.Discard()))

		var pods1 corev1.PodList
		require.NoError(t, c.List(ctx, &pods1, client.InNamespace(cluster.Namespace), client.MatchingLabels(brokerTestLabels(cluster.Name, "1"))))
		require.Len(t, pods1.Items, 1, "leaving broker must still be restored when configured disk is not in log.dirs")
		var mountedClaims []string
		for _, v := range pods1.Items[0].Spec.Volumes {
			if v.PersistentVolumeClaim != nil {
				mountedClaims = append(mountedClaims, v.PersistentVolumeClaim.ClaimName)
			}
		}
		require.Equal(t, []string{pvc1.Name}, mountedClaims)
	})

	skipRestoreCases := []struct {
		name           string
		configData     string
		twoDisks       bool
		includePVC1b   bool
		terminatingPVC bool
	}{
		{
			name:         "missing PVC for configured disk in log.dirs skips restore and recovers spec broker",
			configData:   "broker.id=1\nlog.dirs=/kafka-logs-0/kafka,/kafka-logs-1/kafka\n",
			twoDisks:     true,
			includePVC1b: false,
		},
		{
			name:           "terminating PVC for configured disk in log.dirs skips restore and recovers spec broker",
			configData:     "broker.id=1\nlog.dirs=/kafka-logs-0/kafka,/kafka-logs-1/kafka\n",
			twoDisks:       true,
			includePVC1b:   true,
			terminatingPVC: true,
		},
		{
			name:       "empty log.dirs skips restore and recovers spec broker",
			configData: "broker.id=1\nlog.dirs=\n",
		},
	}
	for _, tc := range skipRestoreCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cluster := newRecoveryTestCluster(0, 1)
			if tc.twoDisks {
				cluster.Spec.Brokers[1].BrokerConfig.StorageConfigs = append(
					cluster.Spec.Brokers[1].BrokerConfig.StorageConfigs,
					v1beta1.StorageConfig{
						MountPath: "/kafka-logs-1",
						PvcSpec:   &corev1.PersistentVolumeClaimSpec{},
					},
				)
			}
			removedBroker := cluster.Spec.Brokers[1]
			backup, err := util.GzipAndBase64BrokerConfiguration(&removedBroker)
			require.NoError(t, err)
			cluster.Spec.Brokers = cluster.Spec.Brokers[:1]
			cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
				ConfigurationState:  v1beta1.ConfigInSync,
				ConfigurationBackup: backup,
				GracefulActionState: v1beta1.GracefulActionState{
					CruiseControlState: v1beta1.GracefulDownscaleRequired,
				},
				Version: "3.9.0",
				Image:   "kafka:3.9.0",
			}

			pvc0 := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0")
			pvc1a := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
			cm1 := newTestBrokerConfigMap(cluster, "1", tc.configData)
			failedPod0 := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster-0-failed",
					Namespace: cluster.Namespace,
					UID:       "uid-0-failed",
					Labels:    brokerTestLabels(cluster.Name, "0"),
				},
				Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
				Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
			}
			setClusterControllerOwnerRef(failedPod0, cluster)

			objs := []client.Object{cluster, pvc0, pvc1a, cm1, failedPod0}
			var pvc1b *corev1.PersistentVolumeClaim
			if tc.includePVC1b {
				pvc1b = makeBoundTestPVC(t, cluster, "test-cluster-1-storage-1", "1", "/kafka-logs-1")
				if tc.terminatingPVC {
					pvc1b.Finalizers = []string{"kubernetes.io/pvc-protection"}
				}
				objs = append(objs, pvc1b)
			}

			c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
				WithStatusSubresource(cluster).
				WithObjects(objs...).Build()
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
			if tc.terminatingPVC {
				require.NoError(t, c.Delete(ctx, pvc1b))
			}

			kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
			require.NoError(t, err)
			provider := &kafkaclient.MockedProvider{}
			provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)

			var logLines []string
			r := New(c, c, cluster, provider)
			require.NoError(t, r.Reconcile(newRecordingLogger(0, &logLines)))

			var pods1 corev1.PodList
			require.NoError(t, c.List(ctx, &pods1, client.InNamespace(cluster.Namespace), client.MatchingLabels(brokerTestLabels(cluster.Name, "1"))))
			require.Empty(t, pods1.Items, "no Pod must be created for unrestorable leaving broker")
			require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(failedPod0), &corev1.Pod{})),
				"failed broker 0 in spec must still be recovered")
			require.True(t, func() bool {
				for _, line := range logLines {
					if strings.Contains(line, `"brokerId":1`) {
						return true
					}
				}
				return false
			}(), "expected error log naming broker ID 1, got %v", logLines)
		})
	}

	t.Run("API error while preparing leaving broker stops the loop for retry", func(t *testing.T) {
		t.Parallel()
		for _, failOn := range []string{"getConfigMap", "listPVCs"} {
			t.Run(failOn, func(t *testing.T) {
				t.Parallel()
				cluster := newRecoveryTestCluster(0, 1)
				removedBroker := cluster.Spec.Brokers[1]
				backup, err := util.GzipAndBase64BrokerConfiguration(&removedBroker)
				require.NoError(t, err)
				cluster.Spec.Brokers = cluster.Spec.Brokers[:1]
				cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
					ConfigurationState:  v1beta1.ConfigInSync,
					ConfigurationBackup: backup,
					GracefulActionState: v1beta1.GracefulActionState{
						CruiseControlState: v1beta1.GracefulDownscaleRequired,
					},
					Version: "3.9.0",
					Image:   "kafka:3.9.0",
				}

				pvc0 := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0")
				pvc1 := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
				cm1 := newTestBrokerConfigMap(cluster, "1", "broker.id=1\nlog.dirs=/kafka-logs-0/kafka\n")
				failedPod0 := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-cluster-0-failed",
						Namespace: cluster.Namespace,
						UID:       "uid-0-failed",
						Labels:    brokerTestLabels(cluster.Name, "0"),
					},
					Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
					Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
				}
				setClusterControllerOwnerRef(failedPod0, cluster)

				apiErr := errors.New("apiserver request timed out")
				c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
					WithStatusSubresource(cluster).
					WithObjects(cluster, pvc0, pvc1, cm1, failedPod0).
					WithInterceptorFuncs(interceptor.Funcs{
						Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							if failOn == "getConfigMap" {
								if _, ok := obj.(*corev1.ConfigMap); ok && key.Name == "test-cluster-config-1" {
									return apiErr
								}
							}
							return cl.Get(ctx, key, obj, opts...)
						},
						List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
							if failOn == "listPVCs" {
								if _, ok := list.(*corev1.PersistentVolumeClaimList); ok {
									lo := &client.ListOptions{}
									for _, opt := range opts {
										opt.ApplyToList(lo)
									}
									if lo.LabelSelector != nil && strings.Contains(lo.LabelSelector.String(), "brokerId=1") {
										return apiErr
									}
								}
							}
							return cl.List(ctx, list, opts...)
						},
					}).Build()
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

				kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
				require.NoError(t, err)
				provider := &kafkaclient.MockedProvider{}
				provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)

				r := New(c, c, cluster, provider)
				err = r.Reconcile(logr.Discard())
				require.ErrorIs(t, err, apiErr, "API error preparing leaving broker must stop the loop and be returned")
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(failedPod0), &corev1.Pod{}),
					"subsequent broker must not be processed after API error stops the loop")
			})
		}
	})
}

func newTestBrokerConfigMap(cluster *v1beta1.KafkaCluster, brokerID, brokerConfig string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf(brokerConfigTemplate+"-%s", cluster.Name, brokerID),
			Namespace: cluster.Namespace,
			Labels:    brokerTestLabels(cluster.Name, brokerID),
		},
		Data: map[string]string{kafkautils.ConfigPropertyName: brokerConfig},
	}
}

func TestLeavingBrokerWithRemovedConfigGroupDoesNotBlockRecovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cluster := newRecoveryTestCluster(0)
	removedBroker := v1beta1.Broker{
		Id:                1,
		BrokerConfigGroup: "removed-group",
	}
	backup, err := util.GzipAndBase64BrokerConfiguration(&removedBroker)
	require.NoError(t, err)
	cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
		ConfigurationState:  v1beta1.ConfigInSync,
		ConfigurationBackup: backup,
		GracefulActionState: v1beta1.GracefulActionState{
			CruiseControlState: v1beta1.GracefulDownscaleRequired,
		},
		Version: "3.9.0",
		Image:   "kafka:3.9.0",
	}

	pvc0 := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0")
	pvc1 := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
	cm1 := newTestBrokerConfigMap(cluster, "1", "log.dirs=/kafka-logs-0/kafka\n")
	failedPod0 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-0-failed",
			Namespace: cluster.Namespace,
			UID:       "uid-0-failed",
			Labels:    brokerTestLabels(cluster.Name, "0"),
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
		Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
	}
	setClusterControllerOwnerRef(failedPod0, cluster)

	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
		WithStatusSubresource(cluster).
		WithObjects(cluster, pvc0, pvc1, cm1, failedPod0).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
	require.NoError(t, err)
	provider := &kafkaclient.MockedProvider{}
	provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)

	var logLines []string
	r := New(c, c, cluster, provider)
	require.NoError(t, r.Reconcile(newRecordingLogger(0, &logLines)))

	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(failedPod0), &corev1.Pod{})),
		"failed broker 0 in spec must be recovered even when leaving broker 1 references a removed brokerConfigGroup")
	require.True(t, func() bool {
		for _, line := range logLines {
			if strings.Contains(line, `"brokerId":1`) && strings.Contains(line, "removed-group") {
				return true
			}
		}
		return false
	}(), "expected error log naming broker ID 1 and group removed-group, got %v", logLines)
}

func TestReconcileKafkaPodDeleteCleansPodlessDrainedBroker(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cluster := newRecoveryTestCluster(0)
	cluster.Spec.HeadlessServiceEnabled = false
	cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
		GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleSucceeded},
	}
	cluster.Status.BrokersState["2"] = v1beta1.BrokerState{
		GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleSucceeded},
	}

	cm1 := newTestBrokerConfigMap(cluster, "1", "")
	svc1 := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-1", Namespace: cluster.Namespace, Labels: brokerTestLabels(cluster.Name, "1")}}
	pvc1 := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
	setClusterControllerOwnerRef(pvc1, cluster)

	cm2 := newTestBrokerConfigMap(cluster, "2", "")
	svc2 := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-2", Namespace: cluster.Namespace, Labels: brokerTestLabels(cluster.Name, "2")}}
	pvc2 := makeBoundTestPVC(t, cluster, "test-cluster-2-storage-0", "2", "/kafka-logs-0")
	setClusterControllerOwnerRef(pvc2, cluster)

	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
		WithStatusSubresource(cluster).
		WithObjects(cluster, cm1, svc1, pvc1, cm2, svc2, pvc2).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	// Broker 2 holds data and Cruise Control does not list it, so it stays and is not drained.
	r := New(c, c, cluster, &dataKafka{assignments: kafkaclient.ReplicaAssignments{Live: []int32{0}, Assigned: map[int32]bool{2: true}}})
	scaler := controllerMocks.NewMockCruiseControlScaler(gomock.NewController(t))
	scaler.EXPECT().BrokersWithState(gomock.Any(), gomock.Any()).Return([]string{"0"}, nil).AnyTimes()
	r.CruiseControlScalerFactory = func(context.Context, *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
		return scaler, nil
	}

	require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))

	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(cm1), &corev1.ConfigMap{})))
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(svc1), &corev1.Service{})))
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pvc1), &corev1.PersistentVolumeClaim{})))

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cm2), &corev1.ConfigMap{}), "podless GracefulUpscaleSucceeded broker resources must stay untouched")
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(svc2), &corev1.Service{}))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pvc2), &corev1.PersistentVolumeClaim{}))

	var latest v1beta1.KafkaCluster
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
	require.NotContains(t, latest.Status.BrokersState, "1")
	require.Contains(t, latest.Status.BrokersState, "2")

	t.Run("in-spec broker in GracefulDownscaleSucceeded without Pod keeps its resources and status", func(t *testing.T) {
		t.Parallel()
		cluster := newRecoveryTestCluster(0, 1)
		cluster.Spec.HeadlessServiceEnabled = false
		cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
			GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleSucceeded},
		}

		cm1 := newTestBrokerConfigMap(cluster, "1", "")
		svc1 := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-1", Namespace: cluster.Namespace, Labels: brokerTestLabels(cluster.Name, "1")}}
		pvc1 := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
		setClusterControllerOwnerRef(pvc1, cluster)

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, cm1, svc1, pvc1).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		r := New(c, c, cluster, kafkaclient.NewMockProvider())
		require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))

		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cm1), &corev1.ConfigMap{}), "in-spec broker ConfigMap must be kept")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(svc1), &corev1.Service{}), "in-spec broker Service must be kept")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pvc1), &corev1.PersistentVolumeClaim{}), "in-spec broker PVC must be kept")

		var latest v1beta1.KafkaCluster
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
		require.Contains(t, latest.Status.BrokersState, "1", "in-spec broker status must be kept")
	})

	t.Run("drained broker outside spec with terminating Pod keeps resources until Pod is gone", func(t *testing.T) {
		t.Parallel()
		cluster := newRecoveryTestCluster(0)
		cluster.Spec.HeadlessServiceEnabled = false
		cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
			GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleSucceeded},
		}

		cm1 := newTestBrokerConfigMap(cluster, "1", "")
		svc1 := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-1", Namespace: cluster.Namespace, Labels: brokerTestLabels(cluster.Name, "1")}}
		pvc1 := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
		setClusterControllerOwnerRef(pvc1, cluster)
		pod1 := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "test-cluster-1-terminating",
				Namespace:  cluster.Namespace,
				UID:        "uid-1-terminating",
				Labels:     brokerTestLabels(cluster.Name, "1"),
				Finalizers: []string{"test.koperator.io/hold"},
			},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
		setClusterControllerOwnerRef(pod1, cluster)

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, cm1, svc1, pvc1, pod1).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		require.NoError(t, c.Delete(ctx, pod1))

		r := New(c, c, cluster, kafkaclient.NewMockProvider())
		require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))

		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cm1), &corev1.ConfigMap{}), "ConfigMap must be kept while drained broker Pod is terminating")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(svc1), &corev1.Service{}), "Service must be kept while drained broker Pod is terminating")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pvc1), &corev1.PersistentVolumeClaim{}), "PVC must be kept while drained broker Pod is terminating")
		var latest v1beta1.KafkaCluster
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
		require.Contains(t, latest.Status.BrokersState, "1", "status must be kept while drained broker Pod is terminating")

		// Once the terminating Pod finishes disappearing, the next pass cleans all remaining resources and status.
		var terminatingPod corev1.Pod
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod1), &terminatingPod))
		terminatingPod.Finalizers = nil
		require.NoError(t, c.Update(ctx, &terminatingPod))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pod1), &corev1.Pod{})))

		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))

		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(cm1), &corev1.ConfigMap{})))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(svc1), &corev1.Service{})))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pvc1), &corev1.PersistentVolumeClaim{})))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
		require.NotContains(t, latest.Status.BrokersState, "1")
	})
}

// newLeavingBrokerClusterFixture creates a 2-broker cluster where broker 0 stays in spec and
// broker 1 has been removed with a ConfigurationBackup and GracefulDownscaleRequired state,
// along with a healthy Pod for broker 0 and bound PVCs for brokers 0 and 1.
func newLeavingBrokerClusterFixture(t *testing.T, configure func(*v1beta1.KafkaCluster)) (*v1beta1.KafkaCluster, v1beta1.Broker, *corev1.Pod, []client.Object) {
	t.Helper()
	cluster := newRecoveryTestCluster(0, 1)
	if configure != nil {
		configure(cluster)
	}
	removedBroker1 := cluster.Spec.Brokers[1]
	backup1, err := util.GzipAndBase64BrokerConfiguration(&removedBroker1)
	require.NoError(t, err)
	cluster.Spec.Brokers = cluster.Spec.Brokers[:1]
	cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
		ConfigurationState:  v1beta1.ConfigInSync,
		GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleRequired},
		ConfigurationBackup: backup1,
	}

	healthyPod0 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-0-healthy",
			Namespace: cluster.Namespace,
			UID:       "uid-0",
			Labels:    brokerTestLabels(cluster.Name, "0"),
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	setClusterControllerOwnerRef(healthyPod0, cluster)

	pvc0 := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0")
	pvc1 := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
	return cluster, removedBroker1, healthyPod0, []client.Object{cluster, pvc0, pvc1, healthyPod0}
}

// newLeavingBrokerReconciler builds a fake client and Reconciler with mocked Kafka and Cruise
// Control clients, and aligns healthyPod0 with broker 0's desired Pod spec so broker 0 needs no update.
func newLeavingBrokerReconciler(t *testing.T, cluster *v1beta1.KafkaCluster, healthyPod0 *corev1.Pod, objs ...client.Object) (*Reconciler, client.Client) {
	t.Helper()
	ctx := context.Background()

	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
		WithStatusSubresource(cluster).
		WithObjects(objs...).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	ctrl := gomock.NewController(t)
	ccScaler := controllerMocks.NewMockCruiseControlScaler(ctrl)
	ccScaler.EXPECT().BrokersWithState(gomock.Any(), gomock.Any()).Return([]string{"0", "1"}, nil).AnyTimes()
	kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
	require.NoError(t, err)
	provider := &kafkaclient.MockedProvider{}
	provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)

	r := New(c, c, cluster, provider)
	r.CruiseControlScalerFactory = controllerMocks.NewMockScaleFactory(ccScaler)

	brokerConfig0, err := cluster.Spec.Brokers[0].GetBrokerConfig(cluster.Spec)
	require.NoError(t, err)
	desired0, err := r.desiredPodForBroker(ctx, cluster.Spec.Brokers[0], brokerConfig0, nil, -1, cluster.Spec.HeadlessServiceEnabled, false, logr.Discard())
	require.NoError(t, err)
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(desired0))
	healthyPod0.Spec = desired0.Spec
	healthyPod0.Labels = desired0.Labels
	healthyPod0.Annotations = desired0.Annotations
	require.NoError(t, c.Update(ctx, healthyPod0))

	return r, c
}

func TestCruiseControlOutageMarksTerminatingPodAndRestoresNextPass(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Broker 0 is in spec; brokers 1 and 2 were removed from spec while still GracefulUpscaleSucceeded.
	cluster, removedBroker1, _, baseObjs := newLeavingBrokerClusterFixture(t, nil)
	st1 := cluster.Status.BrokersState["1"]
	st1.GracefulActionState.CruiseControlState = v1beta1.GracefulUpscaleSucceeded
	cluster.Status.BrokersState["1"] = st1

	removedBroker2 := removedBroker1
	removedBroker2.Id = 2
	backup2, err := util.GzipAndBase64BrokerConfiguration(&removedBroker2)
	require.NoError(t, err)
	cluster.Status.BrokersState["2"] = v1beta1.BrokerState{
		ConfigurationState:  v1beta1.ConfigInSync,
		GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleSucceeded},
		ConfigurationBackup: backup2,
	}

	// Broker 1 pod is terminating while still reporting Phase=Running.
	terminatingPod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster-1-terminating",
			Namespace:  cluster.Namespace,
			UID:        "uid-1-terminating",
			Labels:     brokerTestLabels(cluster.Name, "1"),
			Finalizers: []string{"test.koperator.io/hold"},
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	setClusterControllerOwnerRef(terminatingPod1, cluster)

	// Broker 2 pod is running and NOT terminating; during an outage it must wait.
	runningPod2 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-2-running",
			Namespace: cluster.Namespace,
			UID:       "uid-2",
			Labels:    brokerTestLabels(cluster.Name, "2"),
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	setClusterControllerOwnerRef(runningPod2, cluster)

	cm1 := newTestBrokerConfigMap(cluster, "1", "broker.id=1\nlog.dirs=/kafka-logs-0/kafka\n")
	pvc2 := makeBoundTestPVC(t, cluster, "test-cluster-2-storage-0", "2", "/kafka-logs-0")

	baseObjs = append(baseObjs, cm1, pvc2, terminatingPod1, runningPod2)
	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
		WithStatusSubresource(cluster).
		WithObjects(baseObjs...).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.NoError(t, c.Delete(ctx, terminatingPod1))

	r := New(c, c, cluster, kafkaclient.NewMockProvider())
	r.CruiseControlScalerFactory = func(context.Context, *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
		return nil, errors.New("cruise control unreachable")
	}

	// Pass 1: outage + terminating pod -> broker 1 must be marked GracefulDownscaleRequired; running broker 2 waits.
	err = r.Reconcile(logr.Discard())
	require.ErrorAs(t, err, &errorfactory.CruiseControlNotReady{})

	var latest v1beta1.KafkaCluster
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
	require.Equal(t, v1beta1.GracefulDownscaleRequired, latest.Status.BrokersState["1"].GracefulActionState.CruiseControlState,
		"terminating pod of removed broker in GracefulUpscaleSucceeded must be marked GracefulDownscaleRequired during CC outage")
	require.Equal(t, v1beta1.GracefulUpscaleSucceeded, latest.Status.BrokersState["2"].GracefulActionState.CruiseControlState,
		"running non-terminating pod must wait during CC outage")

	// Terminating pod finishes disappearing.
	var storedPod1 corev1.Pod
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(terminatingPod1), &storedPod1))
	storedPod1.Finalizers = nil
	require.NoError(t, c.Update(ctx, &storedPod1))
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(terminatingPod1), &corev1.Pod{})))

	// Pass 2: next pass restores broker 1 even while CC is still unreachable.
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	err = r.Reconcile(logr.Discard())
	require.ErrorAs(t, err, &errorfactory.CruiseControlNotReady{})

	var broker1Pods corev1.PodList
	require.NoError(t, c.List(ctx, &broker1Pods, client.InNamespace(cluster.Namespace),
		client.MatchingLabels(brokerTestLabels(cluster.Name, "1"))))
	require.Len(t, broker1Pods.Items, 1, "leaving broker 1 must be restored on the next pass after terminating pod disappears")
}

func TestLeavingBrokerPendingPodRecoveredOnImageChangeAndTaint(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runCase := func(t *testing.T, taintCase bool) {
		cluster, removedBroker1, healthyPod0, baseObjs := newLeavingBrokerClusterFixture(t, func(cluster *v1beta1.KafkaCluster) {
			cluster.Spec.BrokerConfigGroups = map[string]v1beta1.BrokerConfig{
				"group-1": {
					Image: "kafka:3.9.0",
					StorageConfigs: []v1beta1.StorageConfig{
						{MountPath: "/kafka-logs-0"},
					},
				},
			}
			cluster.Spec.Brokers[1] = v1beta1.Broker{Id: 1, BrokerConfigGroup: "group-1"}
			if taintCase {
				cluster.Spec.TaintedBrokersSelector = &metav1.LabelSelector{
					MatchLabels: map[string]string{"taint": "true"},
				}
			}
		})

		cm1 := newTestBrokerConfigMap(cluster, "1", "broker.id=1\nlog.dirs=/kafka-logs-0/kafka\n")
		r, c := newLeavingBrokerReconciler(t, cluster, healthyPod0, append(baseObjs, cm1)...)

		// Build a Pending pod for leaving broker 1 from its initial desired spec.
		prepared1, err := r.prepareLeavingBrokerPod(ctx, removedBroker1, logr.Discard())
		require.NoError(t, err)
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(prepared1.pod))
		pendingPod1 := prepared1.pod.DeepCopy()
		pendingPod1.Name = "test-cluster-1-pending"
		pendingPod1.UID = "uid-1-pending"
		pendingPod1.Status = corev1.PodStatus{Phase: corev1.PodPending}
		setClusterControllerOwnerRef(pendingPod1, cluster)
		if taintCase {
			pendingPod1.Labels["taint"] = "true"
		}
		require.NoError(t, c.Create(ctx, pendingPod1))

		if !taintCase {
			// Fix the image in brokerConfigGroup so desiredPod differs from pendingPod1's last-applied spec.
			grp := cluster.Spec.BrokerConfigGroups["group-1"]
			grp.Image = "kafka:3.9.1"
			cluster.Spec.BrokerConfigGroups["group-1"] = grp
			require.NoError(t, c.Update(ctx, cluster))
		}

		require.NoError(t, r.Reconcile(logr.Discard()))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pendingPod1), &corev1.Pod{})),
			"stuck Pending pod of leaving broker must be deleted when recoverable")
	}

	t.Run("changed image in brokerConfigGroup", func(t *testing.T) {
		t.Parallel()
		runCase(t, false)
	})

	t.Run("tainted pending pod", func(t *testing.T) {
		t.Parallel()
		runCase(t, true)
	})
}

func TestServiceTopologyChangeDefersWhenLeavingBrokerPodIsMissing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runCase := func(t *testing.T, headlessEnabled, includeConfigMap bool) {
		cluster, _, healthyPod0, baseObjs := newLeavingBrokerClusterFixture(t, func(cluster *v1beta1.KafkaCluster) {
			cluster.Spec.HeadlessServiceEnabled = headlessEnabled
		})

		// Old service from the previous addressing scheme that must NOT be deleted while leaving broker 1 exists.
		oldSvc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-1", cluster.Name),
				Namespace: cluster.Namespace,
				Labels:    brokerTestLabels(cluster.Name, "1"),
			},
		}
		if !headlessEnabled {
			oldSvc = &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("%s-headless", cluster.Name),
					Namespace: cluster.Namespace,
					Labels:    map[string]string{v1beta1.AppLabelKey: "kafka", v1beta1.KafkaCRLabelKey: cluster.Name},
				},
			}
		}

		baseObjs = append(baseObjs, oldSvc)
		if includeConfigMap {
			baseObjs = append(baseObjs, newTestBrokerConfigMap(cluster, "1", "broker.id=1\nlog.dirs=/kafka-logs-0/kafka\n"))
		}

		r, c := newLeavingBrokerReconciler(t, cluster, healthyPod0, baseObjs...)
		require.NoError(t, r.Reconcile(logr.Discard()))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(oldSvc), &corev1.Service{}),
			"service from previous topology must not be deleted while leaving broker with missing pod is returned by reorderBrokers")
	}

	t.Run("per-broker to headless with recreated leaving pod", func(t *testing.T) {
		t.Parallel()
		runCase(t, true, true)
	})
	t.Run("per-broker to headless with skipped leaving broker", func(t *testing.T) {
		t.Parallel()
		runCase(t, true, false)
	})
	t.Run("headless to per-broker with recreated leaving pod", func(t *testing.T) {
		t.Parallel()
		runCase(t, false, true)
	})
	t.Run("headless to per-broker with skipped leaving broker", func(t *testing.T) {
		t.Parallel()
		runCase(t, false, false)
	})
}

func TestLeavingBrokerPodRecreationPreservesExternalListenerConfigNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cluster, removedBroker1, _, baseObjs := newLeavingBrokerClusterFixture(t, func(cluster *v1beta1.KafkaCluster) {
		cluster.Spec.ListenersConfig.ExternalListeners = []v1beta1.ExternalListenerConfig{
			{
				CommonListenerSpec: v1beta1.CommonListenerSpec{
					Name:          "external",
					ContainerPort: 9094,
				},
				ExternalStartingPort: 19090,
				Config: &v1beta1.Config{
					DefaultIngressConfig: "new-ingress",
					IngressConfig: map[string]v1beta1.IngressConfig{
						"old-ingress": {},
						"new-ingress": {},
					},
				},
			},
		}
	})
	st1 := cluster.Status.BrokersState["1"]
	st1.ExternalListenerConfigNames = v1beta1.ExternalListenerConfigNames{"old-ingress"}
	cluster.Status.BrokersState["1"] = st1

	cm1 := newTestBrokerConfigMap(cluster, "1", "broker.id=1\nlog.dirs=/kafka-logs-0/kafka\n")
	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
		WithStatusSubresource(cluster).
		WithObjects(append(baseObjs, cm1)...).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	r := New(c, c, cluster, kafkaclient.NewMockProvider())
	prepared1, err := r.prepareLeavingBrokerPod(ctx, removedBroker1, logr.Discard())
	require.NoError(t, err)
	require.NoError(t, r.reconcileKafkaPod(logr.Discard(), prepared1.pod, prepared1.brokerConfig, false))

	var latest v1beta1.KafkaCluster
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &latest))
	require.Equal(t, v1beta1.ExternalListenerConfigNames{"old-ingress"}, latest.Status.BrokersState["1"].ExternalListenerConfigNames,
		"recreating pod of leaving broker must preserve ExternalListenerConfigNames in status")
}

func TestDeleteBrokerPodPVCsListsFromDirectClient(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cluster := newRecoveryTestCluster(0)
	pvc1 := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
	setClusterControllerOwnerRef(pvc1, cluster)

	scheme := newKafkaTestScheme(t)
	directClient := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(cluster, pvc1).Build()
	// Stale cache does not contain pvc1 yet, but Delete calls go to the API server (directClient).
	cachedClient := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(cluster).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				return directClient.Delete(ctx, obj, opts...)
			},
		}).Build()

	r := New(cachedClient, directClient, cluster, kafkaclient.NewMockProvider())
	require.NoError(t, r.deleteBrokerPodPVCs(ctx, "1", logr.Discard()))

	require.True(t, apierrors.IsNotFound(directClient.Get(ctx, client.ObjectKeyFromObject(pvc1), &corev1.PersistentVolumeClaim{})),
		"deleteBrokerPodPVCs must list from DirectClient so newly created PVCs missing from cache are still deleted")
}

func TestLeavingBrokerCreatesMissingPerBrokerServiceWithoutUpdatingExisting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	setupCluster := func(t *testing.T, headless bool, existingSvc *corev1.Service) (*Reconciler, client.Client, *v1beta1.KafkaCluster) {
		t.Helper()
		cluster, _, healthyPod0, baseObjs := newLeavingBrokerClusterFixture(t, func(cluster *v1beta1.KafkaCluster) {
			cluster.Spec.HeadlessServiceEnabled = headless
		})
		baseObjs = append(baseObjs, newTestBrokerConfigMap(cluster, "1", "broker.id=1\nlog.dirs=/kafka-logs-0/kafka\n"))
		if existingSvc != nil {
			baseObjs = append(baseObjs, existingSvc)
		}
		r, c := newLeavingBrokerReconciler(t, cluster, healthyPod0, baseObjs...)
		return r, c, cluster
	}

	t.Run("creates missing per-broker service in non-headless mode", func(t *testing.T) {
		t.Parallel()
		r, c, cluster := setupCluster(t, false, nil)
		require.NoError(t, r.Reconcile(logr.Discard()))

		var svc corev1.Service
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "test-cluster-1", Namespace: cluster.Namespace}, &svc),
			"missing per-broker service for leaving broker must be created in non-headless mode")
	})

	t.Run("never updates existing per-broker service of leaving broker", func(t *testing.T) {
		t.Parallel()
		existingSvc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test-cluster-1",
				Namespace:   "kafka",
				Annotations: map[string]string{"custom/keep": "yes"},
			},
			Spec: corev1.ServiceSpec{
				Ports: []corev1.ServicePort{{Name: "custom", Port: 9999}},
			},
		}
		r, c, cluster := setupCluster(t, false, existingSvc)
		require.NoError(t, r.Reconcile(logr.Discard()))

		var svc corev1.Service
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "test-cluster-1", Namespace: cluster.Namespace}, &svc))
		require.Equal(t, "yes", svc.Annotations["custom/keep"], "existing per-broker service must not be updated")
		require.Len(t, svc.Spec.Ports, 1)
		require.Equal(t, int32(9999), svc.Spec.Ports[0].Port)
	})

	t.Run("does not create per-broker service in headless mode", func(t *testing.T) {
		t.Parallel()
		r, c, cluster := setupCluster(t, true, nil)
		require.NoError(t, r.Reconcile(logr.Discard()))

		err := c.Get(ctx, types.NamespacedName{Name: "test-cluster-1", Namespace: cluster.Namespace}, &corev1.Service{})
		require.True(t, apierrors.IsNotFound(err), "per-broker service must not be created in headless mode")
	})
}

func TestLeavingBrokerKeepsConfigMapAddressingModeAcrossTopologyChange(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const (
		headlessAdvertisedListeners           = "INTERNAL://test-cluster-1.test-cluster-headless.kafka.svc.cluster.local:29092"
		controllerHeadlessAdvertisedListeners = "CONTROLLER://test-cluster-1.test-cluster-controller-headless.kafka.svc.cluster.local:29093"
		perBrokerAdvertisedListeners          = "INTERNAL://test-cluster-1.kafka.svc.cluster.local:29092"
	)

	findBroker1Pod := func(t *testing.T, c client.Client, namespace string) *corev1.Pod {
		t.Helper()
		var pods corev1.PodList
		require.NoError(t, c.List(ctx, &pods, client.InNamespace(namespace), client.MatchingLabels{v1beta1.BrokerIdLabelKey: "1"}))
		require.Len(t, pods.Items, 1, "expected exactly one pod for leaving broker 1")
		return &pods.Items[0]
	}

	t.Run("headless to per-broker restores headless pod without per-broker service", func(t *testing.T) {
		t.Parallel()
		cluster, _, healthyPod0, baseObjs := newLeavingBrokerClusterFixture(t, func(cluster *v1beta1.KafkaCluster) {
			cluster.Spec.HeadlessServiceEnabled = false
		})
		cm1 := newTestBrokerConfigMap(cluster, "1", "broker.id=1\nadvertised.listeners="+headlessAdvertisedListeners+"\nlog.dirs=/kafka-logs-0/kafka\n")
		r, c := newLeavingBrokerReconciler(t, cluster, healthyPod0, append(baseObjs, cm1)...)

		require.NoError(t, r.Reconcile(logr.Discard()))

		pod1 := findBroker1Pod(t, c, cluster.Namespace)
		require.Equal(t, "test-cluster-1", pod1.Spec.Hostname)
		require.Equal(t, "test-cluster-headless", pod1.Spec.Subdomain)

		err := c.Get(ctx, types.NamespacedName{Name: "test-cluster-1", Namespace: cluster.Namespace}, &corev1.Service{})
		require.True(t, apierrors.IsNotFound(err), "per-broker service must not be created when retained ConfigMap advertises headless address")
	})

	t.Run("controller-headless to per-broker restores controller-headless pod without per-broker service", func(t *testing.T) {
		t.Parallel()
		cluster, _, healthyPod0, baseObjs := newLeavingBrokerClusterFixture(t, func(cluster *v1beta1.KafkaCluster) {
			cluster.Spec.KRaftMode = true
			cluster.Spec.HeadlessServiceEnabled = false
			cluster.Spec.Brokers[1].BrokerConfig.Roles = []string{"broker", "controller"}
		})
		cm1 := newTestBrokerConfigMap(cluster, "1", "node.id=1\nadvertised.listeners="+controllerHeadlessAdvertisedListeners+"\nlog.dirs=/kafka-logs-0/kafka\n")
		r, c := newLeavingBrokerReconciler(t, cluster, healthyPod0, append(baseObjs, cm1)...)

		require.NoError(t, r.Reconcile(logr.Discard()))

		pod1 := findBroker1Pod(t, c, cluster.Namespace)
		require.Equal(t, "test-cluster-1", pod1.Spec.Hostname)
		require.Equal(t, "test-cluster-controller-headless", pod1.Spec.Subdomain)

		err := c.Get(ctx, types.NamespacedName{Name: "test-cluster-1", Namespace: cluster.Namespace}, &corev1.Service{})
		require.True(t, apierrors.IsNotFound(err), "per-broker service must not be created when retained ConfigMap advertises controller-headless address")
	})

	t.Run("per-broker to headless restores non-headless pod and creates missing per-broker service", func(t *testing.T) {
		t.Parallel()
		cluster, _, healthyPod0, baseObjs := newLeavingBrokerClusterFixture(t, func(cluster *v1beta1.KafkaCluster) {
			cluster.Spec.HeadlessServiceEnabled = true
		})
		cm1 := newTestBrokerConfigMap(cluster, "1", "broker.id=1\nadvertised.listeners="+perBrokerAdvertisedListeners+"\nlog.dirs=/kafka-logs-0/kafka\n")
		r, c := newLeavingBrokerReconciler(t, cluster, healthyPod0, append(baseObjs, cm1)...)

		require.NoError(t, r.Reconcile(logr.Discard()))

		pod1 := findBroker1Pod(t, c, cluster.Namespace)
		require.Empty(t, pod1.Spec.Hostname)
		require.Empty(t, pod1.Spec.Subdomain)

		var svc corev1.Service
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "test-cluster-1", Namespace: cluster.Namespace}, &svc),
			"missing per-broker service must be created when retained ConfigMap advertises per-broker service address")
	})

	t.Run("running leaving pod of old mode does not count as changed", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name                string
			oldHeadless         bool
			advertisedListeners string
		}{
			{
				name:                "headless to per-broker",
				oldHeadless:         true,
				advertisedListeners: headlessAdvertisedListeners,
			},
			{
				name:                "per-broker to headless",
				oldHeadless:         false,
				advertisedListeners: perBrokerAdvertisedListeners,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				cluster, removedBroker1, healthyPod0, baseObjs := newLeavingBrokerClusterFixture(t, func(cluster *v1beta1.KafkaCluster) {
					cluster.Spec.HeadlessServiceEnabled = tc.oldHeadless
				})
				cm1 := newTestBrokerConfigMap(cluster, "1", "broker.id=1\nadvertised.listeners="+tc.advertisedListeners+"\nlog.dirs=/kafka-logs-0/kafka\n")
				r, c := newLeavingBrokerReconciler(t, cluster, healthyPod0, append(baseObjs, cm1)...)

				oldPrepared, err := r.prepareLeavingBrokerPod(ctx, removedBroker1, logr.Discard())
				require.NoError(t, err)
				require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(oldPrepared.pod))
				runningPod1 := oldPrepared.pod.DeepCopy()
				runningPod1.Name = "test-cluster-1-running"
				runningPod1.UID = "uid-1-running"
				runningPod1.Status = corev1.PodStatus{Phase: corev1.PodRunning}
				setClusterControllerOwnerRef(runningPod1, cluster)
				require.NoError(t, c.Create(ctx, runningPod1))

				cluster.Spec.HeadlessServiceEnabled = !tc.oldHeadless
				require.NoError(t, c.Update(ctx, cluster))

				newPrepared, err := r.prepareLeavingBrokerPod(ctx, removedBroker1, logr.Discard())
				require.NoError(t, err)
				changed, patchBytes, err := podSpecIntentChanged(runningPod1, newPrepared.pod)
				require.NoError(t, err)
				require.False(t, changed, "running leaving pod of old addressing mode must not count as changed, patch: %s", string(patchBytes))
				decision := r.classifyBrokerPodUpdate(logr.Discard(), newPrepared.pod, runningPod1, false)
				require.Equal(t, brokerPodActionNone, decision.action)
			})
		}
	})
}

func TestLeavingBrokerScheduledPendingPodWaitsGraceThenReplaces(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cluster, removedBroker1, healthyPod0, baseObjs := newLeavingBrokerClusterFixture(t, func(cluster *v1beta1.KafkaCluster) {
		cluster.Spec.BrokerConfigGroups = map[string]v1beta1.BrokerConfig{
			"group-1": {
				Image: "kafka:3.9.0",
				StorageConfigs: []v1beta1.StorageConfig{
					{MountPath: "/kafka-logs-0"},
				},
			},
		}
		cluster.Spec.Brokers[1] = v1beta1.Broker{Id: 1, BrokerConfigGroup: "group-1"}
	})

	cm1 := newTestBrokerConfigMap(cluster, "1", "broker.id=1\nlog.dirs=/kafka-logs-0/kafka\n")
	r, c := newLeavingBrokerReconciler(t, cluster, healthyPod0, append(baseObjs, cm1)...)

	scheduledAt := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	prepared1, err := r.prepareLeavingBrokerPod(ctx, removedBroker1, logr.Discard())
	require.NoError(t, err)
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(prepared1.pod))
	pendingPod1 := prepared1.pod.DeepCopy()
	pendingPod1.Name = "test-cluster-1-pending"
	pendingPod1.UID = "uid-1-pending"
	pendingPod1.Spec.NodeName = "node-1"
	pendingPod1.Status = corev1.PodStatus{
		Phase: corev1.PodPending,
		Conditions: []corev1.PodCondition{{
			Type:               corev1.PodScheduled,
			Status:             corev1.ConditionTrue,
			LastTransitionTime: metav1.NewTime(scheduledAt),
		}},
		ContainerStatuses: []corev1.ContainerStatus{{
			Name:  ContainerName,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}},
		}},
	}
	setClusterControllerOwnerRef(pendingPod1, cluster)
	require.NoError(t, c.Create(ctx, pendingPod1))

	grp := cluster.Spec.BrokerConfigGroups["group-1"]
	grp.Image = "kafka:3.9.1"
	cluster.Spec.BrokerConfigGroups["group-1"] = grp
	require.NoError(t, c.Update(ctx, cluster))

	// Within the startup grace window, reconcile must return a delayed requeue and keep the pod.
	r.now = func() time.Time { return scheduledAt.Add(20 * time.Second) }
	err = r.Reconcile(logr.Discard())
	var backoffErr errorfactory.BrokerRecoveryBackoff
	require.ErrorAs(t, err, &backoffErr, "leaving broker pending pod in grace must trigger delayed requeue")
	require.Equal(t, scheduledPendingPodGracePeriod-20*time.Second, backoffErr.RequeueAfter)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pendingPod1), &corev1.Pod{}),
		"leaving broker pending pod must not be deleted before grace expires")

	// Once grace expires, reconcile deletes the stuck Pending pod and the next reconcile creates its replacement.
	r.now = func() time.Time { return scheduledAt.Add(scheduledPendingPodGracePeriod) }
	require.NoError(t, r.Reconcile(logr.Discard()))
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pendingPod1), &corev1.Pod{})),
		"leaving broker pending pod must be deleted once startup grace expires")

	require.NoError(t, r.Reconcile(logr.Discard()))
	var pods corev1.PodList
	require.NoError(t, c.List(ctx, &pods, client.InNamespace(cluster.Namespace), client.MatchingLabels{v1beta1.BrokerIdLabelKey: "1"}))
	require.Len(t, pods.Items, 1, "leaving broker replacement pod must be created after deletion")
	require.Equal(t, "kafka:3.9.1", pods.Items[0].Spec.Containers[0].Image)
}

func TestLeavingBrokerPendingPodPrepassAndRestoreHandling(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("transient API error returns reconcile error and does not delete pending pod", func(t *testing.T) {
		t.Parallel()
		for _, failOn := range []string{"getConfigMap", "listPVCs"} {
			t.Run(failOn, func(t *testing.T) {
				t.Parallel()
				cluster, removedBroker1, healthyPod0, baseObjs := newLeavingBrokerClusterFixture(t, func(cluster *v1beta1.KafkaCluster) {
					cluster.Spec.BrokerConfigGroups = map[string]v1beta1.BrokerConfig{
						"group-1": {
							Image: "kafka:3.9.0",
							StorageConfigs: []v1beta1.StorageConfig{
								{MountPath: "/kafka-logs-0"},
							},
						},
					}
					cluster.Spec.Brokers[1] = v1beta1.Broker{Id: 1, BrokerConfigGroup: "group-1"}
				})
				cm1 := newTestBrokerConfigMap(cluster, "1", "broker.id=1\nlog.dirs=/kafka-logs-0/kafka\n")

				apiErr := errors.New("apiserver request timed out")
				failAPI := false
				objs := append(append([]client.Object{}, baseObjs...), cm1)
				c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
					WithStatusSubresource(cluster).
					WithObjects(objs...).
					WithInterceptorFuncs(interceptor.Funcs{
						Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							if failAPI && failOn == "getConfigMap" {
								if _, ok := obj.(*corev1.ConfigMap); ok && key.Name == "test-cluster-config-1" {
									return apiErr
								}
							}
							return cl.Get(ctx, key, obj, opts...)
						},
						List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
							if failAPI && failOn == "listPVCs" {
								if _, ok := list.(*corev1.PersistentVolumeClaimList); ok {
									lo := &client.ListOptions{}
									for _, opt := range opts {
										opt.ApplyToList(lo)
									}
									if lo.LabelSelector != nil && strings.Contains(lo.LabelSelector.String(), "brokerId=1") {
										return apiErr
									}
								}
							}
							return cl.List(ctx, list, opts...)
						},
					}).Build()
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

				kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
				require.NoError(t, err)
				provider := &kafkaclient.MockedProvider{}
				provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)

				r := New(c, c, cluster, provider)

				brokerConfig0, err := cluster.Spec.Brokers[0].GetBrokerConfig(cluster.Spec)
				require.NoError(t, err)
				desired0, err := r.desiredPodForBroker(ctx, cluster.Spec.Brokers[0], brokerConfig0, nil, -1, cluster.Spec.HeadlessServiceEnabled, false, logr.Discard())
				require.NoError(t, err)
				require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(desired0))
				healthyPod0.Spec = desired0.Spec
				healthyPod0.Labels = desired0.Labels
				healthyPod0.Annotations = desired0.Annotations
				require.NoError(t, c.Update(ctx, healthyPod0))

				prepared1, err := r.prepareLeavingBrokerPod(ctx, removedBroker1, logr.Discard())
				require.NoError(t, err)
				require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(prepared1.pod))
				pendingPod1 := prepared1.pod.DeepCopy()
				pendingPod1.Name = "test-cluster-1-pending"
				pendingPod1.UID = "uid-1-pending"
				pendingPod1.Status = corev1.PodStatus{Phase: corev1.PodPending}
				setClusterControllerOwnerRef(pendingPod1, cluster)
				require.NoError(t, c.Create(ctx, pendingPod1))

				grp := cluster.Spec.BrokerConfigGroups["group-1"]
				grp.Image = "kafka:3.9.1"
				cluster.Spec.BrokerConfigGroups["group-1"] = grp
				require.NoError(t, c.Update(ctx, cluster))

				failAPI = true
				err = r.Reconcile(logr.Discard())
				require.ErrorIs(t, err, apiErr, "transient API error preparing leaving Pending broker must return reconcile error")
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pendingPod1), &corev1.Pod{}),
					"leaving Pending pod must not be deleted on transient API error")
			})
		}
	})

	t.Run("leaving pending pod that needs no change is not deleted", func(t *testing.T) {
		t.Parallel()
		for _, configState := range []v1beta1.ConfigurationState{v1beta1.ConfigInSync, v1beta1.ConfigOutOfSync} {
			t.Run(string(configState), func(t *testing.T) {
				t.Parallel()
				cluster, removedBroker1, healthyPod0, baseObjs := newLeavingBrokerClusterFixture(t, nil)
				bs := cluster.Status.BrokersState["1"]
				bs.ConfigurationState = configState
				cluster.Status.BrokersState["1"] = bs

				cm1 := newTestBrokerConfigMap(cluster, "1", "broker.id=1\nlog.dirs=/kafka-logs-0/kafka\n")
				r, c := newLeavingBrokerReconciler(t, cluster, healthyPod0, append(baseObjs, cm1)...)

				prepared1, err := r.prepareLeavingBrokerPod(ctx, removedBroker1, logr.Discard())
				require.NoError(t, err)
				require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(prepared1.pod))
				pendingPod1 := prepared1.pod.DeepCopy()
				pendingPod1.Name = "test-cluster-1-pending"
				pendingPod1.UID = "uid-1-pending"
				pendingPod1.Status = corev1.PodStatus{Phase: corev1.PodPending}
				setClusterControllerOwnerRef(pendingPod1, cluster)
				require.NoError(t, c.Create(ctx, pendingPod1))

				require.NoError(t, r.Reconcile(logr.Discard()))
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pendingPod1), &corev1.Pod{}),
					"leaving Pending pod that needs no change must not be deleted")

				var updated v1beta1.KafkaCluster
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &updated))
				require.Equal(t, v1beta1.KafkaClusterRunning, updated.Status.State,
					"leaving Pending pod that needs no change must not trigger rolling upgrade")
			})
		}
	})

	t.Run("unrestorable leaving pending pod is logged and skipped without blocking other brokers", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name              string
			includeCM1        bool
			configData        string
			removeConfigGroup bool
		}{
			{
				name:       "missing ConfigMap",
				includeCM1: false,
			},
			{
				name:       "empty log.dirs",
				includeCM1: true,
				configData: "broker.id=1\nlog.dirs=\n",
			},
			{
				name:              "removed BrokerConfigGroup",
				includeCM1:        true,
				configData:        "broker.id=1\nlog.dirs=/kafka-logs-0/kafka\n",
				removeConfigGroup: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				cluster, _, healthyPod0, baseObjs := newLeavingBrokerClusterFixture(t, func(cluster *v1beta1.KafkaCluster) {
					if tc.removeConfigGroup {
						cluster.Spec.BrokerConfigGroups = map[string]v1beta1.BrokerConfig{
							"removed-group": {
								Image: "kafka:3.9.0",
								StorageConfigs: []v1beta1.StorageConfig{
									{MountPath: "/kafka-logs-0"},
								},
							},
						}
						cluster.Spec.Brokers[1] = v1beta1.Broker{Id: 1, BrokerConfigGroup: "removed-group"}
					}
				})
				if tc.removeConfigGroup {
					delete(cluster.Spec.BrokerConfigGroups, "removed-group")
				}

				pendingPod1 := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-cluster-1-pending",
						Namespace: cluster.Namespace,
						UID:       "uid-1-pending",
						Labels:    brokerTestLabels(cluster.Name, "1"),
					},
					Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
					Status: corev1.PodStatus{Phase: corev1.PodPending},
				}
				setClusterControllerOwnerRef(pendingPod1, cluster)

				objs := append(append([]client.Object{}, baseObjs...), pendingPod1)
				if tc.includeCM1 {
					objs = append(objs, newTestBrokerConfigMap(cluster, "1", tc.configData))
				}

				healthyPod0.Status = corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"}
				r, c := newLeavingBrokerReconciler(t, cluster, healthyPod0, objs...)

				var logLines []string
				require.NoError(t, r.Reconcile(newRecordingLogger(0, &logLines)))

				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pendingPod1), &corev1.Pod{}),
					"unrestorable leaving Pending pod must not be deleted")
				require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(healthyPod0), &corev1.Pod{})),
					"failed in-spec broker 0 must still be recovered")
				require.True(t, func() bool {
					for _, line := range logLines {
						if strings.Contains(line, `"brokerId":1`) {
							return true
						}
					}
					return false
				}(), "expected error log naming broker ID 1, got %v", logLines)
			})
		}
	})
}

func TestLeavingBrokerDynamicKRaftQuorumFormatEnv(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	findEnv := func(pod *corev1.Pod, name string) (string, bool) {
		for _, c := range pod.Spec.Containers {
			if c.Name != ContainerName {
				continue
			}
			for _, env := range c.Env {
				if env.Name == name {
					return env.Value, true
				}
			}
		}
		return "", false
	}

	cases := []struct {
		name               string
		roles              []string
		configData         string
		wantFormatFlag     string
		wantFormatFlagSet  bool
		wantEnforceDynamic bool
	}{
		{
			name:  "dynamic quorum combined broker+controller uses --no-initial-controllers and enforces dynamic quorum, never --standalone",
			roles: []string{"broker", "controller"},
			configData: "log.dirs=/kafka-logs-0/kafka\n" +
				"controller.quorum.bootstrap.servers=test-cluster-0.test-ns.svc.cluster.local:9093\n",
			wantFormatFlag:     "--no-initial-controllers",
			wantFormatFlagSet:  true,
			wantEnforceDynamic: true,
		},
		{
			name:  "dynamic quorum broker-only uses --no-initial-controllers without enforcing dynamic quorum",
			roles: []string{"broker"},
			configData: "log.dirs=/kafka-logs-0/kafka\n" +
				"controller.quorum.bootstrap.servers=test-cluster-0.test-ns.svc.cluster.local:9093\n",
			wantFormatFlag:     "--no-initial-controllers",
			wantFormatFlagSet:  true,
			wantEnforceDynamic: false,
		},
		{
			name:  "static quorum combined broker+controller omits dynamic quorum env vars",
			roles: []string{"broker", "controller"},
			configData: "log.dirs=/kafka-logs-0/kafka\n" +
				"controller.quorum.voters=0@test-cluster-0.test-ns.svc.cluster.local:9093,1@test-cluster-1.test-ns.svc.cluster.local:9093\n",
			wantFormatFlagSet:  false,
			wantEnforceDynamic: false,
		},
		{
			name:  "static quorum with voters and bootstrap servers still omits dynamic quorum env vars",
			roles: []string{"broker", "controller"},
			configData: "log.dirs=/kafka-logs-0/kafka\n" +
				"controller.quorum.voters=0@test-cluster-0.test-ns.svc.cluster.local:9093,1@test-cluster-1.test-ns.svc.cluster.local:9093\n" +
				"controller.quorum.bootstrap.servers=test-cluster-0.test-ns.svc.cluster.local:9093\n",
			wantFormatFlagSet:  false,
			wantEnforceDynamic: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cluster, removedBroker1, _, baseObjs := newLeavingBrokerClusterFixture(t, func(cluster *v1beta1.KafkaCluster) {
				cluster.Spec.KRaftMode = true
				cluster.Spec.Brokers[1].BrokerConfig.Roles = tc.roles
			})
			cm1 := newTestBrokerConfigMap(cluster, "1", tc.configData)
			objs := append(append([]client.Object{}, baseObjs...), cm1)

			c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
				WithStatusSubresource(cluster).
				WithObjects(objs...).Build()
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

			r := New(c, c, cluster, kafkaclient.NewMockProvider())
			prepared, err := r.prepareLeavingBrokerPod(ctx, removedBroker1, logr.Discard())
			require.NoError(t, err)

			flagVal, flagSet := findEnv(prepared.pod, kraftStorageFormatFlagEnvVarName)
			require.Equal(t, tc.wantFormatFlagSet, flagSet)
			if tc.wantFormatFlagSet {
				require.Equal(t, tc.wantFormatFlag, flagVal)
			}

			enforceVal, enforceSet := findEnv(prepared.pod, kraftEnforceDynamicQuorumEnvVarName)
			require.Equal(t, tc.wantEnforceDynamic, enforceSet)
			if tc.wantEnforceDynamic {
				require.Equal(t, "true", enforceVal)
			}
		})
	}
}
