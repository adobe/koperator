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

package kafka

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/banzaicloud/k8s-objectmatcher/patch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	"github.com/banzaicloud/koperator/pkg/resources/kafka/mocks"
)

// TestGetCreatedPvcForBroker asserts that a broker pod's PVC set never includes a disk that was
// removed from the broker's storage config and whose Cruise Control removal is already confirmed
// (or whose state has been cleared). Including such a soon-to-be-deleted PVC would bake a dangling
// reference into a (re)created broker pod, wedging it in Pending ("persistentvolumeclaim ... not
// found") forever. A removed disk whose removal is still in progress must stay mounted so Cruise
// Control can drain it.
func TestGetCreatedPvcForBroker(t *testing.T) {
	t.Parallel()
	withPvc := &corev1.PersistentVolumeClaimSpec{}

	tests := []struct {
		name             string
		storageConfigs   []v1beta1.StorageConfig
		existingPvcs     []*corev1.PersistentVolumeClaim
		volumeStates     map[string]v1beta1.VolumeState
		expectedPvcNames []string
	}{
		{
			name:           "removed disk whose removal succeeded is kept until its PVC is deleted",
			storageConfigs: []v1beta1.StorageConfig{{MountPath: "/kafka-logs1", PvcSpec: withPvc}},
			existingPvcs: []*corev1.PersistentVolumeClaim{
				createPvc("kafka-0-storage-0", "0", "/kafka-logs1"),
				createPvc("kafka-0-storage-2", "0", "/kafka-logs3"),
			},
			volumeStates: map[string]v1beta1.VolumeState{
				"/kafka-logs3": {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalSucceeded},
			},
			expectedPvcNames: []string{"kafka-0-storage-0", "kafka-0-storage-2"},
		},
		{
			name:           "removed disk still draining is kept mounted",
			storageConfigs: []v1beta1.StorageConfig{{MountPath: "/kafka-logs1", PvcSpec: withPvc}},
			existingPvcs: []*corev1.PersistentVolumeClaim{
				createPvc("kafka-0-storage-0", "0", "/kafka-logs1"),
				createPvc("kafka-0-storage-2", "0", "/kafka-logs3"),
			},
			volumeStates: map[string]v1beta1.VolumeState{
				"/kafka-logs3": {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRunning},
			},
			expectedPvcNames: []string{"kafka-0-storage-0", "kafka-0-storage-2"},
		},
		{
			name:           "removed disk with cleared state is excluded (leaked pvc not mounted)",
			storageConfigs: []v1beta1.StorageConfig{{MountPath: "/kafka-logs1", PvcSpec: withPvc}},
			existingPvcs: []*corev1.PersistentVolumeClaim{
				createPvc("kafka-0-storage-0", "0", "/kafka-logs1"),
				createPvc("kafka-0-storage-2", "0", "/kafka-logs3"),
			},
			volumeStates:     map[string]v1beta1.VolumeState{},
			expectedPvcNames: []string{"kafka-0-storage-0"},
		},
		{
			name: "normal broker returns all pvcs",
			storageConfigs: []v1beta1.StorageConfig{
				{MountPath: "/kafka-logs1", PvcSpec: withPvc},
				{MountPath: "/kafka-logs3", PvcSpec: withPvc},
			},
			existingPvcs: []*corev1.PersistentVolumeClaim{
				createPvc("kafka-0-storage-0", "0", "/kafka-logs1"),
				createPvc("kafka-0-storage-2", "0", "/kafka-logs3"),
			},
			volumeStates:     map[string]v1beta1.VolumeState{},
			expectedPvcNames: []string{"kafka-0-storage-0", "kafka-0-storage-2"},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockClient := mocks.NewMockClient(mockCtrl)
			mockClient.EXPECT().List(
				context.TODO(),
				gomock.AssignableToTypeOf(&corev1.PersistentVolumeClaimList{}),
				client.InNamespace("kafka"),
				gomock.Any(),
			).Do(func(ctx context.Context, list *corev1.PersistentVolumeClaimList, opts ...client.ListOption) {
				items := make([]corev1.PersistentVolumeClaim, len(tt.existingPvcs))
				for i, p := range tt.existingPvcs {
					items[i] = *p
				}
				list.Items = items
			}).Return(nil).AnyTimes()

			cluster := &v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kafka",
					Namespace: "kafka",
					UID:       "test-cluster-uid",
				},
			}
			pvcs, err := getCreatedPvcForBroker(context.TODO(), mockClient, tt.volumeStates, nil, int32(0), tt.storageConfigs, cluster)
			assert.NoError(t, err)

			var names []string
			for _, p := range pvcs {
				names = append(names, p.Name)
			}
			assert.ElementsMatch(t, tt.expectedPvcNames, names)
		})
	}
}

// TestHandleRollingUpgradeUnschedulableRemovedPVC verifies that a never-scheduled Pending broker
// pod still referencing a removed PVC is deleted bypassing the rolling-upgrade gate once the
// desired spec drops that claim, whereas a Running pod with the same stale claim still enters the
// rolling-upgrade gate.
func TestHandleRollingUpgradeUnschedulableRemovedPVC(t *testing.T) {
	t.Parallel()

	podWithClaims := func(phase corev1.PodPhase, nodeName string, claims ...string) *corev1.Pod {
		vols := make([]corev1.Volume, 0, len(claims))
		for _, c := range claims {
			vols = append(vols, corev1.Volume{
				Name: c,
				VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: c},
				},
			})
		}
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "kafka-0-abc",
				Namespace: "kafka",
				Labels:    map[string]string{v1beta1.BrokerIdLabelKey: "0"},
			},
			Spec:   corev1.PodSpec{NodeName: nodeName, Volumes: vols},
			Status: corev1.PodStatus{Phase: phase},
		}
	}

	cluster := &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka", UID: "cluster-uid"},
		Spec: v1beta1.KafkaClusterSpec{
			Brokers:              []v1beta1.Broker{{Id: 0}},
			RollingUpgradeConfig: v1beta1.RollingUpgradeConfig{FailureThreshold: 1, ConcurrentBrokerRestartCountPerRack: 1},
		},
		Status: v1beta1.KafkaClusterStatus{
			State: v1beta1.KafkaClusterRollingUpgrading,
			BrokersState: map[string]v1beta1.BrokerState{
				"0": {ConfigurationState: v1beta1.ConfigInSync},
			},
		},
	}

	t.Run("pending unscheduled pod referencing removed pvc bypasses rolling-upgrade gate", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mockClient := mocks.NewMockClient(mockCtrl)

		current := podWithClaims(corev1.PodPending, "", "kafka-0-storage-0", "kafka-0-storage-2")
		setClusterControllerOwnerRef(current, cluster)
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(current))
		desired := podWithClaims(corev1.PodPending, "", "kafka-0-storage-0")
		setClusterControllerOwnerRef(desired, cluster)

		mockClient.EXPECT().Delete(context.TODO(), current, client.Preconditions{UID: &current.UID, ResourceVersion: &current.ResourceVersion}).Return(nil)

		r := New(mockClient, mockClient, cluster.DeepCopy(), new(kafkaclient.MockedProvider))
		err := r.reconcileBrokerPodUpdate(logf.Log, desired, current, reflect.TypeOf(desired), false)
		require.NoError(t, err)
	})

	t.Run("running pod referencing removed pvc still goes through rolling-upgrade gate", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mockClient := mocks.NewMockClient(mockCtrl)

		current := podWithClaims(corev1.PodRunning, "node1", "kafka-0-storage-0", "kafka-0-storage-2")
		setClusterControllerOwnerRef(current, cluster)
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(current))
		desired := podWithClaims(corev1.PodPending, "", "kafka-0-storage-0")
		setClusterControllerOwnerRef(desired, cluster)

		mockClient.EXPECT().List(
			context.TODO(),
			gomock.AssignableToTypeOf(&corev1.PodList{}),
			gomock.Any(),
			gomock.Any(),
		).Return(nil)

		r := New(mockClient, mockClient, cluster.DeepCopy(), new(kafkaclient.MockedProvider))
		err := r.reconcileBrokerPodUpdate(logf.Log, desired, current, reflect.TypeOf(desired), false)
		require.ErrorAs(t, err, &errorfactory.ReconcileRollingUpgrade{})
	})

	t.Run("scheduled pending pod with stale claim and unreadable annotation after grace period goes through rolling-upgrade gate", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mockClient := mocks.NewMockClient(mockCtrl)

		scheduledAt := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		current := podWithClaims(corev1.PodPending, "node1", "kafka-0-storage-0", "kafka-0-storage-2")
		current.CreationTimestamp = metav1.NewTime(scheduledAt)
		current.Annotations = map[string]string{patch.LastAppliedConfig: "{invalid-json"}
		current.Status.Conditions = []corev1.PodCondition{{
			Type:               corev1.PodScheduled,
			Status:             corev1.ConditionTrue,
			LastTransitionTime: metav1.NewTime(scheduledAt),
		}}
		setClusterControllerOwnerRef(current, cluster)
		desired := podWithClaims(corev1.PodPending, "", "kafka-0-storage-0")
		setClusterControllerOwnerRef(desired, cluster)

		mockClient.EXPECT().List(
			context.TODO(),
			gomock.AssignableToTypeOf(&corev1.PodList{}),
			gomock.Any(),
			gomock.Any(),
		).Return(nil)

		r := New(mockClient, mockClient, cluster.DeepCopy(), new(kafkaclient.MockedProvider))
		r.now = func() time.Time { return scheduledAt.Add(2 * time.Minute) }
		err := r.reconcileBrokerPodUpdate(logf.Log, desired, current, reflect.TypeOf(desired), false)
		require.ErrorAs(t, err, &errorfactory.ReconcileRollingUpgrade{})
	})
}
