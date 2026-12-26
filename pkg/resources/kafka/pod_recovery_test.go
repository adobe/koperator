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
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"emperror.dev/errors"
	ccTypes "github.com/banzaicloud/go-cruise-control/pkg/types"
	"github.com/banzaicloud/k8s-objectmatcher/patch"
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	apiutil "github.com/banzaicloud/koperator/api/util"
	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	controllerMocks "github.com/banzaicloud/koperator/internal/testutil/scalemocks"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	"github.com/banzaicloud/koperator/pkg/resources/kafka/mocks"
	"github.com/banzaicloud/koperator/pkg/scale"
	kafkautils "github.com/banzaicloud/koperator/pkg/util/kafka"
)

func makeTestStorage() v1beta1.StorageConfig {
	return v1beta1.StorageConfig{
		MountPath: "/kafka-logs-0",
		PvcSpec: &corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
			},
		},
	}
}

func newKafkaTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, v1beta1.AddToScheme(scheme))
	return scheme
}

func newRecoveryTestCluster(brokerIDs ...int32) *v1beta1.KafkaCluster {
	brokers := make([]v1beta1.Broker, 0, len(brokerIDs))
	brokersState := make(map[string]v1beta1.BrokerState, len(brokerIDs))
	for _, id := range brokerIDs {
		brokers = append(brokers, v1beta1.Broker{
			Id: id,
			BrokerConfig: &v1beta1.BrokerConfig{
				Image:          "kafka:3.9.0",
				StorageConfigs: []v1beta1.StorageConfig{makeTestStorage()},
			},
		})
		brokersState[strconv.Itoa(int(id))] = v1beta1.BrokerState{
			ConfigurationState: v1beta1.ConfigInSync,
			Version:            "3.9.0",
			Image:              "kafka:3.9.0",
			GracefulActionState: v1beta1.GracefulActionState{
				CruiseControlState: v1beta1.GracefulUpscaleSucceeded,
				VolumeStates: map[string]v1beta1.VolumeState{
					"/kafka-logs-0": {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded},
				},
			},
		}
	}
	return &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "kafka",
			UID:       types.UID("cluster-uid"),
		},
		Spec: v1beta1.KafkaClusterSpec{
			HeadlessServiceEnabled: true,
			RollingUpgradeConfig: v1beta1.RollingUpgradeConfig{
				FailureThreshold:                    1,
				ConcurrentBrokerRestartCountPerRack: 1,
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
			Brokers: brokers,
		},
		Status: v1beta1.KafkaClusterStatus{
			State:        v1beta1.KafkaClusterRunning,
			BrokersState: brokersState,
		},
	}
}

func setVolumeState(cluster *v1beta1.KafkaCluster, brokerID, mountPath string, state v1beta1.CruiseControlVolumeState) {
	bs := cluster.Status.BrokersState[brokerID]
	if bs.GracefulActionState.VolumeStates == nil {
		bs.GracefulActionState.VolumeStates = make(map[string]v1beta1.VolumeState)
	}
	bs.GracefulActionState.VolumeStates[mountPath] = v1beta1.VolumeState{CruiseControlVolumeState: state}
	cluster.Status.BrokersState[brokerID] = bs
}

func brokerTestLabels(clusterName, brokerID string) map[string]string {
	return apiutil.MergeLabels(
		apiutil.LabelsForKafka(clusterName),
		map[string]string{v1beta1.BrokerIdLabelKey: brokerID},
	)
}

func setClusterControllerOwnerRef(obj metav1.Object, cluster *v1beta1.KafkaCluster) {
	if cluster.UID == "" {
		cluster.UID = types.UID("test-cluster-uid")
	}
	isController := true
	blockOwnerDeletion := true
	obj.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion:         v1beta1.GroupVersion.String(),
		Kind:               "KafkaCluster",
		Name:               cluster.Name,
		UID:                cluster.UID,
		Controller:         &isController,
		BlockOwnerDeletion: &blockOwnerDeletion,
	}})
}

func makeBoundTestPVC(t *testing.T, cluster *v1beta1.KafkaCluster, name, brokerID, mountPath string) *corev1.PersistentVolumeClaim {
	t.Helper()
	p := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   cluster.Namespace,
			Labels:      brokerTestLabels(cluster.Name, brokerID),
			Annotations: map[string]string{kafkautils.MountPathAnnotationKey: mountPath},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
			},
		},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(p))
	return p
}

func newKRaftQuorumTestCluster(headless bool, controllerIDs []int32, brokerOnlyIDs []int32) *v1beta1.KafkaCluster {
	allIDs := append(append([]int32(nil), controllerIDs...), brokerOnlyIDs...)
	cluster := newRecoveryTestCluster(allIDs...)
	cluster.Spec.KRaftMode = true
	cluster.Spec.HeadlessServiceEnabled = headless
	cluster.Spec.PublishNotReadyAddresses = false
	cluster.Spec.ListenersConfig.InternalListeners = append(cluster.Spec.ListenersConfig.InternalListeners, v1beta1.InternalListenerConfig{
		CommonListenerSpec: v1beta1.CommonListenerSpec{
			Name:          "controller",
			Type:          "plaintext",
			ContainerPort: 9093,
		},
		UsedForControllerCommunication: true,
	})
	isCtrl := make(map[int32]bool, len(controllerIDs))
	for _, id := range controllerIDs {
		isCtrl[id] = true
	}
	for i := range cluster.Spec.Brokers {
		if isCtrl[cluster.Spec.Brokers[i].Id] {
			cluster.Spec.Brokers[i].BrokerConfig.Roles = []string{"controller", "broker"}
		} else {
			cluster.Spec.Brokers[i].BrokerConfig.Roles = []string{"broker"}
		}
	}
	return cluster
}

func makeKRaftQuorumTestPod(t *testing.T, cluster *v1beta1.KafkaCluster, brokerID string, isController, podReady, kafkaReady, helperStopped bool, podReadyReason string) (*corev1.Pod, *corev1.Pod) {
	t.Helper()
	labels := brokerTestLabels(cluster.Name, brokerID)
	if isController {
		labels[v1beta1.IsControllerNodeKey] = "true"
	} else {
		labels[v1beta1.IsControllerNodeKey] = "false"
	}
	var subdomain string
	if cluster.Spec.HeadlessServiceEnabled {
		if isController {
			subdomain = fmt.Sprintf(kafkautils.HeadlessControllerServiceTemplate, cluster.Name)
		} else {
			subdomain = fmt.Sprintf(kafkautils.HeadlessServiceTemplate, cluster.Name)
		}
	}
	desired := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-%s-pod", cluster.Name, brokerID),
			Namespace: cluster.Namespace,
			Labels:    labels,
		},
		Spec: corev1.PodSpec{
			Subdomain:     subdomain,
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{
				{Name: kafkaContainerName, Image: "kafka:3.9.0"},
				{Name: "helper", Image: "helper:v1"},
			},
		},
	}
	current := desired.DeepCopy()
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(current))
	current.UID = types.UID("uid-" + brokerID)
	setClusterControllerOwnerRef(current, cluster)

	readyCondStatus := corev1.ConditionFalse
	if podReady {
		readyCondStatus = corev1.ConditionTrue
	}
	helperStatus := corev1.ContainerStatus{
		Name:  "helper",
		Ready: true,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
	}
	if helperStopped {
		helperStatus.Ready = false
		helperStatus.State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"}}
	}
	current.Status = corev1.PodStatus{
		Phase: corev1.PodRunning,
		Conditions: []corev1.PodCondition{
			{Type: corev1.PodReady, Status: readyCondStatus, Reason: podReadyReason},
			{Type: corev1.ContainersReady, Status: readyCondStatus, Reason: podReadyReason},
		},
		ContainerStatuses: []corev1.ContainerStatus{
			{Name: kafkaContainerName, Ready: kafkaReady, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			helperStatus,
		},
	}
	return desired, current
}

func TestHandleRollingUpgradeFailedPodRecovery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		status     corev1.PodStatus
		wantDelete bool
	}{
		{
			name:       "evicted pod without container statuses",
			status:     corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
			wantDelete: true,
		},
		{
			name:       "node shutdown pod without container statuses",
			status:     corev1.PodStatus{Phase: corev1.PodFailed, Reason: "NodeShutdown"},
			wantDelete: true,
		},
		{
			name:       "PodFailed with kubelet admission reason",
			status:     corev1.PodStatus{Phase: corev1.PodFailed, Reason: "UnexpectedAdmissionError"},
			wantDelete: true,
		},
		{
			name: "init container OOMKilled before phase updates",
			status: corev1.PodStatus{
				Phase: corev1.PodPending,
				InitContainerStatuses: []corev1.ContainerStatus{{
					Name:  "init",
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled"}},
				}},
			},
			wantDelete: true,
		},
		{
			name: "running pod with completed init container stays untouched",
			status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				InitContainerStatuses: []corev1.ContainerStatus{{
					Name:  "init",
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"}},
				}},
				ContainerStatuses: []corev1.ContainerStatus{{
					Name:  "kafka",
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				}},
			},
			wantDelete: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mockCtrl := gomock.NewController(t)
			mockClient := mocks.NewMockClient(mockCtrl)
			mockKafkaClientProvider := new(kafkaclient.MockedProvider)

			cluster := newRecoveryTestCluster(0)

			desiredPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kafka-0-abc",
					Namespace: "kafka",
					Labels:    map[string]string{v1beta1.BrokerIdLabelKey: "0"},
				},
			}
			setClusterControllerOwnerRef(desiredPod, cluster)
			currentPod := desiredPod.DeepCopy()
			require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(currentPod))
			currentPod.Status = tc.status

			// Bypassing the rolling-upgrade gate means Delete is called directly with no status update or health check.
			if tc.wantDelete {
				mockClient.EXPECT().Delete(context.TODO(), currentPod, client.Preconditions{UID: &currentPod.UID, ResourceVersion: &currentPod.ResourceVersion}).Return(nil)
			}

			r := New(mockClient, mockClient, cluster, mockKafkaClientProvider)
			err := r.reconcileBrokerPodUpdate(logf.Log, desiredPod, currentPod, reflect.TypeOf(desiredPod), false)
			require.NoError(t, err)
			mockKafkaClientProvider.AssertNotCalled(t, "NewFromCluster", mock.Anything, mock.Anything)
		})
	}
}

func TestHandleRollingUpgradeLogsFailedPodDetailsBeforeDeletion(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	mockClient := mocks.NewMockClient(mockCtrl)

	cluster := newRecoveryTestCluster(0)

	desiredPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kafka-0-abc",
			Namespace: "kafka",
			Labels:    map[string]string{v1beta1.BrokerIdLabelKey: "0"},
		},
	}
	setClusterControllerOwnerRef(desiredPod, cluster)
	currentPod := desiredPod.DeepCopy()
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(currentPod))
	currentPod.Status = corev1.PodStatus{
		Phase:   corev1.PodFailed,
		Reason:  "Evicted",
		Message: "The node was low on resource: ephemeral-storage.",
		InitContainerStatuses: []corev1.ContainerStatus{
			{
				Name:  "ok-init",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"}},
			},
			{
				Name:  "jmx-exporter",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled", Message: "init-secret-termination-detail"}},
			},
		},
		ContainerStatuses: []corev1.ContainerStatus{
			{
				Name:  "kafka",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error", Message: "container-secret-termination-detail"}},
			},
		},
	}

	var logs []string
	logger := funcr.New(func(prefix, args string) {
		logs = append(logs, args)
	}, funcr.Options{})

	var logsBeforeDelete int
	mockClient.EXPECT().Delete(context.TODO(), currentPod, client.Preconditions{UID: &currentPod.UID, ResourceVersion: &currentPod.ResourceVersion}).DoAndReturn(func(context.Context, client.Object, ...client.DeleteOption) error {
		logsBeforeDelete = len(logs)
		return nil
	})

	r := New(mockClient, mockClient, cluster, new(kafkaclient.MockedProvider))
	require.NoError(t, r.reconcileBrokerPodUpdate(logger, desiredPod, currentPod, reflect.TypeOf(desiredPod), false))

	require.GreaterOrEqual(t, logsBeforeDelete, 3, "expected pod, init-container, and container failure details to be logged before Delete")
	joined := strings.Join(logs[:logsBeforeDelete], "\n")
	require.Contains(t, joined, `"phase"="Failed"`)
	require.Contains(t, joined, `"reason"="Evicted"`)
	require.Contains(t, joined, `"initContainerName"="jmx-exporter"`)
	require.Contains(t, joined, `"exitCode"=137`)
	require.Contains(t, joined, `"reason"="OOMKilled"`)
	require.Contains(t, joined, `"containerName"="kafka"`)
	require.NotContains(t, joined, "ok-init")
	require.NotContains(t, joined, "init-secret-termination-detail")
	require.NotContains(t, joined, "container-secret-termination-detail")
}

func TestIsNeverStartedPendingBrokerPod(t *testing.T) {
	t.Parallel()

	startedTrue := true
	startedFalse := false
	always := corev1.ContainerRestartPolicyAlways

	tests := []struct {
		name string
		pod  *corev1.Pod
		want bool
	}{
		{
			name: "unscheduled pending pod (FailedScheduling)",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
					Conditions: []corev1.PodCondition{{
						Type:    corev1.PodScheduled,
						Status:  corev1.ConditionFalse,
						Reason:  corev1.PodReasonUnschedulable,
						Message: "0/3 nodes are available: 3 Insufficient cpu.",
					}},
				},
			},
			want: true,
		},
		{
			name: "scheduled pending pod stuck in ImagePullBackOff after init containers completed",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{NodeName: "node-1"},
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
					InitContainerStatuses: []corev1.ContainerStatus{{
						Name:  "jmx-exporter",
						State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
					}},
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:    "kafka",
						Started: &startedFalse,
						State:   corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}},
					}},
				},
			},
			want: true,
		},
		{
			name: "scheduled pending pod with running native sidecar init container and waiting kafka container is eligible",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					NodeName: "node-1",
					InitContainers: []corev1.Container{{
						Name:          "istio-proxy",
						RestartPolicy: &always,
					}},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
					InitContainerStatuses: []corev1.ContainerStatus{{
						Name:  "istio-proxy",
						State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
					}},
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:    "kafka",
						Started: &startedFalse,
						State:   corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}},
					}},
				},
			},
			want: true,
		},
		{
			name: "scheduled pending pod stuck in ContainerCreating (FailedMount)",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{NodeName: "node-1"},
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:  "kafka",
						State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}},
					}},
				},
			},
			want: true,
		},
		{
			name: "scheduled pending pod with actively running ordinary init container is excluded",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					NodeName:       "node-1",
					InitContainers: []corev1.Container{{Name: "custom-init"}},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
					InitContainerStatuses: []corev1.ContainerStatus{{
						Name:  "custom-init",
						State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
					}},
				},
			},
			want: false,
		},
		{
			name: "waiting pending pod with prior termination only is excluded",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{NodeName: "node-1"},
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:                 "kafka",
						State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
						LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}},
					}},
				},
			},
			want: false,
		},
		{
			name: "waiting pending pod with positive restart count only is excluded",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{NodeName: "node-1"},
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:         "kafka",
						RestartCount: 1,
						State:        corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
					}},
				},
			},
			want: false,
		},
		{
			name: "pending pod with started app container is excluded",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{NodeName: "node-1"},
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:    "kafka",
						Started: &startedTrue,
						State:   corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
					}},
				},
			},
			want: false,
		},
		{
			name: "running pod is excluded",
			pod: &corev1.Pod{
				Spec:   corev1.PodSpec{NodeName: "node-1"},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, isNeverStartedPendingBrokerPod(tc.pod))
		})
	}
}

func TestHandleRollingUpgradeObsoletePendingPod(t *testing.T) {
	t.Parallel()

	makeCluster := func(cfgState v1beta1.ConfigurationState) *v1beta1.KafkaCluster {
		cluster := newRecoveryTestCluster(0)
		cluster.Status.State = v1beta1.KafkaClusterRollingUpgrading
		bs := cluster.Status.BrokersState["0"]
		bs.ConfigurationState = cfgState
		cluster.Status.BrokersState["0"] = bs
		return cluster
	}

	makePod := func(cpu, image string) *corev1.Pod {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "kafka-0-abc",
				Namespace: "kafka",
				Labels:    map[string]string{v1beta1.BrokerIdLabelKey: "0"},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:  "kafka",
					Image: image,
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse(cpu),
						},
					},
				}},
			},
		}
		setClusterControllerOwnerRef(pod, makeCluster(v1beta1.ConfigInSync))
		return pod
	}

	t.Run("FailedScheduling pod with reverted CPU request is deleted bypassing rolling-upgrade gate", func(t *testing.T) {
		t.Parallel()
		mockCtrl := gomock.NewController(t)
		mockClient := mocks.NewMockClient(mockCtrl)
		mockKafkaClientProvider := new(kafkaclient.MockedProvider)

		currentPod := makePod("15", "kafka:3.9.0")
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(currentPod))
		currentPod.Status = corev1.PodStatus{
			Phase: corev1.PodPending,
			Conditions: []corev1.PodCondition{{
				Type:    corev1.PodScheduled,
				Status:  corev1.ConditionFalse,
				Reason:  corev1.PodReasonUnschedulable,
				Message: "0/3 nodes are available: 3 Insufficient cpu.",
			}},
		}
		desiredPod := makePod("2", "kafka:3.9.0")

		var logs []string
		logger := funcr.New(func(prefix, args string) {
			logs = append(logs, args)
		}, funcr.Options{})

		mockClient.EXPECT().Delete(context.TODO(), currentPod, client.Preconditions{UID: &currentPod.UID, ResourceVersion: &currentPod.ResourceVersion}).Return(nil)

		r := New(mockClient, mockClient, makeCluster(v1beta1.ConfigInSync), mockKafkaClientProvider)
		err := r.reconcileBrokerPodUpdate(logger, desiredPod, currentPod, reflect.TypeOf(desiredPod), false)
		require.NoError(t, err)
		mockKafkaClientProvider.AssertNotCalled(t, "NewFromCluster", mock.Anything, mock.Anything)
		joined := strings.Join(logs, "\n")
		require.Contains(t, joined, `"scheduleReason"="Unschedulable"`)
		require.Contains(t, joined, "Insufficient cpu")
	})

	t.Run("ImagePullBackOff pod with reverted image is deleted bypassing rolling-upgrade gate", func(t *testing.T) {
		t.Parallel()
		mockCtrl := gomock.NewController(t)
		mockClient := mocks.NewMockClient(mockCtrl)
		mockKafkaClientProvider := new(kafkaclient.MockedProvider)

		currentPod := makePod("2", "kafka:does-not-exist")
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(currentPod))
		currentPod.Spec.NodeName = "node-1"
		currentPod.Status = corev1.PodStatus{
			Phase: corev1.PodPending,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "kafka",
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "Back-off pulling image"}},
			}},
		}
		desiredPod := makePod("2", "kafka:3.9.0")

		mockClient.EXPECT().Delete(context.TODO(), currentPod, client.Preconditions{UID: &currentPod.UID, ResourceVersion: &currentPod.ResourceVersion}).Return(nil)

		r := New(mockClient, mockClient, makeCluster(v1beta1.ConfigInSync), mockKafkaClientProvider)
		err := r.reconcileBrokerPodUpdate(logf.Log, desiredPod, currentPod, reflect.TypeOf(desiredPod), false)
		require.NoError(t, err)
		mockKafkaClientProvider.AssertNotCalled(t, "NewFromCluster", mock.Anything, mock.Anything)
	})

	t.Run("already-terminating obsolete Pending pod is not deleted again", func(t *testing.T) {
		t.Parallel()
		mockCtrl := gomock.NewController(t)
		mockClient := mocks.NewMockClient(mockCtrl)

		now := metav1.Now()
		currentPod := makePod("15", "kafka:3.9.0")
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(currentPod))
		currentPod.DeletionTimestamp = &now
		currentPod.Status = corev1.PodStatus{Phase: corev1.PodPending}
		desiredPod := makePod("2", "kafka:3.9.0")

		r := New(mockClient, mockClient, makeCluster(v1beta1.ConfigInSync), new(kafkaclient.MockedProvider))
		err := r.reconcileBrokerPodUpdate(logf.Log, desiredPod, currentPod, reflect.TypeOf(desiredPod), false)
		require.NoError(t, err)
	})

	t.Run("Pending pod with unchanged spec (ConfigOutOfSync only) stays behind rolling-upgrade gate", func(t *testing.T) {
		t.Parallel()
		mockCtrl := gomock.NewController(t)
		mockClient := mocks.NewMockClient(mockCtrl)

		currentPod := makePod("2", "kafka:3.9.0")
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(currentPod))
		currentPod.Status = corev1.PodStatus{Phase: corev1.PodPending}
		desiredPod := makePod("2", "kafka:3.9.0")

		mockClient.EXPECT().List(
			context.TODO(),
			gomock.AssignableToTypeOf(&corev1.PodList{}),
			gomock.Any(),
			gomock.Any(),
		).DoAndReturn(func(_ context.Context, list *corev1.PodList, _ ...client.ListOption) error {
			list.Items = []corev1.Pod{*currentPod}
			return nil
		})

		r := New(mockClient, mockClient, makeCluster(v1beta1.ConfigOutOfSync), new(kafkaclient.MockedProvider))
		err := r.reconcileBrokerPodUpdate(logf.Log, desiredPod, currentPod, reflect.TypeOf(desiredPod), false)
		require.ErrorAs(t, err, &errorfactory.ReconcileRollingUpgrade{})
	})

	t.Run("Running pod with changed spec stays behind rolling-upgrade gate", func(t *testing.T) {
		t.Parallel()
		mockCtrl := gomock.NewController(t)
		mockClient := mocks.NewMockClient(mockCtrl)

		currentPod := makePod("15", "kafka:3.9.0")
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(currentPod))
		currentPod.Spec.NodeName = "node-1"
		currentPod.Status = corev1.PodStatus{Phase: corev1.PodRunning}
		desiredPod := makePod("2", "kafka:3.9.0")

		cluster := makeCluster(v1beta1.ConfigInSync)
		otherPending := corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "kafka-1-xyz", Namespace: cluster.Namespace},
			Status:     corev1.PodStatus{Phase: corev1.PodPending},
		}
		setClusterControllerOwnerRef(&otherPending, cluster)

		mockClient.EXPECT().List(
			context.TODO(),
			gomock.AssignableToTypeOf(&corev1.PodList{}),
			gomock.Any(),
			gomock.Any(),
		).DoAndReturn(func(_ context.Context, list *corev1.PodList, _ ...client.ListOption) error {
			list.Items = []corev1.Pod{*currentPod, otherPending}
			return nil
		})

		r := New(mockClient, mockClient, cluster, new(kafkaclient.MockedProvider))
		err := r.reconcileBrokerPodUpdate(logf.Log, desiredPod, currentPod, reflect.TypeOf(desiredPod), false)
		require.ErrorAs(t, err, &errorfactory.ReconcileRollingUpgrade{})
	})

	t.Run("obsolete Pending pod delete passes UID and ResourceVersion preconditions and requeues on Conflict", func(t *testing.T) {
		t.Parallel()
		mockCtrl := gomock.NewController(t)
		mockClient := mocks.NewMockClient(mockCtrl)

		uid := types.UID("pending-uid-1")
		rv := "42"
		currentPod := makePod("15", "kafka:3.9.0")
		currentPod.UID = uid
		currentPod.ResourceVersion = rv
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(currentPod))
		currentPod.Status = corev1.PodStatus{Phase: corev1.PodPending}
		desiredPod := makePod("2", "kafka:3.9.0")

		wantPrecond := client.Preconditions{UID: &uid, ResourceVersion: &rv}
		mockClient.EXPECT().Delete(context.TODO(), currentPod, wantPrecond).Return(
			apierrors.NewConflict(corev1.Resource("pods"), currentPod.Name, errors.New("resourceVersion mismatch")),
		)

		r := New(mockClient, mockClient, makeCluster(v1beta1.ConfigInSync), new(kafkaclient.MockedProvider))
		err := r.reconcileBrokerPodUpdate(logf.Log, desiredPod, currentPod, reflect.TypeOf(desiredPod), false)
		require.ErrorAs(t, err, &errorfactory.ResourceNotReady{})
	})

	t.Run("obsolete Pending pod delete treats NotFound as success", func(t *testing.T) {
		t.Parallel()
		mockCtrl := gomock.NewController(t)
		mockClient := mocks.NewMockClient(mockCtrl)

		uid := types.UID("pending-uid-nf")
		rv := "43"
		currentPod := makePod("15", "kafka:3.9.0")
		currentPod.UID = uid
		currentPod.ResourceVersion = rv
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(currentPod))
		currentPod.Status = corev1.PodStatus{Phase: corev1.PodPending}
		desiredPod := makePod("2", "kafka:3.9.0")

		wantPrecond := client.Preconditions{UID: &uid, ResourceVersion: &rv}
		mockClient.EXPECT().Delete(context.TODO(), currentPod, wantPrecond).Return(
			apierrors.NewNotFound(corev1.Resource("pods"), currentPod.Name),
		)

		r := New(mockClient, mockClient, makeCluster(v1beta1.ConfigInSync), new(kafkaclient.MockedProvider))
		err := r.reconcileBrokerPodUpdate(logf.Log, desiredPod, currentPod, reflect.TypeOf(desiredPod), false)
		require.NoError(t, err)
	})

	t.Run("obsolete Pending pod with running native sidecar is deleted with preconditions when kafka image is fixed", func(t *testing.T) {
		t.Parallel()
		mockCtrl := gomock.NewController(t)
		mockClient := mocks.NewMockClient(mockCtrl)
		always := corev1.ContainerRestartPolicyAlways

		uid := types.UID("pending-sidecar-uid")
		rv := "77"
		currentPod := makePod("2", "kafka:bad-image")
		currentPod.UID = uid
		currentPod.ResourceVersion = rv
		currentPod.Spec.InitContainers = []corev1.Container{{Name: "istio-proxy", RestartPolicy: &always}}
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(currentPod))
		currentPod.Spec.NodeName = "node-1"
		currentPod.Status = corev1.PodStatus{
			Phase: corev1.PodPending,
			InitContainerStatuses: []corev1.ContainerStatus{{
				Name:  "istio-proxy",
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "kafka",
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}},
			}},
		}
		desiredPod := makePod("2", "kafka:3.9.0")
		desiredPod.Spec.InitContainers = []corev1.Container{{Name: "istio-proxy", RestartPolicy: &always}}

		wantPrecond := client.Preconditions{UID: &uid, ResourceVersion: &rv}
		mockClient.EXPECT().Delete(context.TODO(), currentPod, wantPrecond).Return(nil)

		r := New(mockClient, mockClient, makeCluster(v1beta1.ConfigInSync), new(kafkaclient.MockedProvider))
		err := r.reconcileBrokerPodUpdate(logf.Log, desiredPod, currentPod, reflect.TypeOf(desiredPod), false)
		require.NoError(t, err)
	})

	for _, tc := range []struct {
		name   string
		status corev1.ContainerStatus
	}{
		{
			name: "waiting Pending pod with prior termination stays behind rolling-upgrade gate",
			status: corev1.ContainerStatus{
				Name:                 "kafka",
				State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}},
			},
		},
		{
			name: "waiting Pending pod with positive restart count stays behind rolling-upgrade gate",
			status: corev1.ContainerStatus{
				Name:         "kafka",
				RestartCount: 1,
				State:        corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mockCtrl := gomock.NewController(t)
			mockClient := mocks.NewMockClient(mockCtrl)

			currentPod := makePod("15", "kafka:3.9.0")
			require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(currentPod))
			currentPod.Status = corev1.PodStatus{
				Phase:             corev1.PodPending,
				ContainerStatuses: []corev1.ContainerStatus{tc.status},
			}
			desiredPod := makePod("2", "kafka:3.9.0")

			mockClient.EXPECT().List(
				context.TODO(),
				gomock.AssignableToTypeOf(&corev1.PodList{}),
				gomock.Any(),
				gomock.Any(),
			).DoAndReturn(func(_ context.Context, list *corev1.PodList, _ ...client.ListOption) error {
				list.Items = []corev1.Pod{*currentPod}
				return nil
			})

			r := New(mockClient, mockClient, makeCluster(v1beta1.ConfigInSync), new(kafkaclient.MockedProvider))
			err := r.reconcileBrokerPodUpdate(logf.Log, desiredPod, currentPod, reflect.TypeOf(desiredPod), false)
			require.ErrorAs(t, err, &errorfactory.ReconcileRollingUpgrade{})
		})
	}
}

func TestReconcileDiskRemovalRecoversFailedPodWithoutRestartingHealthyBrokers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := newKafkaTestScheme(t)

	cluster := newRecoveryTestCluster(0, 1)
	cluster.Spec.Brokers[1].BrokerConfig.Image = "kafka:3.9.1"
	cluster.Status.CruiseControlTopicStatus = v1beta1.CruiseControlTopicReady
	bs0 := cluster.Status.BrokersState["0"]
	bs0.GracefulActionState.CruiseControlState = v1beta1.GracefulUpscaleRequired
	cluster.Status.BrokersState["0"] = bs0
	setVolumeState(cluster, "0", "/kafka-logs-1", v1beta1.GracefulDiskRemovalRunning)
	bs1 := cluster.Status.BrokersState["1"]
	bs1.ConfigurationState = v1beta1.ConfigOutOfSync
	cluster.Status.BrokersState["1"] = bs1

	failedPod0 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-0-failed",
			Namespace: cluster.Namespace,
			Labels:    brokerTestLabels(cluster.Name, "0"),
		},
		Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
	}
	setClusterControllerOwnerRef(failedPod0, cluster)
	healthyPod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-1-running",
			Namespace: cluster.Namespace,
			Labels:    brokerTestLabels(cluster.Name, "1"),
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "kafka", Image: "kafka:3.9.0"}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	setClusterControllerOwnerRef(healthyPod1, cluster)
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(healthyPod1))

	existingConfigMap0 := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-config-0",
			Namespace: cluster.Namespace,
			Labels:    brokerTestLabels(cluster.Name, "0"),
		},
		Data: map[string]string{
			"broker-config": "log.dirs=/kafka-logs-0/kafka,/kafka-logs-1/kafka\n",
		},
	}
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(existingConfigMap0))

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(
			cluster,
			existingConfigMap0,
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0"),
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-1", "0", "/kafka-logs-1"),
			makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0"),
			failedPod0,
			healthyPod1,
		).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	r := New(c, c, cluster, &kafkaclient.MockedProvider{})
	err := r.Reconcile(logr.Discard())
	require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{})

	// Failed broker-0 pod must be deleted for recovery.
	var gotPod0 corev1.Pod
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(failedPod0), &gotPod0)))
	// Healthy broker-1 pod must remain untouched despite ConfigOutOfSync/image change while disk removal is pending.
	var gotPod1 corev1.Pod
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(healthyPod1), &gotPod1))

	// Next reconcile recreates broker-0 with the draining disk mounted, log.dirs intact, and VolumeStates preserved.
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	r = New(c, c, cluster, &kafkaclient.MockedProvider{})
	err = r.Reconcile(logr.Discard())
	require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{})

	var broker0Pods corev1.PodList
	require.NoError(t, c.List(ctx, &broker0Pods, client.InNamespace(cluster.Namespace), client.MatchingLabels(brokerTestLabels(cluster.Name, "0"))))
	require.Len(t, broker0Pods.Items, 1)
	var mountPaths []string
	for _, vm := range broker0Pods.Items[0].Spec.Containers[0].VolumeMounts {
		mountPaths = append(mountPaths, vm.MountPath)
	}
	require.Contains(t, mountPaths, "/kafka-logs-0")
	require.Contains(t, mountPaths, "/kafka-logs-1")

	var cm0 corev1.ConfigMap
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: "test-cluster-config-0"}, &cm0))
	require.Contains(t, cm0.Data["broker-config"], "/kafka-logs-0/kafka")
	require.Contains(t, cm0.Data["broker-config"], "/kafka-logs-1/kafka")

	// VolumeStates must survive pod recreation even when CruiseControlState was GracefulUpscaleRequired.
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.Equal(t, v1beta1.GracefulDiskRemovalRunning,
		cluster.Status.BrokersState["0"].GracefulActionState.VolumeStates["/kafka-logs-1"].CruiseControlVolumeState)
	// Healthy broker-1 pod must still remain untouched.
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(healthyPod1), &gotPod1))
}

func TestReconcileDiskRemovalRecoversObsoletePendingPodAndPreservesDiskState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := newKafkaTestScheme(t)

	cluster := newRecoveryTestCluster(0, 1)
	cluster.Spec.Brokers[0].BrokerConfig.Resources = &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
	}
	cluster.Spec.Brokers[1].BrokerConfig.Image = "kafka:3.9.1"
	cluster.Status.CruiseControlTopicStatus = v1beta1.CruiseControlTopicReady
	bs0 := cluster.Status.BrokersState["0"]
	bs0.GracefulActionState.CruiseControlState = v1beta1.GracefulUpscaleRequired
	cluster.Status.BrokersState["0"] = bs0
	setVolumeState(cluster, "0", "/kafka-logs-1", v1beta1.GracefulDiskRemovalRunning)
	bs1 := cluster.Status.BrokersState["1"]
	bs1.ConfigurationState = v1beta1.ConfigOutOfSync
	cluster.Status.BrokersState["1"] = bs1

	obsoletePendingPod0 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-0-pending",
			Namespace: cluster.Namespace,
			UID:       types.UID("pending-0-uid"),
			Labels:    brokerTestLabels(cluster.Name, "0"),
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "kafka",
				Image: "kafka:3.9.0",
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("15")},
				},
			}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
	setClusterControllerOwnerRef(obsoletePendingPod0, cluster)
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(obsoletePendingPod0))

	healthyPod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-1-running",
			Namespace: cluster.Namespace,
			Labels:    brokerTestLabels(cluster.Name, "1"),
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "kafka", Image: "kafka:3.9.0"}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	setClusterControllerOwnerRef(healthyPod1, cluster)
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(healthyPod1))

	existingConfigMap0 := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-config-0",
			Namespace: cluster.Namespace,
			Labels:    brokerTestLabels(cluster.Name, "0"),
		},
		Data: map[string]string{
			"broker-config": "log.dirs=/kafka-logs-0/kafka,/kafka-logs-1/kafka\n",
		},
	}
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(existingConfigMap0))

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(
			cluster,
			existingConfigMap0,
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0"),
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-1", "0", "/kafka-logs-1"),
			makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0"),
			obsoletePendingPod0,
			healthyPod1,
		).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	// Reconcile 1 deletes the obsolete Pending pod while keeping healthy broker-1 untouched.
	r := New(c, c, cluster, &kafkaclient.MockedProvider{})
	err := r.Reconcile(logr.Discard())
	require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{})

	var gotPod0 corev1.Pod
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(obsoletePendingPod0), &gotPod0)))
	var gotPod1 corev1.Pod
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(healthyPod1), &gotPod1))

	// Reconcile 2 recreates broker-0 with both disks mounted, log.dirs intact, and VolumeStates preserved.
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	r = New(c, c, cluster, &kafkaclient.MockedProvider{})
	err = r.Reconcile(logr.Discard())
	require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{})

	var broker0Pods corev1.PodList
	require.NoError(t, c.List(ctx, &broker0Pods, client.InNamespace(cluster.Namespace), client.MatchingLabels(brokerTestLabels(cluster.Name, "0"))))
	require.Len(t, broker0Pods.Items, 1)
	var mountPaths []string
	for _, vm := range broker0Pods.Items[0].Spec.Containers[0].VolumeMounts {
		mountPaths = append(mountPaths, vm.MountPath)
	}
	require.Contains(t, mountPaths, "/kafka-logs-0")
	require.Contains(t, mountPaths, "/kafka-logs-1")

	var cm0 corev1.ConfigMap
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: "test-cluster-config-0"}, &cm0))
	require.Contains(t, cm0.Data["broker-config"], "/kafka-logs-1/kafka")

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.Equal(t, v1beta1.GracefulDiskRemovalRunning,
		cluster.Status.BrokersState["0"].GracefulActionState.VolumeStates["/kafka-logs-1"].CruiseControlVolumeState)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(healthyPod1), &gotPod1))
}

func TestReconcileMixedActiveAndStalledDiskRemovalBlocksRollingRestart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, tc := range []struct {
		name         string
		broker0State v1beta1.CruiseControlVolumeState
		broker1State v1beta1.CruiseControlVolumeState
	}{
		{
			name:         "broker 0 active and broker 1 stalled",
			broker0State: v1beta1.GracefulDiskRemovalRunning,
			broker1State: v1beta1.GracefulDiskRemovalCompletedWithError,
		},
		{
			name:         "broker 0 stalled and broker 1 active",
			broker0State: v1beta1.GracefulDiskRemovalCompletedWithError,
			broker1State: v1beta1.GracefulDiskRemovalRunning,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			scheme := newKafkaTestScheme(t)

			cluster := newRecoveryTestCluster(0, 1)
			cluster.Spec.Brokers[1].BrokerConfig.Image = "kafka:3.9.1"
			setVolumeState(cluster, "0", "/kafka-logs-1", tc.broker0State)
			bs1 := cluster.Status.BrokersState["1"]
			bs1.ConfigurationState = v1beta1.ConfigOutOfSync
			cluster.Status.BrokersState["1"] = bs1
			setVolumeState(cluster, "1", "/kafka-logs-1", tc.broker1State)

			healthyPod0 := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-0-running", Namespace: cluster.Namespace, Labels: brokerTestLabels(cluster.Name, "0")},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "kafka", Image: "kafka:3.9.0"}}},
				Status:     corev1.PodStatus{Phase: corev1.PodRunning},
			}
			require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(healthyPod0))
			healthyPod1 := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-1-running", Namespace: cluster.Namespace, Labels: brokerTestLabels(cluster.Name, "1")},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "kafka", Image: "kafka:3.9.0"}}},
				Status:     corev1.PodStatus{Phase: corev1.PodRunning},
			}
			require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(healthyPod1))

			c := fake.NewClientBuilder().WithScheme(scheme).
				WithStatusSubresource(cluster).
				WithObjects(
					cluster,
					makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0"),
					makeBoundTestPVC(t, cluster, "test-cluster-0-storage-1", "0", "/kafka-logs-1"),
					makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0"),
					makeBoundTestPVC(t, cluster, "test-cluster-1-storage-1", "1", "/kafka-logs-1"),
					healthyPod0,
					healthyPod1,
				).Build()

			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
			r := New(c, c, cluster, &kafkaclient.MockedProvider{})
			err := r.Reconcile(logr.Discard())
			require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{})

			var gotPod1 corev1.Pod
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(healthyPod1), &gotPod1))
		})
	}
}

func TestReconcileCrossBrokerDiskRemovalRecoversFailedAndMissingBroker(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	buildCluster := func() *v1beta1.KafkaCluster {
		cluster := newRecoveryTestCluster(0, 1)
		cluster.Spec.Brokers[0].BrokerConfig.Image = "kafka:3.9.1" // intentional drift: healthy broker 0 must NOT restart during disk removal
		bs0 := cluster.Status.BrokersState["0"]
		bs0.ConfigurationState = v1beta1.ConfigOutOfSync
		cluster.Status.BrokersState["0"] = bs0
		setVolumeState(cluster, "0", "/kafka-logs-1", v1beta1.GracefulDiskRemovalRunning)
		return cluster
	}

	t.Run("recovers evicted broker 1 while broker 0 drains a disk", func(t *testing.T) {
		t.Parallel()
		scheme := newKafkaTestScheme(t)

		cluster := buildCluster()
		healthyPod0 := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-0-running", Namespace: cluster.Namespace, Labels: brokerTestLabels(cluster.Name, "0")},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "kafka", Image: "kafka:3.9.0"}}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		}
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(healthyPod0))
		// Pre-create broker 0's ConfigMap with a sentinel value; during active disk removal the
		// healthy broker loop must skip broker 0 without overwriting its ConfigMap.
		broker0ConfigMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf(brokerConfigTemplate+"-%d", cluster.Name, 0),
				Namespace: cluster.Namespace,
				Labels:    brokerTestLabels(cluster.Name, "0"),
			},
			Data: map[string]string{"broker-config": "sentinel-unchanged"},
		}
		failedPod1 := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-1-failed", Namespace: cluster.Namespace, Labels: brokerTestLabels(cluster.Name, "1")},
			Status:     corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
		}
		setClusterControllerOwnerRef(failedPod1, cluster)

		c := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(cluster).
			WithObjects(
				cluster,
				makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0"),
				makeBoundTestPVC(t, cluster, "test-cluster-0-storage-1", "0", "/kafka-logs-1"),
				makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0"),
				broker0ConfigMap,
				healthyPod0,
				failedPod1,
			).Build()

		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		r := New(c, c, cluster, &kafkaclient.MockedProvider{})
		err := r.Reconcile(logr.Discard())
		require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{})

		var got corev1.Pod
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(failedPod1), &got)),
			"evicted broker 1 must be deleted even while broker 0 is draining a disk")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(healthyPod0), &got),
			"healthy broker 0 must not be restarted during its disk removal")
		var gotCM corev1.ConfigMap
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(broker0ConfigMap), &gotCM))
		require.Equal(t, "sentinel-unchanged", gotCM.Data["broker-config"],
			"healthy broker 0 ConfigMap must not be overwritten during active disk removal")
	})

	t.Run("recreates missing broker 1 while broker 0 drains a disk", func(t *testing.T) {
		t.Parallel()
		scheme := newKafkaTestScheme(t)

		cluster := buildCluster()
		healthyPod0 := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-0-running", Namespace: cluster.Namespace, Labels: brokerTestLabels(cluster.Name, "0")},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "kafka", Image: "kafka:3.9.0"}}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		}
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(healthyPod0))

		c := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(cluster).
			WithObjects(
				cluster,
				makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0"),
				makeBoundTestPVC(t, cluster, "test-cluster-0-storage-1", "0", "/kafka-logs-1"),
				makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0"),
				healthyPod0,
			).Build()

		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		r := New(c, c, cluster, &kafkaclient.MockedProvider{})
		err := r.Reconcile(logr.Discard())
		require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{})

		var broker1Pods corev1.PodList
		require.NoError(t, c.List(ctx, &broker1Pods, client.InNamespace(cluster.Namespace), client.MatchingLabels(brokerTestLabels(cluster.Name, "1"))))
		require.Len(t, broker1Pods.Items, 1, "missing broker 1 pod must be recreated while broker 0 drains a disk")

		var got0 corev1.Pod
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(healthyPod0), &got0))
	})
}

func TestReconcileDiskRemovalDoesNotRestartPodThatStartedBetweenReads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := newKafkaTestScheme(t)

	cluster := newRecoveryTestCluster(0)
	cluster.Spec.Brokers[0].BrokerConfig.Resources = &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
	}
	setVolumeState(cluster, "0", "/kafka-logs-1", v1beta1.GracefulDiskRemovalRunning)

	pod0 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "test-cluster-0-pending",
			Namespace:       cluster.Namespace,
			UID:             types.UID("pod-0-uid"),
			Labels:          brokerTestLabels(cluster.Name, "0"),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, v1beta1.GroupVersion.WithKind("KafkaCluster"))},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "kafka",
				Image: "kafka:3.9.0",
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("15")},
				},
			}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(pod0))

	transitioned := false
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(
			cluster,
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0"),
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-1", "0", "/kafka-logs-1"),
			pod0,
		).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if err := cl.List(ctx, list, opts...); err != nil {
					return err
				}
				podList, ok := list.(*corev1.PodList)
				if !ok || len(podList.Items) != 1 {
					return nil
				}
				listOpts := &client.ListOptions{}
				for _, opt := range opts {
					opt.ApplyToList(listOpts)
				}
				// Simulate pod 0 starting between the initial cluster-wide Pod list and reconcileKafkaPod's per-broker list.
				if listOpts.LabelSelector != nil && strings.Contains(listOpts.LabelSelector.String(), v1beta1.BrokerIdLabelKey+"=0") {
					transitioned = true
					podList.Items[0].Spec.NodeName = "node-1"
					podList.Items[0].Status.Phase = corev1.PodRunning
				}
				return nil
			},
		}).Build()

	provider := &kafkaclient.MockedProvider{}
	kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
	require.NoError(t, err)
	provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	r := New(c, c, cluster, provider)
	err = r.Reconcile(logr.Discard())
	require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{})
	require.True(t, transitioned, "interceptor must simulate pod 0 transitioning to Running before reconcileKafkaPod")

	var got corev1.Pod
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod0), &got),
		"pod 0 that started Running between reads must NOT be deleted during active disk removal")
	var updatedCluster v1beta1.KafkaCluster
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &updatedCluster))
	require.Equal(t, v1beta1.KafkaClusterRunning, updatedCluster.Status.State)
}

func TestReconcileUnschedulableConfigOutOfSyncDoesNotBlockFailedOrObsoleteBrokerRecovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := newKafkaTestScheme(t)

	cluster := newRecoveryTestCluster(0, 1, 2)
	for i := range cluster.Spec.Brokers {
		cluster.Spec.Brokers[i].BrokerConfig.StorageConfigs = nil
	}
	cluster.Status.State = v1beta1.KafkaClusterRollingUpgrading
	bs0 := cluster.Status.BrokersState["0"]
	bs0.ConfigurationState = v1beta1.ConfigOutOfSync
	cluster.Status.BrokersState["0"] = bs0

	// Build exact desired pod for broker-0 so its spec is unchanged (non-obsolete Pending with ConfigOutOfSync).
	tmpReconciler := New(nil, nil, cluster, &kafkaclient.MockedProvider{})
	broker0Cfg, err := cluster.Spec.Brokers[0].GetBrokerConfig(cluster.Spec)
	require.NoError(t, err)
	pendingPod0 := tmpReconciler.pod(0, broker0Cfg, nil, -1, cluster.Spec.HeadlessServiceEnabled, false, logr.Discard()).(*corev1.Pod)
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(pendingPod0))
	pendingPod0.Name = "test-cluster-0-pending"
	pendingPod0.UID = types.UID("pod-0-uid")
	pendingPod0.Status = corev1.PodStatus{Phase: corev1.PodPending}

	failedPod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-1-failed", Namespace: cluster.Namespace, UID: types.UID("pod-1-uid"), Labels: brokerTestLabels(cluster.Name, "1")},
		Status:     corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
	}
	setClusterControllerOwnerRef(failedPod1, cluster)

	obsoletePendingPod2 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-2-pending", Namespace: cluster.Namespace, UID: types.UID("pod-2-uid"), Labels: brokerTestLabels(cluster.Name, "2")},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "kafka", Image: "kafka:bad-image"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodPending},
	}
	setClusterControllerOwnerRef(obsoletePendingPod2, cluster)
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(obsoletePendingPod2))

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(cluster, pendingPod0, failedPod1, obsoletePendingPod2).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
	require.NoError(t, err)
	mockedProvider := &kafkaclient.MockedProvider{}
	mockedProvider.On("NewFromCluster", c, mock.Anything).Return(kafkaClient, closeClient, errors.New("brokers unreachable"))

	r := New(c, c, cluster, mockedProvider)
	err = r.Reconcile(logr.Discard())
	require.ErrorAs(t, err, &errorfactory.ReconcileRollingUpgrade{})

	// Both failed broker-1 and obsolete Pending broker-2 must be deleted before broker-0's
	// rolling-upgrade wait stops the loop; non-obsolete Pending broker-0 remains untouched.
	var got corev1.Pod
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(failedPod1), &got)))
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(obsoletePendingPod2), &got)))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pendingPod0), &got))
}

func TestReconcilePersistsKRaftBootstrapBeforeBrokerBackoff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := newKafkaTestScheme(t)

	cluster := newRecoveryTestCluster(0, 1)
	cluster.Spec.KRaftMode = true
	cluster.Spec.ReadOnlyConfig = "kraft.dynamicControllerQuorum.enabled=true"
	cluster.Spec.ListenersConfig.InternalListeners = append(cluster.Spec.ListenersConfig.InternalListeners, v1beta1.InternalListenerConfig{
		CommonListenerSpec: v1beta1.CommonListenerSpec{
			Name:          "controller",
			Type:          "plaintext",
			ContainerPort: 29093,
		},
		UsedForControllerCommunication: true,
	})
	for i := range cluster.Spec.Brokers {
		cluster.Spec.Brokers[i].BrokerConfig.Image = "kafka:4.1.0"
		cluster.Spec.Brokers[i].BrokerConfig.Roles = []string{v1beta1.ControllerNodeProcessRole}
		cluster.Spec.Brokers[i].BrokerConfig.StorageConfigs = nil
	}
	cluster.Status.ClusterID = "kraft-cluster-id"
	cluster.Status.KRaftDynamicQuorumBootstrapped = false
	bs1 := cluster.Status.BrokersState["1"]
	bs1.Version = "4.1.0"
	bs1.Image = "kafka:4.1.0"
	cluster.Status.BrokersState["1"] = bs1

	failedController0 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-0-failed",
			Namespace: cluster.Namespace,
			UID:       types.UID("ctrl-0-uid-2"),
			Labels:    brokerTestLabels(cluster.Name, "0"),
		},
		Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "OOMKilled"},
	}
	readyController1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-1-ready",
			Namespace: cluster.Namespace,
			Labels:    brokerTestLabels(cluster.Name, "1"),
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{{
				Type:   corev1.PodReady,
				Status: corev1.ConditionTrue,
			}},
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(cluster, failedController0, readyController1).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	now := time.Unix(1000, 0)
	backoff := NewPodRecoveryBackoff()
	backoff.now = func() time.Time { return now }

	provider := &kafkaclient.MockedProvider{}
	kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
	require.NoError(t, err)
	provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)

	r := New(c, c, cluster, provider).WithPodRecoveryBackoff(backoff)
	// Match desired pod specs so neither pod triggers a spec-change reset or rolling upgrade,
	// and pre-record a prior failure so controller-0 hits BrokerRecoveryBackoff.
	desiredPod0 := r.pod(0, cluster.Spec.Brokers[0].BrokerConfig, nil, -1, cluster.Spec.HeadlessServiceEnabled, false, logr.Discard()).(*corev1.Pod)
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(desiredPod0))
	failedController0.Labels = desiredPod0.Labels
	failedController0.OwnerReferences = desiredPod0.OwnerReferences
	failedController0.Spec = desiredPod0.Spec
	failedController0.Annotations = desiredPod0.Annotations
	require.NoError(t, c.Update(ctx, failedController0))
	desiredPod1 := r.pod(1, cluster.Spec.Brokers[1].BrokerConfig, nil, -1, cluster.Spec.HeadlessServiceEnabled, false, logr.Discard()).(*corev1.Pod)
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(desiredPod1))
	readyController1.Labels = desiredPod1.Labels
	readyController1.OwnerReferences = desiredPod1.OwnerReferences
	readyController1.Spec = desiredPod1.Spec
	readyController1.Annotations = desiredPod1.Annotations
	require.NoError(t, c.Update(ctx, readyController1))
	backoff.AllowDelete(brokerRecoveryKey(cluster.Namespace, cluster.Name, cluster.UID, "0"), types.UID("ctrl-0-uid-1"))

	err = r.Reconcile(logr.Discard())
	var backoffErr errorfactory.BrokerRecoveryBackoff
	require.ErrorAs(t, err, &backoffErr)

	// Even though Reconcile returned early on broker recovery backoff, KRaftDynamicQuorumBootstrapped must be persisted.
	stored := &v1beta1.KafkaCluster{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), stored))
	require.True(t, stored.Status.KRaftDynamicQuorumBootstrapped)
}

func TestReconcileKafkaPodDeletesFailedPodWhenRackAwarenessNodeDeleted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := newKafkaTestScheme(t)

	cluster := newRecoveryTestCluster(0)
	cluster.Spec.RackAwareness = &v1beta1.RackAwareness{Labels: []string{"topology.kubernetes.io/zone"}}

	failedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-0-failed",
			Namespace: cluster.Namespace,
			UID:       types.UID("pod-0-uid"),
			Labels:    brokerTestLabels(cluster.Name, "0"),
		},
		Spec: corev1.PodSpec{
			NodeName:   "deleted-node",
			Containers: []corev1.Container{{Name: "kafka", Image: "kafka:3.9.0"}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
	}
	setClusterControllerOwnerRef(failedPod, cluster)
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(failedPod))

	desiredPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "test-cluster-0-",
			Namespace:    cluster.Namespace,
			Labels:       brokerTestLabels(cluster.Name, "0"),
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "kafka", Image: "kafka:3.9.0"}},
		},
	}

	// Node "deleted-node" is intentionally absent from the fake client.
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(cluster, failedPod).Build()

	r := New(c, c, cluster, &kafkaclient.MockedProvider{})
	err := r.reconcileKafkaPod(logr.Discard(), desiredPod, cluster.Spec.Brokers[0].BrokerConfig, false)
	require.NoError(t, err)

	var got corev1.Pod
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(failedPod), &got)),
		"failed pod on a deleted node must still be deleted when RackAwareness is configured")
}

func TestReconcileKafkaPodPreservesNewerVolumeStatesOnStatusConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := newKafkaTestScheme(t)

	cluster := newRecoveryTestCluster(0)
	cluster.Status.CruiseControlTopicStatus = v1beta1.CruiseControlTopicReady
	bs0 := cluster.Status.BrokersState["0"]
	bs0.GracefulActionState.CruiseControlState = v1beta1.GracefulUpscaleRunning
	cluster.Status.BrokersState["0"] = bs0
	setVolumeState(cluster, "0", "/kafka-logs-1", v1beta1.GracefulDiskRebalanceSucceeded)

	conflictInjected := false
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(cluster).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				kc, ok := obj.(*v1beta1.KafkaCluster)
				if ok && !conflictInjected && kc.Status.BrokersState["0"].GracefulActionState.CruiseControlState == v1beta1.GracefulUpscaleRequired {
					conflictInjected = true
					// Simulate a concurrent writer advancing VolumeStates on the API server before returning 409 Conflict.
					latest := &v1beta1.KafkaCluster{}
					if err := cl.Get(ctx, client.ObjectKeyFromObject(kc), latest); err != nil {
						return err
					}
					bs := latest.Status.BrokersState["0"]
					bs.GracefulActionState.VolumeStates = map[string]v1beta1.VolumeState{
						"/kafka-logs-1": {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRunning},
					}
					latest.Status.BrokersState["0"] = bs
					if err := cl.Status().Update(ctx, latest); err != nil {
						return err
					}
					return apierrors.NewConflict(v1beta1.GroupVersion.WithResource("kafkaclusters").GroupResource(), kc.Name, errors.New("concurrent volume state update"))
				}
				return cl.Status().Update(ctx, obj, opts...)
			},
		}).Build()

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	desiredPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "test-cluster-0-",
			Namespace:    cluster.Namespace,
			Labels:       brokerTestLabels(cluster.Name, "0"),
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "kafka", Image: "kafka:3.9.0"}},
		},
	}

	r := New(c, c, cluster, &kafkaclient.MockedProvider{})
	require.NoError(t, r.reconcileKafkaPod(logr.Discard(), desiredPod, cluster.Spec.Brokers[0].BrokerConfig, false))
	require.True(t, conflictInjected, "expected 409 Conflict to be injected during GracefulActionState status update")

	stored := &v1beta1.KafkaCluster{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), stored))
	gotState := stored.Status.BrokersState["0"].GracefulActionState
	require.Equal(t, v1beta1.GracefulUpscaleRequired, gotState.CruiseControlState)
	require.Equal(t, v1beta1.GracefulDiskRemovalRunning, gotState.VolumeStates["/kafka-logs-1"].CruiseControlVolumeState,
		"reconcileKafkaPod retry after 409 Conflict must preserve newer server VolumeStates")
}

func TestReconcileDiskRemovalTakesPrecedenceOverRecoveryBackoff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := newKafkaTestScheme(t)

	cluster := newRecoveryTestCluster(0, 1)
	setVolumeState(cluster, "0", "/kafka-logs-1", v1beta1.GracefulDiskRemovalRunning)

	healthyPod0 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-0-running", Namespace: cluster.Namespace, Labels: brokerTestLabels(cluster.Name, "0")},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "kafka", Image: "kafka:3.9.0"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(healthyPod0))
	failedPod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-1-failed", Namespace: cluster.Namespace, UID: types.UID("pod-1-uid-2"), Labels: brokerTestLabels(cluster.Name, "1")},
		Status:     corev1.PodStatus{Phase: corev1.PodFailed, Reason: "OOMKilled"},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(
			cluster,
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0"),
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-1", "0", "/kafka-logs-1"),
			makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0"),
			healthyPod0,
			failedPod1,
		).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	now := time.Unix(1000, 0)
	backoff := NewPodRecoveryBackoff()
	backoff.now = func() time.Time { return now }

	r := New(c, c, cluster, &kafkaclient.MockedProvider{}).WithPodRecoveryBackoff(backoff)
	// Match desired pod spec for broker 1 so it hits recovery backoff instead of spec-change reset.
	desiredPod1 := r.pod(1, cluster.Spec.Brokers[1].BrokerConfig, []corev1.PersistentVolumeClaim{
		*makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0"),
	}, -1, cluster.Spec.HeadlessServiceEnabled, false, logr.Discard()).(*corev1.Pod)
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(desiredPod1))
	failedPod1.Labels = desiredPod1.Labels
	failedPod1.OwnerReferences = desiredPod1.OwnerReferences
	failedPod1.Spec = desiredPod1.Spec
	failedPod1.Annotations = desiredPod1.Annotations
	require.NoError(t, c.Update(ctx, failedPod1))
	backoff.AllowDelete(brokerRecoveryKey(cluster.Namespace, cluster.Name, cluster.UID, "1"), types.UID("pod-1-uid-1"))

	err := r.Reconcile(logr.Discard())
	require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{},
		"active disk removal must still return CruiseControlTaskRunning even when another broker is in recovery backoff")
	var backoffErr errorfactory.BrokerRecoveryBackoff
	require.ErrorAs(t, err, &backoffErr,
		"active disk removal must preserve BrokerRecoveryBackoff so the controller requeues at the shorter backoff delay")
	require.Equal(t, 10*time.Second, backoffErr.RequeueAfter)

	// Failed broker 1 was held back by recovery backoff and not deleted yet.
	var got corev1.Pod
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(failedPod1), &got))
}

func TestReconcileRackAwarenessNewBrokerDuringDiskRemovalGetsConfigMap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := newKafkaTestScheme(t)

	cluster := newRecoveryTestCluster(0, 1)
	cluster.Spec.RackAwareness = &v1beta1.RackAwareness{Labels: []string{"topology.kubernetes.io/zone"}}
	bs0 := cluster.Status.BrokersState["0"]
	bs0.RackAwarenessState = "az-0"
	cluster.Status.BrokersState["0"] = bs0
	setVolumeState(cluster, "0", "/kafka-logs-1", v1beta1.GracefulDiskRemovalRunning)
	bs1 := cluster.Status.BrokersState["1"]
	bs1.GracefulActionState = v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleRequired}
	cluster.Status.BrokersState["1"] = bs1

	healthyPod0 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-0-running", Namespace: cluster.Namespace, Labels: brokerTestLabels(cluster.Name, "0")},
		Spec:       corev1.PodSpec{NodeName: "node-0", Containers: []corev1.Container{{Name: "kafka", Image: "kafka:3.9.0"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	setClusterControllerOwnerRef(healthyPod0, cluster)
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(healthyPod0))
	node0 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-0", Labels: map[string]string{"topology.kubernetes.io/zone": "az-0"}},
	}
	node1 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1", Labels: map[string]string{"topology.kubernetes.io/zone": "az-1"}},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(
			cluster,
			node0,
			node1,
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0"),
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-1", "0", "/kafka-logs-1"),
			makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0"),
			healthyPod0,
		).Build()

	reconcilePass := func() {
		t.Helper()
		latest := &v1beta1.KafkaCluster{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), latest))
		r := New(c, c, latest, &kafkaclient.MockedProvider{})
		err := r.Reconcile(logr.Discard())
		require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{})
	}

	// Pass 1: creates broker 1 Pod without a ConfigMap (rack not yet known).
	reconcilePass()
	var broker1Pods corev1.PodList
	require.NoError(t, c.List(ctx, &broker1Pods, client.InNamespace(cluster.Namespace), client.MatchingLabels(brokerTestLabels(cluster.Name, "1"))))
	require.Len(t, broker1Pods.Items, 1)
	var cm1 corev1.ConfigMap
	cm1Key := client.ObjectKey{Namespace: cluster.Namespace, Name: fmt.Sprintf(brokerConfigTemplate+"-%d", cluster.Name, 1)}
	require.True(t, apierrors.IsNotFound(c.Get(ctx, cm1Key, &cm1)))

	// Simulate scheduler assigning broker 1 Pod to node-1 while it remains Pending (waiting on ConfigMap mount).
	pod1 := broker1Pods.Items[0].DeepCopy()
	pod1.Spec.NodeName = "node-1"
	require.NoError(t, c.Update(ctx, pod1))
	pod1.Status.Phase = corev1.PodPending
	require.NoError(t, c.Status().Update(ctx, pod1))

	// Pass 2: records broker 1 RackAwarenessState from node-1 despite active disk removal.
	reconcilePass()
	var updatedCluster v1beta1.KafkaCluster
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &updatedCluster))
	require.Equal(t, v1beta1.RackAwarenessState("broker.rack=az-1\n"), updatedCluster.Status.BrokersState["1"].RackAwarenessState)

	// Pass 3: creates broker 1 ConfigMap while disk removal is still pending, leaving healthy broker 0 untouched.
	reconcilePass()
	require.NoError(t, c.Get(ctx, cm1Key, &cm1), "broker 1 ConfigMap must be created while disk removal is pending")
	var gotPod0 corev1.Pod
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(healthyPod0), &gotPod0), "healthy broker 0 pod must remain untouched")
}

func TestReconcileTaintedNeverScheduledPendingBrokerPodReplaced(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := newKafkaTestScheme(t)

	cluster := newRecoveryTestCluster(0)
	cluster.Spec.TaintedBrokersSelector = &metav1.LabelSelector{
		MatchLabels: map[string]string{"tainted": "true"},
	}

	desiredPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-0-pending",
			Namespace: cluster.Namespace,
			Labels:    brokerTestLabels(cluster.Name, "0"),
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "kafka", Image: "kafka:3.9.0"}}},
	}
	currentPod := desiredPod.DeepCopy()
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(currentPod))
	// Live pod gets tainted label without any CR spec change, and is unscheduled Pending (filling its own restart slot).
	currentPod.Labels["tainted"] = "true"
	currentPod.UID = types.UID("tainted-pending-uid")
	currentPod.ResourceVersion = "42"
	currentPod.Status.Phase = corev1.PodPending
	setClusterControllerOwnerRef(currentPod, cluster)

	var deletePreconditions *metav1.Preconditions
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(cluster, currentPod).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				delOpts := &client.DeleteOptions{}
				for _, opt := range opts {
					opt.ApplyToDelete(delOpts)
				}
				deletePreconditions = delOpts.Preconditions
				return cl.Delete(ctx, obj, opts...)
			},
		}).Build()

	r := New(c, c, cluster, &kafkaclient.MockedProvider{})
	require.NoError(t, r.reconcileBrokerPodUpdate(logr.Discard(), desiredPod, currentPod, reflect.TypeOf(desiredPod), false))

	var got corev1.Pod
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(currentPod), &got)),
		"tainted never-scheduled Pending pod must be replaced even when unchanged and filling its own restart slot")
	require.NotNil(t, deletePreconditions)
	require.NotNil(t, deletePreconditions.UID)
	require.Equal(t, currentPod.UID, *deletePreconditions.UID)
	require.NotNil(t, deletePreconditions.ResourceVersion)
	require.Equal(t, currentPod.ResourceVersion, *deletePreconditions.ResourceVersion)
}

func TestReconcilePendingPodWithRunningSidecarAndImagePullBackOffKafkaReplaced(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := newKafkaTestScheme(t)

	cluster := newRecoveryTestCluster(0)
	cluster.Spec.Brokers[0].BrokerConfig.Image = "kafka:good"

	oldPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-0-pending",
			Namespace: cluster.Namespace,
			Labels:    brokerTestLabels(cluster.Name, "0"),
		},
		Spec: corev1.PodSpec{
			NodeName: "node-1",
			Containers: []corev1.Container{
				{Name: "kafka", Image: "kafka:bad"},
				{Name: "sidecar", Image: "sidecar:v1"},
			},
		},
	}
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(oldPod))
	startedTrue := true
	oldPod.UID = types.UID("sidecar-running-uid")
	oldPod.ResourceVersion = "9"
	oldPod.Status = corev1.PodStatus{
		Phase: corev1.PodPending,
		ContainerStatuses: []corev1.ContainerStatus{
			{
				Name:    "sidecar",
				Started: &startedTrue,
				State:   corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			},
			{
				Name:  "kafka",
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}},
			},
		},
	}
	setClusterControllerOwnerRef(oldPod, cluster)

	desiredPod := oldPod.DeepCopy()
	desiredPod.Annotations = nil
	desiredPod.Spec.NodeName = ""
	desiredPod.Spec.Containers[0].Image = "kafka:good"

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(cluster, oldPod).Build()

	r := New(c, c, cluster, &kafkaclient.MockedProvider{})
	require.NoError(t, r.reconcileBrokerPodUpdate(logr.Discard(), desiredPod, oldPod, reflect.TypeOf(desiredPod), false))

	var got corev1.Pod
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(oldPod), &got)),
		"Pending pod with running regular sidecar and ImagePullBackOff kafka container must be replaced after image fix")
}

func TestReconcileDiskRemovalRecreatesMissingBrokerWithRebalancingDisk(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := newKafkaTestScheme(t)

	cluster := newRecoveryTestCluster(0, 1)
	setVolumeState(cluster, "0", "/kafka-logs-1", v1beta1.GracefulDiskRemovalRunning)
	setVolumeState(cluster, "1", "/kafka-logs-0", v1beta1.GracefulDiskRebalanceRunning)

	healthyPod0 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-0-running", Namespace: cluster.Namespace, Labels: brokerTestLabels(cluster.Name, "0")},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "kafka", Image: "kafka:3.9.0"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	setClusterControllerOwnerRef(healthyPod0, cluster)
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(healthyPod0))

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(
			cluster,
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0"),
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-1", "0", "/kafka-logs-1"),
			makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0"),
			healthyPod0,
		).Build()

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	r := New(c, c, cluster, &kafkaclient.MockedProvider{})
	err := r.Reconcile(logr.Discard())
	require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{})

	var broker1Pods corev1.PodList
	require.NoError(t, c.List(ctx, &broker1Pods, client.InNamespace(cluster.Namespace), client.MatchingLabels(brokerTestLabels(cluster.Name, "1"))))
	require.Len(t, broker1Pods.Items, 1, "missing broker 1 with rebalancing disk must be recreated during disk removal")
	var got0 corev1.Pod
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(healthyPod0), &got0))
}

func TestReconcileDiskRemovalRebuildsMissingConfigMapAndMountsDrainingPVC(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := newKafkaTestScheme(t)

	cluster := newRecoveryTestCluster(0)
	setVolumeState(cluster, "0", "/kafka-logs-1", v1beta1.GracefulDiskRemovalRunning)

	// No existing ConfigMap and no broker 0 Pod: full Reconcile must rebuild ConfigMap with draining log.dir AND mount draining PVC.
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(
			cluster,
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0-aaa", "0", "/kafka-logs-0"),
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-1-bbb", "0", "/kafka-logs-1"),
		).Build()

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	r := New(c, c, cluster, &kafkaclient.MockedProvider{})
	err := r.Reconcile(logr.Discard())
	require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{})

	// Verify recreated Pod mounts both the desired PVC and the draining PVC.
	var pods corev1.PodList
	require.NoError(t, c.List(ctx, &pods, client.InNamespace(cluster.Namespace), client.MatchingLabels(brokerTestLabels(cluster.Name, "0"))))
	require.Len(t, pods.Items, 1)
	var claimNames []string
	for _, v := range pods.Items[0].Spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			claimNames = append(claimNames, v.PersistentVolumeClaim.ClaimName)
		}
	}
	require.Contains(t, claimNames, "test-cluster-0-storage-0-aaa")
	require.Contains(t, claimNames, "test-cluster-0-storage-1-bbb")

	// Verify rebuilt ConfigMap includes the draining disk in log.dirs.
	var cm corev1.ConfigMap
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: fmt.Sprintf(brokerConfigTemplate+"-%d", cluster.Name, 0)}, &cm))
	require.Contains(t, cm.Data["broker-config"], "log.dirs=/kafka-logs-0/kafka,/kafka-logs-1/kafka")
}

func TestReconcileUnreadableLastAppliedFallbackRecoversUnscheduledPodWithRemovedPVCOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	buildEnv := func(t *testing.T, currentClaim, desiredClaim string) (client.Client, *Reconciler, *corev1.Pod, *corev1.Pod, **metav1.Preconditions) {
		t.Helper()
		scheme := newKafkaTestScheme(t)

		cluster := newRecoveryTestCluster(0)

		currentPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "test-cluster-0-pending",
				Namespace:       cluster.Namespace,
				UID:             types.UID("corrupt-ann-uid"),
				ResourceVersion: "77",
				Labels:          brokerTestLabels(cluster.Name, "0"),
				Annotations:     map[string]string{patch.LastAppliedConfig: "{invalid-json"},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "kafka", Image: "kafka:3.9.0"}},
				Volumes: []corev1.Volume{{
					Name: "data",
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: currentClaim},
					},
				}},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
				Conditions: []corev1.PodCondition{{
					Type:   corev1.PodScheduled,
					Status: corev1.ConditionFalse,
					Reason: corev1.PodReasonUnschedulable,
				}},
			},
		}
		setClusterControllerOwnerRef(currentPod, cluster)

		desiredPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-0-pending",
				Namespace: cluster.Namespace,
				Labels:    brokerTestLabels(cluster.Name, "0"),
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "kafka", Image: "kafka:3.9.0"}},
				Volumes: []corev1.Volume{{
					Name: "data",
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: desiredClaim},
					},
				}},
			},
		}

		var precond *metav1.Preconditions
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(cluster).
			WithObjects(cluster, currentPod).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					delOpts := &client.DeleteOptions{}
					for _, opt := range opts {
						opt.ApplyToDelete(delOpts)
					}
					precond = delOpts.Preconditions
					return cl.Delete(ctx, obj, opts...)
				},
			}).Build()
		return c, New(c, c, cluster, &kafkaclient.MockedProvider{}), currentPod, desiredPod, &precond
	}

	t.Run("recovers unscheduled pod referencing removed PVC with delete preconditions when last-applied is unreadable", func(t *testing.T) {
		t.Parallel()
		c, r, currentPod, desiredPod, precondPtr := buildEnv(t, "old-removed-pvc", "new-desired-pvc")
		require.NoError(t, r.reconcileBrokerPodUpdate(logr.Discard(), desiredPod, currentPod, reflect.TypeOf(desiredPod), false))

		var got corev1.Pod
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(currentPod), &got)))
		require.NotNil(t, *precondPtr)
		require.Equal(t, currentPod.UID, *(*precondPtr).UID)
		require.Equal(t, currentPod.ResourceVersion, *(*precondPtr).ResourceVersion)
	})

	t.Run("does not blanket-recover pod with unreadable last-applied when PVCs still match", func(t *testing.T) {
		t.Parallel()
		c, r, currentPod, desiredPod, _ := buildEnv(t, "same-pvc", "same-pvc")
		err := r.reconcileBrokerPodUpdate(logr.Discard(), desiredPod, currentPod, reflect.TypeOf(desiredPod), false)
		require.ErrorAs(t, err, &errorfactory.ReconcileRollingUpgrade{})

		var got corev1.Pod
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(currentPod), &got))
	})
}

func TestReconcileScheduledPendingPodRecoveryGracePeriodAndEvidence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	scheduledAt := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	setupPod := func(t *testing.T, nodeName, waitingReason string, now time.Time) (client.Client, *Reconciler, *v1beta1.KafkaCluster, *corev1.Pod, *corev1.Pod) {
		t.Helper()
		scheme := newKafkaTestScheme(t)

		cluster := newRecoveryTestCluster(0)
		cluster.Spec.RollingUpgradeConfig.ConcurrentBrokerRestartCountPerRack = 2
		cluster.Spec.Brokers[0].BrokerConfig.Image = "kafka:v2"

		currentPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "test-cluster-0-pending",
				Namespace:         cluster.Namespace,
				UID:               types.UID("sched-pending-uid"),
				ResourceVersion:   "12",
				CreationTimestamp: metav1.NewTime(scheduledAt),
				Labels:            brokerTestLabels(cluster.Name, "0"),
			},
			Spec: corev1.PodSpec{
				NodeName:   nodeName,
				Containers: []corev1.Container{{Name: "kafka", Image: "kafka:v1"}},
			},
		}
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(currentPod))
		currentPod.Status.Phase = corev1.PodPending
		if nodeName != "" {
			currentPod.Status.Conditions = []corev1.PodCondition{{
				Type:               corev1.PodScheduled,
				Status:             corev1.ConditionTrue,
				LastTransitionTime: metav1.NewTime(scheduledAt),
			}}
		}
		if waitingReason != "" {
			currentPod.Status.ContainerStatuses = []corev1.ContainerStatus{{
				Name:  "kafka",
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: waitingReason}},
			}}
		}
		setClusterControllerOwnerRef(currentPod, cluster)

		desiredPod := currentPod.DeepCopy()
		desiredPod.Annotations = nil
		desiredPod.Spec.NodeName = ""
		desiredPod.Spec.Containers[0].Image = "kafka:v2"

		c := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(cluster).
			WithObjects(cluster, currentPod).Build()
		r := New(c, c, cluster, &kafkaclient.MockedProvider{})
		r.now = func() time.Time { return now }
		return c, r, cluster, currentPod, desiredPod
	}

	t.Run("scheduled Pending pod in ContainerCreating under 1m is NOT deleted and requeues for remaining grace", func(t *testing.T) {
		t.Parallel()
		c, r, cluster, currentPod, desiredPod := setupPod(t, "node-1", "ContainerCreating", scheduledAt.Add(20*time.Second))

		err := r.reconcileBrokerPodUpdate(logr.Discard(), desiredPod, currentPod, reflect.TypeOf(desiredPod), false)
		var backoffErr errorfactory.BrokerRecoveryBackoff
		require.ErrorAs(t, err, &backoffErr)
		require.Equal(t, 40*time.Second, backoffErr.RequeueAfter)

		var got corev1.Pod
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(currentPod), &got),
			"scheduled Pending pod still in ContainerCreating grace period must not be deleted")
		var gotCluster v1beta1.KafkaCluster
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &gotCluster))
		require.Equal(t, v1beta1.KafkaClusterRunning, gotCluster.Status.State)
	})

	t.Run("scheduled Pending pod in ContainerCreating at or past 1m IS deleted", func(t *testing.T) {
		t.Parallel()
		c, r, _, currentPod, desiredPod := setupPod(t, "node-1", "ContainerCreating", scheduledAt.Add(61*time.Second))

		require.NoError(t, r.reconcileBrokerPodUpdate(logr.Discard(), desiredPod, currentPod, reflect.TypeOf(desiredPod), false))
		var got corev1.Pod
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(currentPod), &got)))
	})

	t.Run("scheduled Pending pod with ImagePullBackOff IS deleted immediately", func(t *testing.T) {
		t.Parallel()
		c, r, _, currentPod, desiredPod := setupPod(t, "node-1", "ImagePullBackOff", scheduledAt.Add(5*time.Second))

		require.NoError(t, r.reconcileBrokerPodUpdate(logr.Discard(), desiredPod, currentPod, reflect.TypeOf(desiredPod), false))
		var got corev1.Pod
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(currentPod), &got)))
	})

	t.Run("unscheduled Pending pod IS deleted immediately", func(t *testing.T) {
		t.Parallel()
		c, r, _, currentPod, desiredPod := setupPod(t, "", "", scheduledAt.Add(1*time.Second))

		require.NoError(t, r.reconcileBrokerPodUpdate(logr.Discard(), desiredPod, currentPod, reflect.TypeOf(desiredPod), false))
		var got corev1.Pod
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(currentPod), &got)))
	})

	t.Run("pod created minutes before scheduling waits 1m from PodScheduled transition time", func(t *testing.T) {
		t.Parallel()
		c, r, _, currentPod, desiredPod := setupPod(t, "node-1", "ContainerCreating", scheduledAt.Add(20*time.Second))
		// Pod was created 10m before it was scheduled, so CreationTimestamp alone would have expired the grace window.
		currentPod.CreationTimestamp = metav1.NewTime(scheduledAt.Add(-10 * time.Minute))
		require.NoError(t, c.Update(ctx, currentPod))

		err := r.reconcileBrokerPodUpdate(logr.Discard(), desiredPod, currentPod, reflect.TypeOf(desiredPod), false)
		var backoffErr errorfactory.BrokerRecoveryBackoff
		require.ErrorAs(t, err, &backoffErr)
		require.Equal(t, 40*time.Second, backoffErr.RequeueAfter)

		var got corev1.Pod
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(currentPod), &got),
			"grace window must be anchored to PodScheduled LastTransitionTime, not CreationTimestamp")
	})
}

func TestReconcileSkipsPodDeletionWhenControlledByAnotherOwner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runForeignOwnerCase := func(t *testing.T, phase corev1.PodPhase, desiredImage string, extraLabel string) {
		t.Helper()
		scheme := newKafkaTestScheme(t)

		cluster := newRecoveryTestCluster(0)
		cluster.Spec.Brokers[0].BrokerConfig.Image = desiredImage

		otherCluster := cluster.DeepCopy()
		otherCluster.UID = types.UID("other-cluster-uid")

		foreignPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-0-foreign",
				Namespace: cluster.Namespace,
				UID:       types.UID("foreign-pod-uid"),
				Labels:    brokerTestLabels(cluster.Name, "0"),
			},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "kafka", Image: "kafka:v1"}}},
			Status: corev1.PodStatus{Phase: phase},
		}
		setClusterControllerOwnerRef(foreignPod, otherCluster)
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(foreignPod))

		desiredPod := foreignPod.DeepCopy()
		desiredPod.Annotations = nil
		desiredPod.OwnerReferences = nil
		setClusterControllerOwnerRef(desiredPod, cluster)
		desiredPod.Spec.Containers[0].Image = desiredImage
		if extraLabel != "" {
			// Match last-applied to desiredPod minus extraLabel so classifyBrokerPodUpdate
			// takes the labels-only update path rather than a rolling upgrade.
			lastAppliedBase := desiredPod.DeepCopy()
			require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(lastAppliedBase))
			foreignPod.Annotations = lastAppliedBase.Annotations
			desiredPod.Labels["custom"] = extraLabel
		}

		updateCalled := false
		patchCalled := false
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(cluster).
			WithObjects(cluster, foreignPod).
			WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					updateCalled = true
					return cl.Update(ctx, obj, opts...)
				},
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
					patchCalled = true
					return cl.Patch(ctx, obj, p, opts...)
				},
			}).Build()

		provider := &kafkaclient.MockedProvider{}
		provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(&replicaHealthStub{}, func() {}, nil)

		r := New(c, c, cluster, provider)
		states := r.collectBrokerPodStates([]corev1.Pod{*foreignPod})
		require.Contains(t, states.existing, "0", "foreign-controlled pod must still be recorded as existing")
		require.NotContains(t, states.failed, "0", "foreign-controlled pod must not be marked for recovery")
		if extraLabel != "" {
			require.Equal(t, brokerPodActionUpdateLabels, r.classifyBrokerPodUpdate(logr.Discard(), desiredPod, foreignPod, false).action)
		}
		err := r.reconcileKafkaPod(logr.Discard(), desiredPod, cluster.Spec.Brokers[0].BrokerConfig, false)
		require.Error(t, err)
		require.ErrorContains(t, err, "controlled by another owner")
		require.False(t, updateCalled, "must not update foreign-controlled pod")
		require.False(t, patchCalled, "must not patch foreign-controlled pod")

		var pods corev1.PodList
		require.NoError(t, c.List(ctx, &pods, client.InNamespace(cluster.Namespace), client.MatchingLabels(brokerTestLabels(cluster.Name, "0"))))
		require.Len(t, pods.Items, 1, "must neither delete the foreign-controlled pod nor create a second pod")
		require.Equal(t, foreignPod.Name, pods.Items[0].Name)
		require.NotContains(t, pods.Items[0].Labels, "custom")
	}

	t.Run("recovery path refuses pod owned by same cluster name with different UID", func(t *testing.T) {
		t.Parallel()
		runForeignOwnerCase(t, corev1.PodFailed, "kafka:v1", "")
	})

	t.Run("rolling-upgrade path refuses pod owned by same cluster name with different UID", func(t *testing.T) {
		t.Parallel()
		runForeignOwnerCase(t, corev1.PodRunning, "kafka:v2", "")
	})

	t.Run("label update path refuses pod owned by same cluster name with different UID", func(t *testing.T) {
		t.Parallel()
		runForeignOwnerCase(t, corev1.PodRunning, "kafka:v1", "new-value")
	})
}

func TestReconcileManagesOwnerlessBrokerPods(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("ownerless running pods are replaced through the rolling gate", func(t *testing.T) {
		t.Parallel()
		scheme := newKafkaTestScheme(t)

		cluster := newRecoveryTestCluster(0, 1)
		cluster.Spec.Brokers[0].BrokerConfig.Image = "kafka:v1"
		cluster.Spec.Brokers[1].BrokerConfig.Image = "kafka:v1"

		makeOwnerlessRunningPod := func(brokerID string) *corev1.Pod {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("test-cluster-%s-orphan", brokerID),
					Namespace: cluster.Namespace,
					UID:       types.UID("orphan-pod-" + brokerID),
					Labels:    brokerTestLabels(cluster.Name, brokerID),
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: kafkaContainerName, Image: "kafka:v1"}}},
				Status: corev1.PodStatus{
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			}
			require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(pod))
			return pod
		}
		pod0 := makeOwnerlessRunningPod("0")
		pod1 := makeOwnerlessRunningPod("1")

		desiredPod0 := pod0.DeepCopy()
		desiredPod0.Annotations = nil
		setClusterControllerOwnerRef(desiredPod0, cluster)

		c := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(cluster).
			WithObjects(cluster, pod0, pod1).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		provider := &kafkaclient.MockedProvider{}
		provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(&replicaHealthStub{}, func() {}, nil)

		r := New(c, c, cluster, provider)
		require.NoError(t, r.reconcileKafkaPod(logr.Discard(), desiredPod0, cluster.Spec.Brokers[0].BrokerConfig, false))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pod0), &corev1.Pod{})),
			"ownerless running pod must be replaced through the rolling gate")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod1), &corev1.Pod{}),
			"other broker pod stays untouched during single-broker rolling replacement")
	})

	t.Run("ownerless failed pod is recovered", func(t *testing.T) {
		t.Parallel()
		scheme := newKafkaTestScheme(t)

		cluster := newRecoveryTestCluster(0)
		cluster.Spec.Brokers[0].BrokerConfig.Image = "kafka:v1"

		ownerlessFailed := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-0-orphan-failed",
				Namespace: cluster.Namespace,
				UID:       types.UID("orphan-failed-uid"),
				Labels:    brokerTestLabels(cluster.Name, "0"),
			},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: kafkaContainerName, Image: "kafka:v1"}}},
			Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
		}
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(ownerlessFailed))

		desiredPod0 := ownerlessFailed.DeepCopy()
		desiredPod0.Annotations = nil
		setClusterControllerOwnerRef(desiredPod0, cluster)

		c := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(cluster).
			WithObjects(cluster, ownerlessFailed).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		r := New(c, c, cluster, &kafkaclient.MockedProvider{})
		states := r.collectBrokerPodStates([]corev1.Pod{*ownerlessFailed})
		require.Contains(t, states.failed, "0", "collectBrokerPodStates must include ownerless failed pod")

		require.NoError(t, r.reconcileKafkaPod(logr.Discard(), desiredPod0, cluster.Spec.Brokers[0].BrokerConfig, true))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(ownerlessFailed), &corev1.Pod{})),
			"ownerless failed pod must be deleted for recovery")
	})
}

func TestBrokerPodMutationsUseOptimisticConcurrencyAndRequeueOnConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	makeCluster := func() *v1beta1.KafkaCluster {
		cluster := newRecoveryTestCluster(0)
		cluster.Spec.Brokers[0].BrokerConfig.Image = "kafka:v1"
		return cluster
	}

	makePod := func(cluster *v1beta1.KafkaCluster, phase corev1.PodPhase) *corev1.Pod {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "test-cluster-0-abc",
				Namespace:       cluster.Namespace,
				UID:             types.UID("pod-uid-1"),
				ResourceVersion: "77",
				Labels:          brokerTestLabels(cluster.Name, "0"),
			},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "kafka", Image: "kafka:v1"}}},
			Status: corev1.PodStatus{Phase: phase},
		}
		setClusterControllerOwnerRef(pod, cluster)
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(pod))
		return pod
	}

	t.Run("label-only update uses optimistic lock and maps Conflict to ResourceNotReady", func(t *testing.T) {
		t.Parallel()
		cluster := makeCluster()
		currentPod := makePod(cluster, corev1.PodRunning)
		desiredPod := currentPod.DeepCopy()
		desiredPod.Annotations = nil
		desiredPod.Labels["custom"] = "v2"

		var updatedRV string
		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithObjects(cluster, currentPod).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
					t.Fatal("Patch must not be called for broker pod label update")
					return nil
				},
				Update: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
					updatedRV = obj.GetResourceVersion()
					return apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, obj.GetName(), errors.New("stale resourceVersion"))
				},
			}).Build()

		r := New(c, c, cluster, &kafkaclient.MockedProvider{})
		err := r.reconcileBrokerPodUpdate(logr.Discard(), desiredPod, currentPod, reflect.TypeOf(desiredPod), false)
		require.ErrorAs(t, err, &errorfactory.ResourceNotReady{})
		require.Equal(t, "77", updatedRV, "label update must carry optimistic lock resourceVersion")
	})

	t.Run("failed pod delete passes UID and ResourceVersion preconditions and maps Conflict to ResourceNotReady", func(t *testing.T) {
		t.Parallel()
		cluster := makeCluster()
		currentPod := makePod(cluster, corev1.PodFailed)
		desiredPod := currentPod.DeepCopy()
		desiredPod.Annotations = nil

		mockCtrl := gomock.NewController(t)
		mockClient := mocks.NewMockClient(mockCtrl)
		wantPrecond := client.Preconditions{UID: &currentPod.UID, ResourceVersion: &currentPod.ResourceVersion}
		mockClient.EXPECT().Delete(context.TODO(), currentPod, wantPrecond).Return(
			apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, currentPod.Name, errors.New("pod modified")),
		)

		r := New(mockClient, mockClient, cluster, &kafkaclient.MockedProvider{})
		err := r.reconcileBrokerPodUpdate(logr.Discard(), desiredPod, currentPod, reflect.TypeOf(desiredPod), false)
		require.ErrorAs(t, err, &errorfactory.ResourceNotReady{})
	})

	t.Run("rolling-upgrade delete passes UID and ResourceVersion preconditions and maps Conflict to ResourceNotReady", func(t *testing.T) {
		t.Parallel()
		cluster := makeCluster()
		cluster.Status.State = v1beta1.KafkaClusterRollingUpgrading
		currentPod := makePod(cluster, corev1.PodRunning)
		desiredPod := currentPod.DeepCopy()
		desiredPod.Annotations = nil
		desiredPod.Spec.Containers[0].Image = "kafka:v2"

		mockCtrl := gomock.NewController(t)
		mockClient := mocks.NewMockClient(mockCtrl)
		mockClient.EXPECT().List(
			context.TODO(),
			gomock.AssignableToTypeOf(&corev1.PodList{}),
			gomock.Any(),
			gomock.Any(),
		).DoAndReturn(func(_ context.Context, list *corev1.PodList, _ ...client.ListOption) error {
			list.Items = []corev1.Pod{*currentPod}
			return nil
		})
		wantPrecond := client.Preconditions{UID: &currentPod.UID, ResourceVersion: &currentPod.ResourceVersion}
		mockClient.EXPECT().Delete(context.TODO(), currentPod, wantPrecond).Return(
			apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, currentPod.Name, errors.New("pod modified")),
		)

		provider := &kafkaclient.MockedProvider{}
		provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(&replicaHealthStub{}, func() {}, nil)

		r := New(mockClient, mockClient, cluster, provider)
		err := r.reconcileBrokerPodUpdate(logr.Discard(), desiredPod, currentPod, reflect.TypeOf(desiredPod), false)
		require.ErrorAs(t, err, &errorfactory.ResourceNotReady{})
	})

	t.Run("never-started Pending pod with only a label change is updated in place and NOT deleted", func(t *testing.T) {
		t.Parallel()
		cluster := makeCluster()
		currentPod := makePod(cluster, corev1.PodPending)
		desiredPod := currentPod.DeepCopy()
		desiredPod.Annotations = nil
		desiredPod.Labels["custom"] = "label-only"

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, currentPod).Build()

		r := New(c, c, cluster, &kafkaclient.MockedProvider{})
		require.NoError(t, r.reconcileBrokerPodUpdate(logr.Discard(), desiredPod, currentPod, reflect.TypeOf(desiredPod), false))

		var got corev1.Pod
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(currentPod), &got), "Pending pod with only label change must be updated, not deleted")
		require.Equal(t, "label-only", got.Labels["custom"])
	})
}

func TestLogBrokerPodUpdateReasonAndPendingRecoveryLogs(t *testing.T) {
	t.Parallel()

	t.Run("unchanged failed pod does not log kafka pod spec changed", func(t *testing.T) {
		t.Parallel()
		cluster := newRecoveryTestCluster(0)
		desiredPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "kafka-0-abc", Namespace: cluster.Namespace, Labels: map[string]string{v1beta1.BrokerIdLabelKey: "0"}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "kafka", Image: "kafka:3.9.0"}}},
		}
		setClusterControllerOwnerRef(desiredPod, cluster)
		currentPod := desiredPod.DeepCopy()
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(currentPod))
		currentPod.Status.Phase = corev1.PodFailed

		var logs []string
		logger := funcr.New(func(_, args string) { logs = append(logs, args) }, funcr.Options{})

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithObjects(cluster, currentPod).Build()
		r := New(c, c, cluster, &kafkaclient.MockedProvider{})
		require.NoError(t, r.reconcileBrokerPodUpdate(logger, desiredPod, currentPod, reflect.TypeOf(desiredPod), false))

		joined := strings.Join(logs, "\n")
		require.NotContains(t, joined, "kafka pod spec changed")
	})

	t.Run("logRecoverablePendingBrokerPod omits container waiting messages and keeps reasons and scheduler message", func(t *testing.T) {
		t.Parallel()
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "kafka-0-pending",
				Labels: map[string]string{v1beta1.BrokerIdLabelKey: "0"},
			},
			Spec: corev1.PodSpec{NodeName: "node-1"},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
				Conditions: []corev1.PodCondition{{
					Type:    corev1.PodScheduled,
					Status:  corev1.ConditionFalse,
					Reason:  corev1.PodReasonUnschedulable,
					Message: "0/3 nodes are available: 3 Insufficient memory.",
				}},
				InitContainerStatuses: []corev1.ContainerStatus{{
					Name: "init-cfg",
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
						Reason:  "CreateContainerConfigError",
						Message: "secret-init-waiting-detail",
					}},
				}},
				ContainerStatuses: []corev1.ContainerStatus{{
					Name: "kafka",
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
						Reason:  "ImagePullBackOff",
						Message: "secret-container-waiting-detail",
					}},
				}},
			},
		}

		var logs []string
		logger := funcr.New(func(_, args string) { logs = append(logs, args) }, funcr.Options{})
		logRecoverablePendingBrokerPod(logger, pod)

		joined := strings.Join(logs, "\n")
		require.Contains(t, joined, `"scheduleReason"="Unschedulable"`)
		require.Contains(t, joined, "Insufficient memory")
		require.Contains(t, joined, `"reason"="CreateContainerConfigError"`)
		require.Contains(t, joined, `"reason"="ImagePullBackOff"`)
		require.NotContains(t, joined, "secret-init-waiting-detail")
		require.NotContains(t, joined, "secret-container-waiting-detail")
	})
}

func TestFailedHelperContainerAppliesBackoffAcrossRepeatedPodUIDs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	backoff := NewPodRecoveryBackoffWithClock(func() time.Time { return now })

	cluster := newRecoveryTestCluster(0)
	cluster.Status.State = v1beta1.KafkaClusterRollingUpgrading

	makeFailedHelperPod := func(name string, uid types.UID, image string, labels map[string]string) (*corev1.Pod, *corev1.Pod) {
		podLabels := brokerTestLabels(cluster.Name, "0")
		for k, v := range labels {
			podLabels[k] = v
		}
		desired := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cluster.Namespace, Labels: podLabels},
			Spec: corev1.PodSpec{
				Subdomain:     fmt.Sprintf(kafkautils.HeadlessServiceTemplate, cluster.Name),
				RestartPolicy: corev1.RestartPolicyNever,
				Containers: []corev1.Container{
					{Name: kafkaContainerName, Image: image},
					{Name: "helper", Image: "helper:v1"},
				},
			},
		}
		current := desired.DeepCopy()
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(current))
		current.UID = uid
		setClusterControllerOwnerRef(current, cluster)
		current.Status = corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: kafkaContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
				{Name: "helper", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}}},
			},
		}
		return desired, current
	}

	reconcileWithPod := func(t *testing.T, desired, current *corev1.Pod) (client.Client, error) {
		t.Helper()
		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, current).Build()
		provider := &kafkaclient.MockedProvider{}
		provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(&replicaHealthStub{}, func() {}, nil)
		r := New(c, c, cluster, provider).WithPodRecoveryBackoff(backoff)
		return c, r.reconcileBrokerPodUpdate(logr.Discard(), desired, current, reflect.TypeOf(desired), false)
	}

	// 1. First pod UID with failed helper deletes immediately after rolling-upgrade gates pass.
	desired1, pod1 := makeFailedHelperPod("test-cluster-0-a", "uid-1", "kafka:3.9.0", nil)
	c1, err := reconcileWithPod(t, desired1, pod1)
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(c1.Get(ctx, client.ObjectKeyFromObject(pod1), &corev1.Pod{})))

	// 2. Second pod UID with unchanged spec backs off for 10s without deleting.
	desired2, pod2 := makeFailedHelperPod("test-cluster-0-b", "uid-2", "kafka:3.9.0", nil)
	c2, err := reconcileWithPod(t, desired2, pod2)
	var backoffErr errorfactory.BrokerRecoveryBackoff
	require.ErrorAs(t, err, &backoffErr)
	require.Equal(t, 10*time.Second, backoffErr.RequeueAfter)
	require.NoError(t, c2.Get(ctx, client.ObjectKeyFromObject(pod2), &corev1.Pod{}))

	// 3. After 10s, second pod UID deletes; third pod UID backs off for 20s.
	now = now.Add(10 * time.Second)
	desired2Retry, pod2Retry := makeFailedHelperPod("test-cluster-0-b", "uid-2", "kafka:3.9.0", nil)
	c2Retry, err := reconcileWithPod(t, desired2Retry, pod2Retry)
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(c2Retry.Get(ctx, client.ObjectKeyFromObject(pod2Retry), &corev1.Pod{})))

	desired3, pod3 := makeFailedHelperPod("test-cluster-0-c", "uid-3", "kafka:3.9.0", nil)
	c3, err := reconcileWithPod(t, desired3, pod3)
	require.ErrorAs(t, err, &backoffErr)
	require.Equal(t, 20*time.Second, backoffErr.RequeueAfter)
	require.NoError(t, c3.Get(ctx, client.ObjectKeyFromObject(pod3), &corev1.Pod{}))

	// 4. Spec change bypasses & resets backoff immediately.
	desiredSpecFix, podSpecFix := makeFailedHelperPod("test-cluster-0-c", "uid-3", "kafka:3.9.0", nil)
	desiredSpecFix.Spec.Containers[1].Image = "helper:v2"
	cSpec, err := reconcileWithPod(t, desiredSpecFix, podSpecFix)
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(cSpec.Get(ctx, client.ObjectKeyFromObject(podSpecFix), &corev1.Pod{})))

	// 5. Re-arm backoff, then verify ConfigOutOfSync bypasses & resets backoff immediately.
	desiredArm, podArm := makeFailedHelperPod("test-cluster-0-d", "uid-4", "kafka:3.9.0", nil)
	_, err = reconcileWithPod(t, desiredArm, podArm)
	require.NoError(t, err)
	desiredCheck, podCheck := makeFailedHelperPod("test-cluster-0-e", "uid-5", "kafka:3.9.0", nil)
	_, err = reconcileWithPod(t, desiredCheck, podCheck)
	require.ErrorAs(t, err, &backoffErr)

	cluster.Status.BrokersState["0"] = v1beta1.BrokerState{ConfigurationState: v1beta1.ConfigOutOfSync}
	desiredCfg, podCfg := makeFailedHelperPod("test-cluster-0-e", "uid-5", "kafka:3.9.0", nil)
	cCfg, err := reconcileWithPod(t, desiredCfg, podCfg)
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(cCfg.Get(ctx, client.ObjectKeyFromObject(podCfg), &corev1.Pod{})))
	cluster.Status.BrokersState["0"] = v1beta1.BrokerState{ConfigurationState: v1beta1.ConfigInSync}

	// 6. Re-arm backoff, then verify TaintedBrokersSelector does NOT bypass active backoff.
	desiredArm2, podArm2 := makeFailedHelperPod("test-cluster-0-f", "uid-6", "kafka:3.9.0", map[string]string{"taint": "true"})
	_, err = reconcileWithPod(t, desiredArm2, podArm2)
	require.NoError(t, err)
	desiredCheck2, podCheck2 := makeFailedHelperPod("test-cluster-0-g", "uid-7", "kafka:3.9.0", map[string]string{"taint": "true"})
	_, err = reconcileWithPod(t, desiredCheck2, podCheck2)
	require.ErrorAs(t, err, &backoffErr)

	cluster.Spec.TaintedBrokersSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"taint": "true"}}
	desiredTaint, podTaint := makeFailedHelperPod("test-cluster-0-g", "uid-7", "kafka:3.9.0", map[string]string{"taint": "true"})
	cTaint, err := reconcileWithPod(t, desiredTaint, podTaint)
	require.ErrorAs(t, err, &backoffErr)
	require.NoError(t, cTaint.Get(ctx, client.ObjectKeyFromObject(podTaint), &corev1.Pod{}))

	now = now.Add(backoffErr.RequeueAfter)
	desiredTaintAfter, podTaintAfter := makeFailedHelperPod("test-cluster-0-g", "uid-7", "kafka:3.9.0", map[string]string{"taint": "true"})
	cTaintAfter, err := reconcileWithPod(t, desiredTaintAfter, podTaintAfter)
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(cTaintAfter.Get(ctx, client.ObjectKeyFromObject(podTaintAfter), &corev1.Pod{})))
	cluster.Spec.TaintedBrokersSelector = nil

	// 7. Terminating pod with failed helper is not re-deleted and does not charge backoff.
	clusterTerm := cluster.DeepCopy()
	clusterTerm.Spec.RollingUpgradeConfig.ConcurrentBrokerRestartCountPerRack = 2
	clusterTerm.Spec.CruiseControlConfig.Config = "hard.goals=com.linkedin.kafka.cruisecontrol.analyzer.goals.RackAwareDistributionGoal"
	desiredTerm, podTerm := makeFailedHelperPod("test-cluster-0-h", "uid-8", "kafka:3.9.0", nil)
	delTime := metav1.NewTime(now)
	podTerm.DeletionTimestamp = &delTime
	podTerm.Finalizers = []string{"test.finalizer"}
	deleteCalled := false
	cTerm := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
		WithStatusSubresource(clusterTerm).
		WithObjects(clusterTerm, podTerm).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				deleteCalled = true
				return cl.Delete(ctx, obj, opts...)
			},
		}).Build()
	providerTerm := &kafkaclient.MockedProvider{}
	providerTerm.On("NewFromCluster", mock.Anything, mock.Anything).Return(&replicaHealthStub{}, func() {}, nil)
	mockCtrl := gomock.NewController(t)
	mockCC := controllerMocks.NewMockCruiseControlScaler(mockCtrl)
	mockCC.EXPECT().Status(context.Background()).Return(scale.StatusTaskResult{
		State: &ccTypes.StateResult{
			AnalyzerState: ccTypes.AnalyzerState{
				ReadyGoals: []ccTypes.Goal{ccTypes.RackAwareDistributionGoal},
			},
		},
	}, nil)
	rTerm := New(cTerm, cTerm, clusterTerm, providerTerm).WithPodRecoveryBackoff(backoff)
	rTerm.CruiseControlScalerFactory = controllerMocks.NewMockScaleFactory(mockCC)
	require.NoError(t, rTerm.reconcileBrokerPodUpdate(logr.Discard(), desiredTerm, podTerm, reflect.TypeOf(desiredTerm), false))
	require.False(t, deleteCalled, "terminating pod with failed helper must not be re-deleted")
}

func TestFailedHelperContainerWithUnreadableAnnotationWaitsForBackoff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	backoff := NewPodRecoveryBackoffWithClock(func() time.Time { return now })

	cluster := newRecoveryTestCluster(0)
	cluster.Status.State = v1beta1.KafkaClusterRollingUpgrading

	desiredPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-0-corrupt",
			Namespace: cluster.Namespace,
			Labels:    brokerTestLabels(cluster.Name, "0"),
		},
		Spec: corev1.PodSpec{
			Subdomain:     fmt.Sprintf(kafkautils.HeadlessServiceTemplate, cluster.Name),
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{
				{Name: kafkaContainerName, Image: "kafka:3.9.0"},
				{Name: "helper", Image: "helper:v1"},
			},
		},
	}
	currentPod := desiredPod.DeepCopy()
	currentPod.UID = types.UID("uid-2")
	currentPod.Annotations = map[string]string{patch.LastAppliedConfig: "{invalid-json"}
	setClusterControllerOwnerRef(currentPod, cluster)
	currentPod.Status = corev1.PodStatus{
		Phase: corev1.PodRunning,
		ContainerStatuses: []corev1.ContainerStatus{
			{Name: kafkaContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			{Name: "helper", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}}},
		},
	}

	backoff.AllowDelete(brokerRecoveryKey(cluster.Namespace, cluster.Name, cluster.UID, "0"), types.UID("uid-1"))

	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
		WithStatusSubresource(cluster).
		WithObjects(cluster, currentPod).Build()
	provider := &kafkaclient.MockedProvider{}
	provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(&replicaHealthStub{}, func() {}, nil)

	r := New(c, c, cluster, provider).WithPodRecoveryBackoff(backoff)
	err := r.reconcileBrokerPodUpdate(logr.Discard(), desiredPod, currentPod, reflect.TypeOf(desiredPod), false)
	var backoffErr errorfactory.BrokerRecoveryBackoff
	require.ErrorAs(t, err, &backoffErr)
	require.Equal(t, 10*time.Second, backoffErr.RequeueAfter)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(currentPod), &corev1.Pod{}),
		"failed helper pod with unreadable last-applied annotation must wait for backoff")

	now = now.Add(10 * time.Second)
	require.NoError(t, r.reconcileBrokerPodUpdate(logr.Discard(), desiredPod, currentPod, reflect.TypeOf(desiredPod), false))
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(currentPod), &corev1.Pod{})))
}

func TestFindPendingBrokersForRecoveryExcludesGracePeriodPod(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	scheduledAt := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	cluster := newRecoveryTestCluster(0, 1)
	cluster.Spec.Brokers[0].BrokerConfig.Image = "kafka:v2"
	cluster.Spec.Brokers[1].BrokerConfig.Image = "kafka:v2"

	makePending := func(name, brokerID, nodeName, waitingReason string) *corev1.Pod {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:              name,
				Namespace:         cluster.Namespace,
				CreationTimestamp: metav1.NewTime(scheduledAt),
				Labels:            brokerTestLabels(cluster.Name, brokerID),
			},
			Spec: corev1.PodSpec{
				NodeName:   nodeName,
				Containers: []corev1.Container{{Name: "kafka", Image: "kafka:v1"}},
			},
		}
		setClusterControllerOwnerRef(p, cluster)
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(p))
		p.Status.Phase = corev1.PodPending
		if nodeName != "" {
			p.Status.Conditions = []corev1.PodCondition{{
				Type:               corev1.PodScheduled,
				Status:             corev1.ConditionTrue,
				LastTransitionTime: metav1.NewTime(scheduledAt),
			}}
		}
		if waitingReason != "" {
			p.Status.ContainerStatuses = []corev1.ContainerStatus{{
				Name:  "kafka",
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: waitingReason}},
			}}
		}
		return p
	}

	inGracePod := makePending("test-cluster-0-pending", "0", "node-1", "ContainerCreating")
	blockedPod := makePending("test-cluster-1-pending", "1", "node-1", "ImagePullBackOff")

	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
		WithObjects(
			cluster,
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0"),
			makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0"),
			inGracePod,
			blockedPod,
		).Build()

	r := New(c, c, cluster, &kafkaclient.MockedProvider{})
	r.now = func() time.Time { return scheduledAt.Add(20 * time.Second) }

	pendingForRecovery := r.findPendingBrokersForRecovery(ctx, logr.Discard(), map[string]*corev1.Pod{
		"0": inGracePod,
		"1": blockedPod,
	}, -1)
	require.NotContains(t, pendingForRecovery, "0", "scheduled pending pod inside startup grace window must not receive recovery priority")
	require.Contains(t, pendingForRecovery, "1", "scheduled pending pod with ImagePullBackOff must receive recovery priority")
}

func TestReconcileMissingDiskOwnerPodAcrossDiskRemovalStates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name               string
		initialVolumeState v1beta1.CruiseControlVolumeState
		wantVolumeState    v1beta1.CruiseControlVolumeState
	}{
		{
			name:               "disk removal scheduled with broker pod missing",
			initialVolumeState: v1beta1.GracefulDiskRemovalScheduled,
			wantVolumeState:    v1beta1.GracefulDiskRemovalScheduled,
		},
		{
			name:               "disk rebalance scheduled on removed disk with broker pod missing",
			initialVolumeState: v1beta1.GracefulDiskRebalanceScheduled,
			wantVolumeState:    v1beta1.GracefulDiskRebalanceScheduled,
		},
		{
			name:               "first pass marking removed disk as removal required with broker pod missing",
			initialVolumeState: v1beta1.GracefulDiskRebalanceSucceeded,
			wantVolumeState:    v1beta1.GracefulDiskRemovalRequired,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			scheme := newKafkaTestScheme(t)

			cluster := newRecoveryTestCluster(0, 1)
			cluster.Spec.Brokers[1].BrokerConfig.Image = "kafka:3.9.1-desired-update"
			setVolumeState(cluster, "0", "/kafka-logs-1", tc.initialVolumeState)

			healthyPod1 := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-1-running", Namespace: cluster.Namespace, Labels: brokerTestLabels(cluster.Name, "1")},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "kafka", Image: "kafka:3.9.0"}}},
				Status:     corev1.PodStatus{Phase: corev1.PodRunning},
			}
			setClusterControllerOwnerRef(healthyPod1, cluster)
			require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(healthyPod1))

			drainingPVC := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-1", "0", "/kafka-logs-1")
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithStatusSubresource(cluster).
				WithObjects(
					cluster,
					makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0"),
					drainingPVC,
					makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0"),
					healthyPod1,
				).Build()

			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
			r := New(c, c, cluster, &kafkaclient.MockedProvider{})
			err := r.Reconcile(logr.Discard())
			require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{})

			// Broker 0 pod was recreated and mounts the draining PVC.
			var broker0Pods corev1.PodList
			require.NoError(t, c.List(ctx, &broker0Pods, client.InNamespace(cluster.Namespace), client.MatchingLabels(brokerTestLabels(cluster.Name, "0"))))
			require.Len(t, broker0Pods.Items, 1)
			var claims []string
			for _, v := range broker0Pods.Items[0].Spec.Volumes {
				if v.PersistentVolumeClaim != nil {
					claims = append(claims, v.PersistentVolumeClaim.ClaimName)
				}
			}
			require.Contains(t, claims, drainingPVC.Name)

			// Draining PVC was NOT deleted and volume state matches expectation.
			var gotPVC corev1.PersistentVolumeClaim
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(drainingPVC), &gotPVC))
			var gotCluster v1beta1.KafkaCluster
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &gotCluster))
			require.Equal(t, tc.wantVolumeState, gotCluster.Status.BrokersState["0"].GracefulActionState.VolumeStates["/kafka-logs-1"].CruiseControlVolumeState)

			// Healthy broker 1 was NOT restarted despite its changed desired image.
			var gotPod1 corev1.Pod
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(healthyPod1), &gotPod1))
		})
	}
}

func TestReconcileHelperContainerExitHandling(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	boolPtr := func(v bool) *bool { return &v }

	tests := []struct {
		name                     string
		headless                 bool
		podHeadless              *bool
		publishNotReadyAddresses bool
		restartPolicy            corev1.RestartPolicy
		terminatedName           string
		initExitZero             bool
		exitCode                 int32
		offlineReplicas          []int32
		recoveryOnly             bool
		wantDeleted              bool
		wantRollingState         bool
		wantRollingErr           bool
	}{
		{
			name:             "headless helper exit 0 with healthy cluster replaces through rolling upgrade",
			headless:         true,
			terminatedName:   "helper",
			exitCode:         0,
			wantDeleted:      true,
			wantRollingState: true,
		},
		{
			name:             "headless helper exit 0 with unhealthy cluster is blocked by rolling upgrade health check",
			headless:         true,
			terminatedName:   "helper",
			exitCode:         0,
			offlineReplicas:  []int32{0},
			wantDeleted:      false,
			wantRollingState: true,
			wantRollingErr:   true,
		},
		{
			name:             "headless helper exit 0 during disk removal is not deleted",
			headless:         true,
			terminatedName:   "helper",
			exitCode:         0,
			recoveryOnly:     true,
			wantDeleted:      false,
			wantRollingState: false,
		},
		{
			name:             "headless helper exit 1 with healthy cluster replaces through rolling upgrade",
			headless:         true,
			terminatedName:   "helper",
			exitCode:         1,
			wantDeleted:      true,
			wantRollingState: true,
		},
		{
			name:             "headless helper exit 1 with unhealthy cluster is blocked by rolling upgrade health check",
			headless:         true,
			terminatedName:   "helper",
			exitCode:         1,
			offlineReplicas:  []int32{0},
			wantDeleted:      false,
			wantRollingState: true,
			wantRollingErr:   true,
		},
		{
			name:             "headless helper exit 1 during disk removal is not deleted",
			headless:         true,
			terminatedName:   "helper",
			exitCode:         1,
			recoveryOnly:     true,
			wantDeleted:      false,
			wantRollingState: false,
		},
		{
			name:                     "non-headless with PublishNotReadyAddresses helper exit 0 uses rolling upgrade",
			headless:                 false,
			publishNotReadyAddresses: true,
			terminatedName:           "helper",
			exitCode:                 0,
			wantDeleted:              true,
			wantRollingState:         true,
		},
		{
			name:                     "non-headless with PublishNotReadyAddresses helper exit 1 is blocked when unhealthy",
			headless:                 false,
			publishNotReadyAddresses: true,
			terminatedName:           "helper",
			exitCode:                 1,
			offlineReplicas:          []int32{0},
			wantDeleted:              false,
			wantRollingState:         true,
			wantRollingErr:           true,
		},
		{
			name:                     "non-headless with PublishNotReadyAddresses helper exit 1 during disk removal is not deleted",
			headless:                 false,
			publishNotReadyAddresses: true,
			terminatedName:           "helper",
			exitCode:                 1,
			recoveryOnly:             true,
			wantDeleted:              false,
			wantRollingState:         false,
		},
		{
			name:             "non-headless default helper exit 0 recovers immediately even when unhealthy and during disk removal",
			headless:         false,
			terminatedName:   "helper",
			exitCode:         0,
			offlineReplicas:  []int32{0},
			recoveryOnly:     true,
			wantDeleted:      true,
			wantRollingState: false,
		},
		{
			name:             "non-headless default helper exit 1 recovers immediately even when unhealthy and during disk removal",
			headless:         false,
			terminatedName:   "helper",
			exitCode:         1,
			offlineReplicas:  []int32{0},
			recoveryOnly:     true,
			wantDeleted:      true,
			wantRollingState: false,
		},
		{
			name:             "non-headless default completed init container exit 0 is untouched",
			headless:         false,
			initExitZero:     true,
			wantDeleted:      false,
			wantRollingState: false,
		},
		{
			name:             "non-headless default restartable helper with RestartPolicy Always is untouched",
			headless:         false,
			restartPolicy:    corev1.RestartPolicyAlways,
			terminatedName:   "helper",
			exitCode:         0,
			wantDeleted:      false,
			wantRollingState: false,
		},
		{
			name:             "kafka container exit 0 with RestartPolicy Never is recovered immediately even when unhealthy and during disk removal",
			headless:         true,
			terminatedName:   kafkaContainerName,
			exitCode:         0,
			offlineReplicas:  []int32{0},
			recoveryOnly:     true,
			wantDeleted:      true,
			wantRollingState: false,
		},
		{
			name:             "kafka container exit 1 with RestartPolicy Never is recovered immediately even when unhealthy and during disk removal",
			headless:         true,
			terminatedName:   kafkaContainerName,
			exitCode:         1,
			offlineReplicas:  []int32{0},
			recoveryOnly:     true,
			wantDeleted:      true,
			wantRollingState: false,
		},
		{
			name:             "headless pod with stopped helper while HeadlessServiceEnabled is false uses rolling upgrade",
			headless:         false,
			podHeadless:      boolPtr(true),
			terminatedName:   "helper",
			exitCode:         0,
			offlineReplicas:  []int32{0},
			wantDeleted:      false,
			wantRollingState: true,
			wantRollingErr:   true,
		},
		{
			name:             "headless pod with stopped helper while HeadlessServiceEnabled is false is not deleted in recoveryOnly",
			headless:         false,
			podHeadless:      boolPtr(true),
			terminatedName:   "helper",
			exitCode:         1,
			offlineReplicas:  []int32{0},
			recoveryOnly:     true,
			wantDeleted:      false,
			wantRollingState: false,
		},
		{
			name:             "per-broker pod with stopped helper while HeadlessServiceEnabled is true recovers immediately",
			headless:         true,
			podHeadless:      boolPtr(false),
			terminatedName:   "helper",
			exitCode:         0,
			offlineReplicas:  []int32{0},
			recoveryOnly:     true,
			wantDeleted:      true,
			wantRollingState: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			scheme := newKafkaTestScheme(t)

			cluster := newRecoveryTestCluster(0)
			cluster.Spec.HeadlessServiceEnabled = tc.headless
			cluster.Spec.PublishNotReadyAddresses = tc.publishNotReadyAddresses

			restartPolicy := tc.restartPolicy
			if restartPolicy == "" {
				restartPolicy = corev1.RestartPolicyNever
			}

			podHeadless := tc.headless
			if tc.podHeadless != nil {
				podHeadless = *tc.podHeadless
			}
			var subdomain string
			if podHeadless {
				subdomain = fmt.Sprintf(kafkautils.HeadlessServiceTemplate, cluster.Name)
			}

			desiredPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster-0-pod",
					Namespace: cluster.Namespace,
					Labels:    brokerTestLabels(cluster.Name, "0"),
				},
				Spec: corev1.PodSpec{
					Subdomain:     subdomain,
					RestartPolicy: restartPolicy,
					Containers: []corev1.Container{
						{Name: kafkaContainerName, Image: "kafka:3.9.0"},
						{Name: "helper", Image: "helper:v1"},
					},
				},
			}
			if tc.initExitZero {
				desiredPod.Spec.InitContainers = []corev1.Container{{Name: "init-setup", Image: "busybox"}}
			}
			currentPod := desiredPod.DeepCopy()
			require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(currentPod))
			currentPod.UID = types.UID("pod-0-uid")
			setClusterControllerOwnerRef(currentPod, cluster)

			kafkaStatus := corev1.ContainerStatus{
				Name:  kafkaContainerName,
				Ready: true,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}
			helperStatus := corev1.ContainerStatus{
				Name:  "helper",
				Ready: true,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}
			if tc.terminatedName != "" {
				termState := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: tc.exitCode}}
				if tc.terminatedName == kafkaContainerName {
					kafkaStatus.Ready = false
					kafkaStatus.State = termState
				} else {
					helperStatus.Ready = false
					helperStatus.State = termState
				}
			}
			currentPod.Status = corev1.PodStatus{
				Phase:             corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{kafkaStatus, helperStatus},
			}
			if tc.initExitZero {
				currentPod.Status.InitContainerStatuses = []corev1.ContainerStatus{
					{Name: "init-setup", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
				}
			}

			c := fake.NewClientBuilder().WithScheme(scheme).
				WithStatusSubresource(cluster).
				WithObjects(cluster, currentPod).Build()

			healthStub := &replicaHealthStub{allOfflineReplicas: tc.offlineReplicas}
			provider := &kafkaclient.MockedProvider{}
			provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(healthStub, func() {}, nil)

			r := New(c, c, cluster, provider)
			err := r.reconcileBrokerPodUpdate(logr.Discard(), desiredPod, currentPod, reflect.TypeOf(desiredPod), tc.recoveryOnly)
			if tc.wantRollingErr {
				require.ErrorAs(t, err, &errorfactory.ReconcileRollingUpgrade{})
			} else {
				require.NoError(t, err)
			}

			var got corev1.Pod
			getErr := c.Get(ctx, client.ObjectKeyFromObject(currentPod), &got)
			if tc.wantDeleted {
				require.True(t, apierrors.IsNotFound(getErr), "expected pod to be deleted")
			} else {
				require.NoError(t, getErr, "expected pod NOT to be deleted")
			}

			var gotCluster v1beta1.KafkaCluster
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &gotCluster))
			if tc.wantRollingState {
				require.Equal(t, v1beta1.KafkaClusterRollingUpgrading, gotCluster.Status.State)
				require.Greater(t, healthStub.calls, 0, "rolling upgrade path must run ReplicaHealth check")
			} else {
				require.Equal(t, v1beta1.KafkaClusterRunning, gotCluster.Status.State)
				require.Zero(t, healthStub.calls, "must not run ReplicaHealth check outside rolling upgrade path")
			}
		})
	}
}

func TestKRaftControllerStoppedHelperQuorumProtection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	newKRaftCluster := newKRaftQuorumTestCluster
	makeControllerPod := func(cluster *v1beta1.KafkaCluster, brokerID string, isController, podReady, kafkaReady, helperStopped bool, podReadyReason string) (*corev1.Pod, *corev1.Pod) {
		return makeKRaftQuorumTestPod(t, cluster, brokerID, isController, podReady, kafkaReady, helperStopped, podReadyReason)
	}

	t.Run("headless two controllers with stopped helpers are replaced one after the other", func(t *testing.T) {
		t.Parallel()
		cluster := newKRaftCluster(true, []int32{0, 1, 2}, nil)
		desired0, pod0 := makeControllerPod(cluster, "0", true, false, true, true, "ContainersNotReady")
		desired1, pod1 := makeControllerPod(cluster, "1", true, false, true, true, "ContainersNotReady")
		_, pod2 := makeControllerPod(cluster, "2", true, true, true, false, "")

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, pod0, pod1, pod2).Build()
		provider := &kafkaclient.MockedProvider{}
		provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(&replicaHealthStub{}, func() {}, nil)

		r := New(c, c, cluster, provider)
		// First controller is deleted because controller 1's Kafka container is still Ready (only helper stopped).
		require.NoError(t, r.reconcileBrokerPodUpdate(logr.Discard(), desired0, pod0, reflect.TypeOf(desired0), false))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pod0), &corev1.Pod{})))

		// While controller 0 is gone, controller 1 is blocked by the KRaft quorum check.
		err := r.reconcileBrokerPodUpdate(logr.Discard(), desired1, pod1, reflect.TypeOf(desired1), false)
		require.ErrorAs(t, err, &errorfactory.ReconcileRollingUpgrade{})
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod1), &corev1.Pod{}))

		// Once controller 0 is recreated and Ready, controller 1 can be replaced.
		_, pod0Ready := makeControllerPod(cluster, "0", true, true, true, false, "")
		pod0Ready.Name = "test-cluster-0-pod-new"
		pod0Ready.UID = types.UID("uid-0-new")
		require.NoError(t, c.Create(ctx, pod0Ready))

		require.NoError(t, r.reconcileBrokerPodUpdate(logr.Discard(), desired1, pod1, reflect.TypeOf(desired1), false))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pod1), &corev1.Pod{})))
	})

	t.Run("headless controller on lost node still blocks rolling upgrade", func(t *testing.T) {
		t.Parallel()
		cluster := newKRaftCluster(true, []int32{0, 1, 2}, nil)
		desired0, pod0 := makeControllerPod(cluster, "0", true, false, true, true, "ContainersNotReady")
		// Controller 1 lost its node (PodReady False with Reason NodeNotReady) without a stopped helper.
		_, pod1Lost := makeControllerPod(cluster, "1", true, false, true, false, "NodeNotReady")
		_, pod2 := makeControllerPod(cluster, "2", true, true, true, false, "")

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, pod0, pod1Lost, pod2).Build()
		provider := &kafkaclient.MockedProvider{}
		provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(&replicaHealthStub{}, func() {}, nil)

		r := New(c, c, cluster, provider)
		err := r.reconcileBrokerPodUpdate(logr.Discard(), desired0, pod0, reflect.TypeOf(desired0), false)
		require.ErrorAs(t, err, &errorfactory.ReconcileRollingUpgrade{})
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod0), &corev1.Pod{}))
	})

	t.Run("non-headless two controllers with stopped helpers and Kafka Ready replace sequentially even with stale cache", func(t *testing.T) {
		t.Parallel()
		cluster := newKRaftCluster(false, []int32{0, 1, 2}, nil)
		desired0, pod0 := makeControllerPod(cluster, "0", true, false, true, true, "ContainersNotReady")
		desired1, pod1 := makeControllerPod(cluster, "1", true, false, true, true, "ContainersNotReady")
		_, pod2 := makeControllerPod(cluster, "2", true, true, true, false, "")

		// DirectClient reflects the live API server where pod0 gets deleted;
		// cachedClient simulates a stale informer cache that STILL returns pod0 after deletion.
		directClient := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster.DeepCopy(), pod0.DeepCopy(), pod1.DeepCopy(), pod2.DeepCopy()).Build()
		staleCacheClient := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster.DeepCopy(), pod0.DeepCopy(), pod1.DeepCopy(), pod2.DeepCopy()).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					// Delete on live DirectClient while leaving staleCacheClient untouched!
					return directClient.Delete(ctx, obj, opts...)
				},
			}).Build()

		require.NoError(t, staleCacheClient.Get(ctx, client.ObjectKeyFromObject(pod0), pod0))
		require.NoError(t, staleCacheClient.Get(ctx, client.ObjectKeyFromObject(pod1), pod1))

		r := New(staleCacheClient, directClient, cluster, &kafkaclient.MockedProvider{})
		// Controller 0 is deleted immediately (non-headless fast path; controllers 1 and 2 count as Ready).
		require.NoError(t, r.reconcileBrokerPodUpdate(logr.Discard(), desired0, pod0, reflect.TypeOf(desired0), false))
		require.True(t, apierrors.IsNotFound(directClient.Get(ctx, client.ObjectKeyFromObject(pod0), &corev1.Pod{})))

		// Even though staleCacheClient still lists pod0, DirectClient sees pod0 is missing, so controller 1 MUST block.
		err := r.reconcileBrokerPodUpdate(logr.Discard(), desired1, pod1, reflect.TypeOf(desired1), false)
		var backoffErr errorfactory.BrokerRecoveryBackoff
		require.ErrorAs(t, err, &backoffErr)
		require.Equal(t, 15*time.Second, backoffErr.RequeueAfter)
		require.NoError(t, directClient.Get(ctx, client.ObjectKeyFromObject(pod1), &corev1.Pod{}))

		// Once controller 0 returns Ready on DirectClient, controller 1 is replaced.
		_, pod0Ready := makeControllerPod(cluster, "0", true, true, true, false, "")
		pod0Ready.Name = "test-cluster-0-pod-new"
		pod0Ready.UID = types.UID("uid-0-new")
		require.NoError(t, directClient.Create(ctx, pod0Ready))

		require.NoError(t, r.reconcileBrokerPodUpdate(logr.Discard(), desired1, pod1, reflect.TypeOf(desired1), false))
		require.True(t, apierrors.IsNotFound(directClient.Get(ctx, client.ObjectKeyFromObject(pod1), &corev1.Pod{})))
	})

	t.Run("non-headless two controllers with stopped helpers and Kafka not Ready are both replaced", func(t *testing.T) {
		t.Parallel()
		cluster := newKRaftCluster(false, []int32{0, 1, 2}, nil)
		desired0, pod0 := makeControllerPod(cluster, "0", true, false, false, true, "ContainersNotReady")
		desired1, pod1 := makeControllerPod(cluster, "1", true, false, false, true, "ContainersNotReady")
		_, pod2 := makeControllerPod(cluster, "2", true, true, true, false, "")

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, pod0, pod1, pod2).Build()

		r := New(c, c, cluster, &kafkaclient.MockedProvider{})
		require.NoError(t, r.reconcileBrokerPodUpdate(logr.Discard(), desired0, pod0, reflect.TypeOf(desired0), false))
		require.NoError(t, r.reconcileBrokerPodUpdate(logr.Discard(), desired1, pod1, reflect.TypeOf(desired1), false))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pod0), &corev1.Pod{})))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pod1), &corev1.Pod{})))
	})

	t.Run("non-headless controller with stopped helper blocks when another controller is terminating or missing", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []string{"terminating", "missing"} {
			mode := mode
			t.Run(mode, func(t *testing.T) {
				t.Parallel()
				cluster := newKRaftCluster(false, []int32{0, 1, 2}, nil)
				desired0, pod0 := makeControllerPod(cluster, "0", true, false, true, true, "ContainersNotReady")
				_, pod2 := makeControllerPod(cluster, "2", true, true, true, false, "")

				objs := []client.Object{cluster, pod0, pod2}
				if mode == "terminating" {
					_, pod1 := makeControllerPod(cluster, "1", true, true, true, false, "")
					now := metav1.Now()
					pod1.DeletionTimestamp = &now
					pod1.Finalizers = []string{"test.finalizer"}
					objs = append(objs, pod1)
				}

				c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
					WithStatusSubresource(cluster).
					WithObjects(objs...).Build()

				r := New(c, c, cluster, &kafkaclient.MockedProvider{})
				err := r.reconcileBrokerPodUpdate(logr.Discard(), desired0, pod0, reflect.TypeOf(desired0), false)
				var backoffErr errorfactory.BrokerRecoveryBackoff
				require.ErrorAs(t, err, &backoffErr)
				require.Equal(t, 15*time.Second, backoffErr.RequeueAfter)
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod0), &corev1.Pod{}))
			})
		}
	})

	t.Run("disk removal with quorum-blocked stopped-helper controller still recovers another failed broker", func(t *testing.T) {
		t.Parallel()
		cluster := newKRaftCluster(false, []int32{0, 1, 2}, []int32{3})
		// Trigger disk removal on broker 3 (draining /kafka-logs-1).
		setVolumeState(cluster, "3", "/kafka-logs-1", v1beta1.GracefulDiskRemovalRunning)

		// Controller 0 has stopped helper (kafka Ready), controller 1 is missing -> controller 0 blocked by quorum.
		_, pod0 := makeControllerPod(cluster, "0", true, false, true, true, "ContainersNotReady")
		_, pod2 := makeControllerPod(cluster, "2", true, true, true, false, "")

		// Broker 3 (broker-only) has a Failed pod that must STILL be recovered during disk removal.
		failedPod3 := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-3-failed",
				Namespace: cluster.Namespace,
				UID:       types.UID("uid-3-failed"),
				Labels:    brokerTestLabels(cluster.Name, "3"),
			},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: kafkaContainerName, Image: "kafka:3.9.0"}}},
			Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
		}
		failedPod3.Labels[v1beta1.IsControllerNodeKey] = "false"
		setClusterControllerOwnerRef(failedPod3, cluster)
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(failedPod3))

		// Controller 1 Pod is intentionally omitted (missing -> blocks controller 0's quorum check),
		// while controller 1 has its PVC so Reconcile can create its Pod, or better: make controller 1 terminating
		// so Reconcile won't recreate it before checking controller 0!
		_, pod1Terminating := makeControllerPod(cluster, "1", true, false, false, false, "ContainersNotReady")
		now := metav1.Now()
		pod1Terminating.DeletionTimestamp = &now
		pod1Terminating.Finalizers = []string{"test.finalizer"}

		objs := []client.Object{
			cluster,
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0"),
			makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0"),
			makeBoundTestPVC(t, cluster, "test-cluster-2-storage-0", "2", "/kafka-logs-0"),
			makeBoundTestPVC(t, cluster, "test-cluster-3-storage-0", "3", "/kafka-logs-0"),
			makeBoundTestPVC(t, cluster, "test-cluster-3-storage-1", "3", "/kafka-logs-1"),
			pod0,
			pod1Terminating,
			pod2,
			failedPod3,
		}
		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(objs...).Build()

		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		r := New(c, c, cluster, &kafkaclient.MockedProvider{})
		err := r.Reconcile(logr.Discard())
		require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{})
		var backoffErr errorfactory.BrokerRecoveryBackoff
		require.ErrorAs(t, err, &backoffErr)
		require.Equal(t, 15*time.Second, backoffErr.RequeueAfter)

		// Controller 0 was NOT deleted because controller 1 is terminating/not Ready.
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod0), &corev1.Pod{}))
		// Broker 3's failed Pod WAS deleted despite controller 0 waiting on quorum.
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(failedPod3), &corev1.Pod{})))
	})
}

func TestBlockedKRaftControllerDoesNotBlockLaterFailedBrokerRecovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cluster := newKRaftQuorumTestCluster(false, []int32{0, 1, 2}, []int32{3})
	cluster.Status.ClusterID = "kraft-cluster-id"
	for id, bs := range cluster.Status.BrokersState {
		bs.PerBrokerConfigurationState = v1beta1.PerBrokerConfigInSync
		cluster.Status.BrokersState[id] = bs
	}

	pvc0 := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0")
	pvc1 := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
	pvc2 := makeBoundTestPVC(t, cluster, "test-cluster-2-storage-0", "2", "/kafka-logs-0")
	pvc3 := makeBoundTestPVC(t, cluster, "test-cluster-3-storage-0", "3", "/kafka-logs-0")

	// Controller 0 has stopped helper (kafka Ready); comes before broker 3 in reconcile order.
	_, pod0 := makeKRaftQuorumTestPod(t, cluster, "0", true, false, true, true, "ContainersNotReady")

	// Controller 1 is terminating (not Ready) -> blocks controller 0's quorum check.
	// Controller 2 is Ready.
	_, pod1Terminating := makeKRaftQuorumTestPod(t, cluster, "1", true, false, false, false, "ContainersNotReady")
	now := metav1.Now()
	pod1Terminating.DeletionTimestamp = &now
	pod1Terminating.Finalizers = []string{"test.finalizer"}
	_, pod2 := makeKRaftQuorumTestPod(t, cluster, "2", true, true, true, false, "")

	// Broker 3 (broker-only, later in reconcile order) has a Failed pod that must be recovered in the same reconcile.
	failedPod3 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-3-failed",
			Namespace: cluster.Namespace,
			UID:       types.UID("uid-3-failed"),
			Labels:    brokerTestLabels(cluster.Name, "3"),
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: kafkaContainerName, Image: "kafka:3.9.0"}}},
		Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
	}
	failedPod3.Labels[v1beta1.IsControllerNodeKey] = "false"
	setClusterControllerOwnerRef(failedPod3, cluster)
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(failedPod3))

	objs := []client.Object{cluster, pvc0, pvc1, pvc2, pvc3, pod0, pod1Terminating, pod2, failedPod3}
	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
		WithStatusSubresource(cluster).
		WithObjects(objs...).Build()

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
	require.NoError(t, err)
	provider := &kafkaclient.MockedProvider{}
	provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)

	r := New(c, c, cluster, provider)
	// Align pod1 and pod2 last-applied annotations with desired pods so they do not trigger rolling upgrades.
	for _, pair := range []struct {
		brokerIdx int
		pod       *corev1.Pod
	}{
		{1, pod1Terminating},
		{2, pod2},
	} {
		bCfg, cfgErr := cluster.Spec.Brokers[pair.brokerIdx].GetBrokerConfig(cluster.Spec)
		require.NoError(t, cfgErr)
		desired, dErr := r.desiredPodForBroker(ctx, cluster.Spec.Brokers[pair.brokerIdx], bCfg, nil, -1, cluster.Spec.HeadlessServiceEnabled, false, logr.Discard())
		require.NoError(t, dErr)
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(desired))
		pair.pod.Annotations = map[string]string{patch.LastAppliedConfig: desired.Annotations[patch.LastAppliedConfig]}
		require.NoError(t, c.Update(ctx, pair.pod))
	}

	err = r.Reconcile(logr.Discard())
	var backoffErr errorfactory.BrokerRecoveryBackoff
	require.ErrorAs(t, err, &backoffErr)
	require.Equal(t, 15*time.Second, backoffErr.RequeueAfter)

	// Controller 0 was NOT deleted because controller 1 is terminating/not Ready.
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod0), &corev1.Pod{}))
	// Broker 3's failed Pod WAS deleted in the same reconcile.
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(failedPod3), &corev1.Pod{})))
}

func TestTaintedPendingPodRecoveryBackoff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := newKafkaTestScheme(t)

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	backoff := NewPodRecoveryBackoffWithClock(func() time.Time { return now })

	cluster := newRecoveryTestCluster(0)
	cluster.Spec.TaintedBrokersSelector = &metav1.LabelSelector{
		MatchLabels: map[string]string{"tainted": "true"},
	}

	makeTaintedPendingPod := func(name, uid string) (*corev1.Pod, *corev1.Pod) {
		desired := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: cluster.Namespace,
				Labels:    brokerTestLabels(cluster.Name, "0"),
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: kafkaContainerName, Image: "kafka:3.9.0"}}},
		}
		current := desired.DeepCopy()
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(current))
		current.Labels["tainted"] = "true"
		current.UID = types.UID(uid)
		current.Status.Phase = corev1.PodPending
		setClusterControllerOwnerRef(current, cluster)
		return desired, current
	}

	// First replacement of a tainted Pending pod is immediate.
	desired1, pod1 := makeTaintedPendingPod("test-cluster-0-pending-1", "uid-pending-1")
	c1 := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(cluster.DeepCopy(), pod1).Build()
	r1 := New(c1, c1, cluster.DeepCopy(), &kafkaclient.MockedProvider{}).WithPodRecoveryBackoff(backoff)
	require.NoError(t, r1.reconcileBrokerPodUpdate(logr.Discard(), desired1, pod1, reflect.TypeOf(desired1), false))
	require.True(t, apierrors.IsNotFound(c1.Get(ctx, client.ObjectKeyFromObject(pod1), &corev1.Pod{})))

	// Second distinct UID backs off for 10s instead of churning in a tight loop.
	desired2, pod2 := makeTaintedPendingPod("test-cluster-0-pending-2", "uid-pending-2")
	c2 := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(cluster.DeepCopy(), pod2).Build()
	r2 := New(c2, c2, cluster.DeepCopy(), &kafkaclient.MockedProvider{}).WithPodRecoveryBackoff(backoff)
	err := r2.reconcileBrokerPodUpdate(logr.Discard(), desired2, pod2, reflect.TypeOf(desired2), false)
	var backoffErr errorfactory.BrokerRecoveryBackoff
	require.ErrorAs(t, err, &backoffErr)
	require.Equal(t, 10*time.Second, backoffErr.RequeueAfter)
	require.NoError(t, c2.Get(ctx, client.ObjectKeyFromObject(pod2), &corev1.Pod{}))

	// After 10s elapse, the second tainted Pending pod is replaced.
	now = now.Add(10 * time.Second)
	require.NoError(t, r2.reconcileBrokerPodUpdate(logr.Discard(), desired2, pod2, reflect.TypeOf(desired2), false))
	require.True(t, apierrors.IsNotFound(c2.Get(ctx, client.ObjectKeyFromObject(pod2), &corev1.Pod{})))
}

func TestPodFailedPhaseWithAllContainersRestartingIsRecovered(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cluster := newRecoveryTestCluster(0)
	desired := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-0-failed",
			Namespace: cluster.Namespace,
			Labels:    brokerTestLabels(cluster.Name, "0"),
		},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers:    []corev1.Container{{Name: kafkaContainerName, Image: "kafka:3.9.0"}},
		},
	}
	current := desired.DeepCopy()
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(current))
	current.UID = types.UID("uid-podfailed-restarting")
	setClusterControllerOwnerRef(current, cluster)
	current.Status = corev1.PodStatus{
		Phase: corev1.PodFailed,
		Conditions: []corev1.PodCondition{
			{Type: corev1.AllContainersRestarting, Status: corev1.ConditionTrue},
		},
		ContainerStatuses: []corev1.ContainerStatus{
			{Name: kafkaContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}},
		},
	}

	require.True(t, isBrokerPodFailed(current), "PodFailed phase must remain terminal even if AllContainersRestarting is True")

	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
		WithStatusSubresource(cluster).
		WithObjects(cluster, current).Build()
	r := New(c, c, cluster, &kafkaclient.MockedProvider{})
	require.NoError(t, r.reconcileBrokerPodUpdate(logr.Discard(), desired, current, reflect.TypeOf(desired), false))
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(current), &corev1.Pod{})))
}

func newRecordingLogger(verbosity int, lines *[]string) logr.Logger {
	return funcr.NewJSON(func(obj string) {
		*lines = append(*lines, obj)
	}, funcr.Options{Verbosity: verbosity})
}

func TestBrokerPodPatchLoggedAtDebugLevelOnly(t *testing.T) {
	t.Parallel()

	t.Run("logBrokerPodUpdateReason logs patch only at V(1)", func(t *testing.T) {
		t.Parallel()
		r := &Reconciler{}
		patchStr := `{"spec":{"containers":[{"name":"kafka","env":[{"name":"SECRET","value":"topsecret"}]}]}}`
		decision := brokerPodUpdateDecision{
			action:     brokerPodActionRollingUpgrade,
			patchBytes: []byte(patchStr),
		}

		var infoLines []string
		r.logBrokerPodUpdateReason(newRecordingLogger(0, &infoLines), reflect.TypeOf(&corev1.Pod{}), decision)
		require.Len(t, infoLines, 1)
		require.NotContains(t, infoLines[0], "topsecret")
		require.NotContains(t, infoLines[0], `"patch"`)

		var debugLines []string
		r.logBrokerPodUpdateReason(newRecordingLogger(1, &debugLines), reflect.TypeOf(&corev1.Pod{}), decision)
		require.Len(t, debugLines, 2)
		require.NotContains(t, debugLines[0], "topsecret")
		require.Contains(t, debugLines[1], `"patch"`)
		require.Contains(t, debugLines[1], "topsecret")
	})

	t.Run("updateBrokerPodLabels logs patch only at V(1)", func(t *testing.T) {
		t.Parallel()
		patchBytes := []byte(`{"metadata":{"labels":{"k":"new-val"}}}`)

		runUpdate := func(verbosity int) []string {
			cluster := newRecoveryTestCluster(0)
			base := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "test-cluster-0-log",
					Namespace:       cluster.Namespace,
					UID:             types.UID("pod-uid-log"),
					ResourceVersion: "1",
					Labels:          map[string]string{"k": "old"},
				},
			}
			current := base.DeepCopy()
			require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(current))
			desired := base.DeepCopy()
			desired.Labels = map[string]string{"k": "new-val"}

			c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithObjects(cluster, current).Build()
			r := New(c, c, cluster, &kafkaclient.MockedProvider{})
			var lines []string
			require.NoError(t, r.updateBrokerPodLabels(newRecordingLogger(verbosity, &lines), desired, current, patchBytes))
			return lines
		}

		infoLines := runUpdate(0)
		require.Len(t, infoLines, 1)
		require.NotContains(t, infoLines[0], "new-val")
		require.NotContains(t, infoLines[0], `"patch"`)

		debugLines := runUpdate(1)
		require.Len(t, debugLines, 2)
		require.NotContains(t, debugLines[0], "new-val")
		require.Contains(t, debugLines[1], `"patch"`)
		require.Contains(t, debugLines[1], "new-val")
	})
}

func TestTerminatingStoppedHelperPodNotRedelectedOrBackedOff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name                     string
		headless                 bool
		publishNotReadyAddresses bool
	}{
		{name: "non-headless default", headless: false, publishNotReadyAddresses: false},
		{name: "headless with ConcurrentBrokerRestartCountPerRack > 1", headless: true, publishNotReadyAddresses: false},
		{name: "non-headless PublishNotReadyAddresses with ConcurrentBrokerRestartCountPerRack > 1", headless: false, publishNotReadyAddresses: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
			backoff := NewPodRecoveryBackoffWithClock(func() time.Time { return now })

			cluster := newRecoveryTestCluster(0)
			cluster.Spec.HeadlessServiceEnabled = tc.headless
			cluster.Spec.PublishNotReadyAddresses = tc.publishNotReadyAddresses
			cluster.Spec.RollingUpgradeConfig.ConcurrentBrokerRestartCountPerRack = 2
			cluster.Spec.CruiseControlConfig.Config = "hard.goals=com.linkedin.kafka.cruisecontrol.analyzer.goals.RackAwareDistributionGoal"

			makePod := func(name, uid string, terminating bool) (*corev1.Pod, *corev1.Pod) {
				var subdomain string
				if tc.headless {
					subdomain = fmt.Sprintf(kafkautils.HeadlessServiceTemplate, cluster.Name)
				}
				desired := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      name,
						Namespace: cluster.Namespace,
						Labels:    brokerTestLabels(cluster.Name, "0"),
					},
					Spec: corev1.PodSpec{
						Subdomain:     subdomain,
						RestartPolicy: corev1.RestartPolicyNever,
						Containers: []corev1.Container{
							{Name: kafkaContainerName, Image: "kafka:3.9.0"},
							{Name: "helper", Image: "helper:v1"},
						},
					},
				}
				current := desired.DeepCopy()
				require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(current))
				current.UID = types.UID(uid)
				setClusterControllerOwnerRef(current, cluster)
				current.Status = corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: kafkaContainerName, Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
						{Name: "helper", Ready: false, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
					},
				}
				if terminating {
					delTime := metav1.NewTime(now)
					current.DeletionTimestamp = &delTime
					current.Finalizers = []string{"test.finalizer"}
				}
				return desired, current
			}

			desiredTerm, podTerm := makePod("test-cluster-0-term", "uid-term", true)
			deleteCalled := false
			cTerm := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
				WithStatusSubresource(cluster).
				WithObjects(cluster.DeepCopy(), podTerm).
				WithInterceptorFuncs(interceptor.Funcs{
					Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						deleteCalled = true
						return cl.Delete(ctx, obj, opts...)
					},
				}).Build()

			provider := &kafkaclient.MockedProvider{}
			provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(&replicaHealthStub{}, func() {}, nil)
			mockCtrl := gomock.NewController(t)
			mockCC := controllerMocks.NewMockCruiseControlScaler(mockCtrl)
			mockCC.EXPECT().Status(context.Background()).Return(scale.StatusTaskResult{
				State: &ccTypes.StateResult{
					AnalyzerState: ccTypes.AnalyzerState{
						ReadyGoals: []ccTypes.Goal{ccTypes.RackAwareDistributionGoal},
					},
				},
			}, nil).AnyTimes()

			rTerm := New(cTerm, cTerm, cluster.DeepCopy(), provider).WithPodRecoveryBackoff(backoff)
			rTerm.CruiseControlScalerFactory = controllerMocks.NewMockScaleFactory(mockCC)
			require.NoError(t, rTerm.reconcileBrokerPodUpdate(logr.Discard(), desiredTerm, podTerm, reflect.TypeOf(desiredTerm), false))
			require.False(t, deleteCalled, "terminating pod with stopped helper must not be re-deleted")

			// Verify backoff was NOT charged by reconciling a fresh non-terminating Pod with a new UID at the same timestamp:
			// it must be deleted immediately with no backoff error.
			desiredFresh, podFresh := makePod("test-cluster-0-fresh", "uid-fresh", false)
			cFresh := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
				WithStatusSubresource(cluster).
				WithObjects(cluster.DeepCopy(), podFresh).Build()
			rFresh := New(cFresh, cFresh, cluster.DeepCopy(), provider).WithPodRecoveryBackoff(backoff)
			rFresh.CruiseControlScalerFactory = controllerMocks.NewMockScaleFactory(mockCC)
			require.NoError(t, rFresh.reconcileBrokerPodUpdate(logr.Discard(), desiredFresh, podFresh, reflect.TypeOf(desiredFresh), false))
			require.True(t, apierrors.IsNotFound(cFresh.Get(ctx, client.ObjectKeyFromObject(podFresh), &corev1.Pod{})),
				"subsequent distinct UID must be deleted immediately because terminating pod must not charge backoff")
		})
	}
}

func TestDiskRemovalPendingBrokerConfigMapHandling(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	scheduledAt := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	makeSetup := func(t *testing.T, existingBroker1CM bool) (*v1beta1.KafkaCluster, client.Client, *corev1.Pod, *corev1.ConfigMap) {
		t.Helper()
		cluster := newRecoveryTestCluster(0, 1)
		// Broker 0 has a disk removal in progress (/kafka-logs-1 draining).
		setVolumeState(cluster, "0", "/kafka-logs-1", v1beta1.GracefulDiskRemovalRunning)
		// Broker 1 has a storage change adding a second disk (/kafka-logs-1).
		cluster.Spec.Brokers[1].BrokerConfig.StorageConfigs = append(
			cluster.Spec.Brokers[1].BrokerConfig.StorageConfigs,
			v1beta1.StorageConfig{
				MountPath: "/kafka-logs-1",
				PvcSpec: &corev1.PersistentVolumeClaimSpec{
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
					},
				},
			},
		)

		healthyPod0 := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-0-running",
				Namespace: cluster.Namespace,
				Labels:    brokerTestLabels(cluster.Name, "0"),
			},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: kafkaContainerName, Image: "kafka:3.9.0"}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
		setClusterControllerOwnerRef(healthyPod0, cluster)
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(healthyPod0))

		// Broker 1 has an older scheduled Pending pod still within the 60s startup grace period.
		pendingPod1 := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "test-cluster-1-pending",
				Namespace:         cluster.Namespace,
				CreationTimestamp: metav1.NewTime(scheduledAt),
				Labels:            brokerTestLabels(cluster.Name, "1"),
			},
			Spec: corev1.PodSpec{
				NodeName:   "node-1",
				Containers: []corev1.Container{{Name: kafkaContainerName, Image: "kafka:3.9.0"}},
			},
		}
		setClusterControllerOwnerRef(pendingPod1, cluster)
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(pendingPod1))
		pendingPod1.Status = corev1.PodStatus{
			Phase: corev1.PodPending,
			Conditions: []corev1.PodCondition{{
				Type:               corev1.PodScheduled,
				Status:             corev1.ConditionTrue,
				LastTransitionTime: metav1.NewTime(scheduledAt),
			}},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  kafkaContainerName,
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}},
			}},
		}

		objs := []client.Object{
			cluster,
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0"),
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-1", "0", "/kafka-logs-1"),
			makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0"),
			makeBoundTestPVC(t, cluster, "test-cluster-1-storage-1", "1", "/kafka-logs-1"),
			healthyPod0,
			pendingPod1,
		}
		var cm1 *corev1.ConfigMap
		if existingBroker1CM {
			cm1 = &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster-config-1",
					Namespace: cluster.Namespace,
					Labels:    brokerTestLabels(cluster.Name, "1"),
				},
				Data: map[string]string{
					"broker-config": "log.dirs=/kafka-logs-0/kafka\n",
				},
			}
			require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(cm1))
			objs = append(objs, cm1)
		}

		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(objs...).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		return cluster, c, pendingPod1, cm1
	}

	t.Run("existing ConfigMap of Pending broker not being replaced is untouched during disk removal", func(t *testing.T) {
		t.Parallel()
		cluster, c, pendingPod1, cm1 := makeSetup(t, true)
		r := New(c, c, cluster, &kafkaclient.MockedProvider{})
		r.now = func() time.Time { return scheduledAt.Add(20 * time.Second) }

		err := r.Reconcile(logr.Discard())
		require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{})
		var backoffErr errorfactory.BrokerRecoveryBackoff
		require.False(t, errors.As(err, &backoffErr),
			"Pending broker in grace period with existing ConfigMap must be skipped during disk removal")

		var gotCM corev1.ConfigMap
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cm1), &gotCM))
		require.Equal(t, "log.dirs=/kafka-logs-0/kafka\n", gotCM.Data["broker-config"],
			"existing ConfigMap of a Pending broker not being replaced must not be updated during disk removal")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pendingPod1), &corev1.Pod{}))
	})

	t.Run("missing ConfigMap of Pending broker is still created during disk removal", func(t *testing.T) {
		t.Parallel()
		cluster, c, pendingPod1, _ := makeSetup(t, false)
		r := New(c, c, cluster, &kafkaclient.MockedProvider{})
		r.now = func() time.Time { return scheduledAt.Add(20 * time.Second) }

		err := r.Reconcile(logr.Discard())
		require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{})

		var gotCM corev1.ConfigMap
		require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: "test-cluster-config-1"}, &gotCM),
			"missing ConfigMap of a Pending broker must still be created during disk removal")
		require.Contains(t, gotCM.Data["broker-config"], "/kafka-logs-0/kafka")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pendingPod1), &corev1.Pod{}))
	})

	t.Run("replaced Pending broker keeps existing ConfigMap on delete pass and updates it before creating new Pod on next pass", func(t *testing.T) {
		t.Parallel()
		cluster, _, pendingPod1, cm1 := makeSetup(t, true)
		objs := []client.Object{
			cluster,
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0"),
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-1", "0", "/kafka-logs-1"),
			makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0"),
			makeBoundTestPVC(t, cluster, "test-cluster-1-storage-1", "1", "/kafka-logs-1"),
			pendingPod1,
			cm1,
		}
		healthyPod0 := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-0-running",
				Namespace: cluster.Namespace,
				Labels:    brokerTestLabels(cluster.Name, "0"),
			},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: kafkaContainerName, Image: "kafka:3.9.0"}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
		setClusterControllerOwnerRef(healthyPod0, cluster)
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(healthyPod0))
		objs = append(objs, healthyPod0)

		podCreateCheckedCM := false
		var cmDataAtPodCreate string
		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(objs...).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if pod, ok := obj.(*corev1.Pod); ok && pod.Labels[v1beta1.BrokerIdLabelKey] == "1" {
						var storedCM corev1.ConfigMap
						if err := cl.Get(ctx, client.ObjectKeyFromObject(cm1), &storedCM); err != nil {
							return err
						}
						podCreateCheckedCM = true
						cmDataAtPodCreate = storedCM.Data["broker-config"]
					}
					return cl.Create(ctx, obj, opts...)
				},
			}).Build()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		r := New(c, c, cluster, &kafkaclient.MockedProvider{})
		// Past the 60s startup grace period so pendingPod1 is replaced now.
		r.now = func() time.Time { return scheduledAt.Add(2 * time.Minute) }

		// Pass 1: pendingPod1 is deleted, but its existing ConfigMap must remain unchanged.
		err := r.Reconcile(logr.Discard())
		require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{})

		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pendingPod1), &corev1.Pod{})),
			"obsolete Pending pod must be deleted")
		var gotCM corev1.ConfigMap
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cm1), &gotCM))
		require.Equal(t, "log.dirs=/kafka-logs-0/kafka\n", gotCM.Data["broker-config"],
			"existing ConfigMap must stay unchanged while deleting the Pending pod")

		// Pass 2: with no Pod, ConfigMap is updated to include /kafka-logs-1/kafka before Pod Create runs.
		err = r.Reconcile(logr.Discard())
		require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{})

		require.True(t, podCreateCheckedCM, "replacement pod for broker 1 must be created on the next pass")
		require.Contains(t, cmDataAtPodCreate, "/kafka-logs-1/kafka",
			"stored ConfigMap must already have the new log.dirs when Pod Create runs")
	})

	t.Run("tainted Pending broker waiting in backoff keeps its existing ConfigMap unchanged", func(t *testing.T) {
		t.Parallel()
		cluster, c, pendingPod1, cm1 := makeSetup(t, true)
		// Mark broker 1 tainted via TaintedBrokersSelector while keeping its desired spec
		// unchanged so intentChanged is false (backoff is NOT bypassed) and recovery enters backoff.
		cluster.Spec.TaintedBrokersSelector = &metav1.LabelSelector{
			MatchLabels: map[string]string{"taint": "true"},
		}
		require.NoError(t, c.Update(ctx, cluster))

		now := scheduledAt.Add(2 * time.Minute)
		backoff := NewPodRecoveryBackoffWithClock(func() time.Time { return now })
		key := brokerRecoveryKey(cluster.Namespace, cluster.Name, cluster.UID, "1")
		allow, _ := backoff.AllowDelete(key, "uid-pending-1")
		require.True(t, allow)

		r := New(c, c, cluster, &kafkaclient.MockedProvider{}).WithPodRecoveryBackoff(backoff)
		r.now = func() time.Time { return now }

		// Copy the desired pod spec and its exact last-applied annotation into pendingPod1
		// so intentChanged is false and only TaintedBrokersSelector triggers replacement.
		brokerConfig1, err := cluster.Spec.Brokers[1].GetBrokerConfig(cluster.Spec)
		require.NoError(t, err)
		desired1, err := r.desiredPodForBroker(ctx, cluster.Spec.Brokers[1], brokerConfig1, nil, -1, cluster.Spec.HeadlessServiceEnabled, false, logr.Discard())
		require.NoError(t, err)
		annotatedDesired := desired1.DeepCopy()
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(annotatedDesired))
		pendingPod1.Spec = desired1.Spec
		pendingPod1.Spec.NodeName = "node-1"
		pendingPod1.Labels = make(map[string]string, len(desired1.Labels)+1)
		for k, v := range desired1.Labels {
			pendingPod1.Labels[k] = v
		}
		pendingPod1.Labels["taint"] = "true"
		pendingPod1.Annotations = annotatedDesired.Annotations
		pendingPod1.UID = "uid-pending-2"
		require.NoError(t, c.Update(ctx, pendingPod1))

		err = r.Reconcile(logr.Discard())
		require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{})
		var backoffErr errorfactory.BrokerRecoveryBackoff
		require.ErrorAs(t, err, &backoffErr)

		// Pod still exists (in backoff) and its existing ConfigMap must not be touched.
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pendingPod1), &corev1.Pod{}))
		var gotCM corev1.ConfigMap
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cm1), &gotCM))
		require.Equal(t, "log.dirs=/kafka-logs-0/kafka\n", gotCM.Data["broker-config"],
			"existing ConfigMap of a Pending broker in backoff must remain unchanged")
	})
}

func TestDiskRemovalPendingBrokerConfigMapGetErrorReturned(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cluster := newRecoveryTestCluster(0, 1)
	cluster.Status.BrokersState["0"] = v1beta1.BrokerState{
		ConfigurationState: v1beta1.ConfigInSync,
		GracefulActionState: v1beta1.GracefulActionState{
			CruiseControlState: v1beta1.GracefulUpscaleSucceeded,
			VolumeStates: map[string]v1beta1.VolumeState{
				"/kafka-logs-1": {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRunning},
			},
		},
		Version: "3.9.0",
		Image:   "kafka:3.9.0",
	}

	pvc0a := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0")
	pvc0b := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-1", "0", "/kafka-logs-1")
	pvc1 := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
	healthyPod0 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-0-ok",
			Namespace: cluster.Namespace,
			UID:       "uid-0",
			Labels:    brokerTestLabels(cluster.Name, "0"),
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: kafkaContainerName, Image: "kafka:3.9.0"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	setClusterControllerOwnerRef(healthyPod0, cluster)
	pendingPod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-1-pending",
			Namespace: cluster.Namespace,
			UID:       "uid-1-pending",
			Labels:    brokerTestLabels(cluster.Name, "1"),
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: kafkaContainerName, Image: "kafka:3.9.0"}}},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
	setClusterControllerOwnerRef(pendingPod1, cluster)

	cmGetErr := apierrors.NewInternalError(errors.New("apiserver unavailable"))
	var getCalls int
	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
		WithStatusSubresource(cluster).
		WithObjects(cluster, pvc0a, pvc0b, pvc1, healthyPod0, pendingPod1).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.ConfigMap); ok && key.Name == "test-cluster-config-1" {
					getCalls++
					if getCalls == 1 {
						return cmGetErr
					}
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	r := New(c, c, cluster, &kafkaclient.MockedProvider{})
	err := r.Reconcile(logr.Discard())
	require.ErrorIs(t, err, cmGetErr)
}

func TestHeadlessKRaftRollingRestartPrioritizesStoppedHelperController(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	buildControllerPod := func(t *testing.T, r *Reconciler, cluster *v1beta1.KafkaCluster, broker v1beta1.Broker, podReady, kafkaReady, helperStopped bool) *corev1.Pod {
		t.Helper()
		bCfg, err := broker.GetBrokerConfig(cluster.Spec)
		require.NoError(t, err)
		desired, err := r.desiredPodForBroker(ctx, broker, bCfg, nil, -1, cluster.Spec.HeadlessServiceEnabled, false, logr.Discard())
		require.NoError(t, err)
		// Modify image in existing pod so every controller needs a spec-change rolling restart.
		desired.Spec.Containers[0].Image = "kafka:3.8.0"
		desired.Spec.Containers = append(desired.Spec.Containers, corev1.Container{Name: "helper", Image: "helper:v1"})
		desired.Name = fmt.Sprintf("%s-%d-pod", cluster.Name, broker.Id)
		desired.UID = types.UID(fmt.Sprintf("uid-%d", broker.Id))
		setClusterControllerOwnerRef(desired, cluster)
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(desired))

		readyStatus := corev1.ConditionFalse
		if podReady {
			readyStatus = corev1.ConditionTrue
		}
		helperStatus := corev1.ContainerStatus{
			Name:  "helper",
			Ready: true,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}
		if helperStopped {
			helperStatus.Ready = false
			helperStatus.State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"}}
		}
		desired.Status = corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: readyStatus},
				{Type: corev1.ContainersReady, Status: readyStatus},
			},
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: kafkaContainerName, Ready: kafkaReady, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
				helperStatus,
			},
		}
		return desired
	}

	t.Run("last controller with stopped helper is replaced first, then healthy controllers continue", func(t *testing.T) {
		t.Parallel()
		cluster := newKRaftQuorumTestCluster(true, []int32{0, 1, 2}, nil)
		cluster.Status.ClusterID = "test-kraft-cluster-id"
		pvc0 := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0")
		pvc1 := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
		pvc2 := makeBoundTestPVC(t, cluster, "test-cluster-2-storage-0", "2", "/kafka-logs-0")

		baseClient := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, pvc0, pvc1, pvc2).Build()
		require.NoError(t, baseClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), baseClient, cluster)
		require.NoError(t, err)
		provider := &kafkaclient.MockedProvider{}
		provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)

		r := New(baseClient, baseClient, cluster, provider)
		pod0 := buildControllerPod(t, r, cluster, cluster.Spec.Brokers[0], true, true, false)
		pod1 := buildControllerPod(t, r, cluster, cluster.Spec.Brokers[1], true, true, false)
		pod2 := buildControllerPod(t, r, cluster, cluster.Spec.Brokers[2], false, true, true)
		require.NoError(t, baseClient.Create(ctx, pod0))
		require.NoError(t, baseClient.Create(ctx, pod1))
		require.NoError(t, baseClient.Create(ctx, pod2))

		// Pass 1: controller 2 (stopped helper) must be replaced first while 0 and 1 stay intact.
		err = r.Reconcile(logr.Discard())
		require.Error(t, err, "rolling upgrade gates should stop after deleting controller 2")
		require.True(t, apierrors.IsNotFound(baseClient.Get(ctx, client.ObjectKeyFromObject(pod2), &corev1.Pod{})),
			"controller 2 with stopped helper must be deleted first")
		require.NoError(t, baseClient.Get(ctx, client.ObjectKeyFromObject(pod0), &corev1.Pod{}), "controller 0 must remain until controller 2 is Ready")
		require.NoError(t, baseClient.Get(ctx, client.ObjectKeyFromObject(pod1), &corev1.Pod{}), "controller 1 must remain until controller 2 is Ready")

		// Pass 2: recreates controller 2; mark it Ready, then Pass 3 continues with controller 0.
		_ = r.Reconcile(logr.Discard())
		var pods2 corev1.PodList
		require.NoError(t, baseClient.List(ctx, &pods2, client.InNamespace(cluster.Namespace), client.MatchingLabels(brokerTestLabels(cluster.Name, "2"))))
		require.Len(t, pods2.Items, 1)
		newPod2 := &pods2.Items[0]
		newPod2.Status = corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: kafkaContainerName, Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			},
		}
		require.NoError(t, baseClient.Status().Update(ctx, newPod2))

		_ = r.Reconcile(logr.Discard())
		require.True(t, apierrors.IsNotFound(baseClient.Get(ctx, client.ObjectKeyFromObject(pod0), &corev1.Pod{})),
			"controller 0 should now be replaced once controller 2 is Ready")
		require.NoError(t, baseClient.Get(ctx, client.ObjectKeyFromObject(newPod2), &corev1.Pod{}),
			"recreated controller 2 must remain intact")
	})

	t.Run("two controllers with stopped helper and ready kafka allow replacing one in headless mode", func(t *testing.T) {
		t.Parallel()
		cluster := newKRaftQuorumTestCluster(true, []int32{0, 1, 2}, nil)
		cluster.Status.ClusterID = "test-kraft-cluster-id"
		pvc0 := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0")
		pvc1 := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
		pvc2 := makeBoundTestPVC(t, cluster, "test-cluster-2-storage-0", "2", "/kafka-logs-0")

		baseClient := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(cluster, pvc0, pvc1, pvc2).Build()
		require.NoError(t, baseClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), baseClient, cluster)
		require.NoError(t, err)
		provider := &kafkaclient.MockedProvider{}
		provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)

		r := New(baseClient, baseClient, cluster, provider)
		pod0 := buildControllerPod(t, r, cluster, cluster.Spec.Brokers[0], true, true, false)
		pod1 := buildControllerPod(t, r, cluster, cluster.Spec.Brokers[1], false, true, true)
		pod2 := buildControllerPod(t, r, cluster, cluster.Spec.Brokers[2], false, true, true)
		require.NoError(t, baseClient.Create(ctx, pod0))
		require.NoError(t, baseClient.Create(ctx, pod1))
		require.NoError(t, baseClient.Create(ctx, pod2))

		_ = r.Reconcile(logr.Discard())
		err1 := baseClient.Get(ctx, client.ObjectKeyFromObject(pod1), &corev1.Pod{})
		err2 := baseClient.Get(ctx, client.ObjectKeyFromObject(pod2), &corev1.Pod{})
		require.True(t, apierrors.IsNotFound(err1) != apierrors.IsNotFound(err2),
			"exactly one of the two stopped-helper controllers must be deleted while the peer has Ready kafka")
		require.NoError(t, baseClient.Get(ctx, client.ObjectKeyFromObject(pod0), &corev1.Pod{}))
	})
}

func TestRecoveryOnlyUsesDirectClientForPodsAndConfigMap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	scheduledAt := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	newSetup := func(t *testing.T) (*v1beta1.KafkaCluster, *corev1.Pod, *corev1.Pod, *corev1.ConfigMap, []client.Object) {
		t.Helper()
		cluster := newRecoveryTestCluster(0, 1)
		setVolumeState(cluster, "0", "/kafka-logs-1", v1beta1.GracefulDiskRemovalRunning)
		cluster.Spec.Brokers[1].ReadOnlyConfig = "num.network.threads=9"

		pod0 := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-0-running",
				Namespace: cluster.Namespace,
				Labels:    brokerTestLabels(cluster.Name, "0"),
			},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: kafkaContainerName, Image: "kafka:3.9.0"}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
		setClusterControllerOwnerRef(pod0, cluster)

		pendingPod1 := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "test-cluster-1-pending",
				Namespace:         cluster.Namespace,
				CreationTimestamp: metav1.NewTime(scheduledAt),
				Labels:            brokerTestLabels(cluster.Name, "1"),
			},
			Spec: corev1.PodSpec{
				NodeName:   "node-1",
				Containers: []corev1.Container{{Name: kafkaContainerName, Image: "kafka:3.9.0"}},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
				Conditions: []corev1.PodCondition{{
					Type:               corev1.PodScheduled,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: metav1.NewTime(scheduledAt),
				}},
			},
		}
		setClusterControllerOwnerRef(pendingPod1, cluster)

		cm1 := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-config-1",
				Namespace: cluster.Namespace,
				Labels:    brokerTestLabels(cluster.Name, "1"),
			},
			Data: map[string]string{"broker-config": "log.dirs=/kafka-logs-0/kafka\n"},
		}
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(cm1))

		pvcs := []client.Object{
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0"),
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-1", "0", "/kafka-logs-1"),
			makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0"),
		}
		return cluster, pod0, pendingPod1, cm1, pvcs
	}

	t.Run("stale cache missing Pending Pod does not overwrite existing ConfigMap", func(t *testing.T) {
		t.Parallel()
		cluster, pod0, pendingPod1, cm1, pvcs := newSetup(t)
		directObjs := append([]client.Object{cluster, pod0, pendingPod1, cm1}, pvcs...)
		directClient := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(directObjs...).Build()
		// Cache client returns empty Pod list for broker 1 (stale cache) while writes still hit directClient.
		staleCache := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(append([]client.Object{cluster.DeepCopy(), pod0.DeepCopy(), cm1.DeepCopy()}, pvcs...)...).Build()
		require.NoError(t, staleCache.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		r := New(staleCache, directClient, cluster, &kafkaclient.MockedProvider{})
		r.now = func() time.Time { return scheduledAt.Add(20 * time.Second) }

		err := r.Reconcile(logr.Discard())
		require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{})

		var gotCM corev1.ConfigMap
		require.NoError(t, staleCache.Get(ctx, client.ObjectKeyFromObject(cm1), &gotCM))
		require.Equal(t, "log.dirs=/kafka-logs-0/kafka\n", gotCM.Data["broker-config"],
			"ConfigMap must stay unchanged when DirectClient sees the Pending Pod")
	})

	t.Run("stale cache missing ConfigMap does not overwrite ConfigMap present in DirectClient", func(t *testing.T) {
		t.Parallel()
		cluster, pod0, pendingPod1, cm1, pvcs := newSetup(t)
		directObjs := append([]client.Object{cluster, pod0, pendingPod1, cm1}, pvcs...)
		directClient := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(directObjs...).Build()

		// Stale cache does not have cm1, so a cached Get returns NotFound; intercept Create to catch unwanted write.
		cmCreateAttempted := false
		staleCache := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithStatusSubresource(cluster).
			WithObjects(append([]client.Object{cluster.DeepCopy(), pod0.DeepCopy(), pendingPod1.DeepCopy()}, pvcs...)...).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if cm, ok := obj.(*corev1.ConfigMap); ok && cm.Name == cm1.Name {
						cmCreateAttempted = true
					}
					return cl.Create(ctx, obj, opts...)
				},
			}).Build()
		require.NoError(t, staleCache.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

		r := New(staleCache, directClient, cluster, &kafkaclient.MockedProvider{})
		r.now = func() time.Time { return scheduledAt.Add(20 * time.Second) }

		err := r.Reconcile(logr.Discard())
		require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{})
		require.False(t, cmCreateAttempted, "must not write ConfigMap when DirectClient already sees it")
	})
}

func TestForeignFailedPodDoesNotTriggerWriteForHealthyBrokerInRecoveryOnlyMode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cluster := newRecoveryTestCluster(0, 1)
	setVolumeState(cluster, "0", "/kafka-logs-1", v1beta1.GracefulDiskRemovalRunning)
	cluster.Spec.Brokers[1].ReadOnlyConfig = "num.network.threads=9"

	pod0 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-0-running",
			Namespace: cluster.Namespace,
			Labels:    brokerTestLabels(cluster.Name, "0"),
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: kafkaContainerName, Image: "kafka:3.9.0"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	setClusterControllerOwnerRef(pod0, cluster)

	healthyPod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-1-healthy",
			Namespace: cluster.Namespace,
			UID:       "uid-1-healthy",
			Labels:    brokerTestLabels(cluster.Name, "1"),
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: kafkaContainerName, Image: "kafka:3.9.0"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	setClusterControllerOwnerRef(healthyPod1, cluster)

	isCtrl := true
	foreignFailedPod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-1-foreign-failed",
			Namespace: cluster.Namespace,
			UID:       "uid-1-foreign",
			Labels:    brokerTestLabels(cluster.Name, "1"),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: v1beta1.GroupVersion.String(),
				Kind:       "KafkaCluster",
				Name:       cluster.Name,
				UID:        "other-cluster-uid",
				Controller: &isCtrl,
			}},
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: kafkaContainerName, Image: "kafka:3.9.0"}}},
		Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
	}

	cm1 := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-config-1",
			Namespace: cluster.Namespace,
			Labels:    brokerTestLabels(cluster.Name, "1"),
		},
		Data: map[string]string{"broker-config": "log.dirs=/kafka-logs-0/kafka\n"},
	}
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(cm1))

	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
		WithStatusSubresource(cluster).
		WithObjects(
			cluster,
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0"),
			makeBoundTestPVC(t, cluster, "test-cluster-0-storage-1", "0", "/kafka-logs-1"),
			makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0"),
			pod0, healthyPod1, foreignFailedPod1, cm1,
		).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	r := New(c, c, cluster, &kafkaclient.MockedProvider{})
	err := r.Reconcile(logr.Discard())
	require.ErrorAs(t, err, &errorfactory.CruiseControlTaskRunning{})

	var gotCM corev1.ConfigMap
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cm1), &gotCM))
	require.Equal(t, "log.dirs=/kafka-logs-0/kafka\n", gotCM.Data["broker-config"],
		"foreign failed Pod must not trigger ConfigMap write for healthy broker in recovery-only mode")
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(healthyPod1), &corev1.Pod{}))
}

func TestHeadlessKRaftFailedControllerRecoversAheadOfStoppedHelperPeer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cluster := newKRaftQuorumTestCluster(true, []int32{0, 1, 2}, nil)
	cluster.Status.ClusterID = "test-kraft-cluster-id"
	pvc0 := makeBoundTestPVC(t, cluster, "test-cluster-0-storage-0", "0", "/kafka-logs-0")
	pvc1 := makeBoundTestPVC(t, cluster, "test-cluster-1-storage-0", "1", "/kafka-logs-0")
	pvc2 := makeBoundTestPVC(t, cluster, "test-cluster-2-storage-0", "2", "/kafka-logs-0")

	baseClient := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
		WithStatusSubresource(cluster).
		WithObjects(cluster, pvc0, pvc1, pvc2).Build()
	require.NoError(t, baseClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), baseClient, cluster)
	require.NoError(t, err)
	provider := &kafkaclient.MockedProvider{}
	provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)

	r := New(baseClient, baseClient, cluster, provider)

	makeCtrlPod := func(broker v1beta1.Broker, phase corev1.PodPhase, podReady, kafkaReady, helperStopped bool) *corev1.Pod {
		bCfg, err := broker.GetBrokerConfig(cluster.Spec)
		require.NoError(t, err)
		desired, err := r.desiredPodForBroker(ctx, broker, bCfg, nil, -1, cluster.Spec.HeadlessServiceEnabled, false, logr.Discard())
		require.NoError(t, err)
		desired.Spec.Containers = append(desired.Spec.Containers, corev1.Container{Name: "helper", Image: "helper:v1"})
		desired.Name = fmt.Sprintf("%s-%d-pod", cluster.Name, broker.Id)
		desired.UID = types.UID(fmt.Sprintf("uid-%d", broker.Id))
		setClusterControllerOwnerRef(desired, cluster)
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(desired))

		readyCond := corev1.ConditionFalse
		if podReady {
			readyCond = corev1.ConditionTrue
		}
		helperStatus := corev1.ContainerStatus{
			Name:  "helper",
			Ready: true,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}
		if helperStopped {
			helperStatus.Ready = false
			helperStatus.State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}}
		}
		kafkaStatus := corev1.ContainerStatus{
			Name:  kafkaContainerName,
			Ready: kafkaReady,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}
		if phase == corev1.PodFailed {
			kafkaStatus.Ready = false
			kafkaStatus.State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "Error"}}
		}
		desired.Status = corev1.PodStatus{
			Phase: phase,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: readyCond},
				{Type: corev1.ContainersReady, Status: readyCond},
			},
			ContainerStatuses: []corev1.ContainerStatus{kafkaStatus, helperStatus},
		}
		return desired
	}

	// Controller 0 (first in spec) has a stopped helper and Ready kafka; controller 1 is healthy; controller 2 (last) is Failed.
	pod0 := makeCtrlPod(cluster.Spec.Brokers[0], corev1.PodRunning, false, true, true)
	pod1 := makeCtrlPod(cluster.Spec.Brokers[1], corev1.PodRunning, true, true, false)
	pod2 := makeCtrlPod(cluster.Spec.Brokers[2], corev1.PodFailed, false, false, false)
	require.NoError(t, baseClient.Create(ctx, pod0))
	require.NoError(t, baseClient.Create(ctx, pod1))
	require.NoError(t, baseClient.Create(ctx, pod2))

	// Pass 1: Failed controller 2 must be deleted first; controller 0 waits for quorum.
	err = r.Reconcile(logr.Discard())
	require.Error(t, err)
	require.True(t, apierrors.IsNotFound(baseClient.Get(ctx, client.ObjectKeyFromObject(pod2), &corev1.Pod{})),
		"failed controller 2 must be replaced in the first pass ahead of stopped-helper controller 0")
	require.NoError(t, baseClient.Get(ctx, client.ObjectKeyFromObject(pod0), &corev1.Pod{}),
		"stopped-helper controller 0 must wait while peer controller 2 is not Ready")
	require.NoError(t, baseClient.Get(ctx, client.ObjectKeyFromObject(pod1), &corev1.Pod{}))

	// Pass 2: recreates controller 2; mark it PodReady, then Pass 3 replaces controller 0.
	_ = r.Reconcile(logr.Discard())
	var pods2 corev1.PodList
	require.NoError(t, baseClient.List(ctx, &pods2, client.InNamespace(cluster.Namespace), client.MatchingLabels(brokerTestLabels(cluster.Name, "2"))))
	require.Len(t, pods2.Items, 1)
	newPod2 := &pods2.Items[0]
	newPod2.Status = corev1.PodStatus{
		Phase:      corev1.PodRunning,
		Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		ContainerStatuses: []corev1.ContainerStatus{
			{Name: kafkaContainerName, Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
		},
	}
	require.NoError(t, baseClient.Status().Update(ctx, newPod2))

	_ = r.Reconcile(logr.Discard())
	require.True(t, apierrors.IsNotFound(baseClient.Get(ctx, client.ObjectKeyFromObject(pod0), &corev1.Pod{})),
		"stopped-helper controller 0 must be replaced once peer controller 2 is Ready")
	require.NoError(t, baseClient.Get(ctx, client.ObjectKeyFromObject(newPod2), &corev1.Pod{}))
}

func TestBrokerPodLabelUpdateUsesUnstructuredUpdateWithoutPatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	makeSetup := func(t *testing.T) (*v1beta1.KafkaCluster, *corev1.Pod, *corev1.Pod) {
		t.Helper()
		cluster := newRecoveryTestCluster(0)
		cluster.Spec.Brokers[0].BrokerConfig.Image = "kafka:v1"
		currentPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "test-cluster-0-abc",
				Namespace:       cluster.Namespace,
				UID:             types.UID("pod-uid-1"),
				ResourceVersion: "77",
				Labels:          brokerTestLabels(cluster.Name, "0"),
			},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: kafkaContainerName, Image: "kafka:v1"}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
		currentPod.Labels["remove-me"] = "gone"
		currentPod.Labels["keep-me"] = "same"
		setClusterControllerOwnerRef(currentPod, cluster)
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(currentPod))

		desiredPod := currentPod.DeepCopy()
		desiredPod.Annotations = nil
		desiredPod.Labels["added"] = "v2"
		delete(desiredPod.Labels, "remove-me")
		return cluster, currentPod, desiredPod
	}

	t.Run("updates labels via unstructured Update, never calls Patch, and preserves unknown spec fields", func(t *testing.T) {
		t.Parallel()
		cluster, currentPod, desiredPod := makeSetup(t)

		var updatedUnstructured *unstructured.Unstructured
		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
			WithObjects(cluster, currentPod).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(_ context.Context, _ client.WithWatch, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
					if obj.GetObjectKind().GroupVersionKind().Kind == "Pod" {
						t.Fatalf("unexpected Pod Patch call on %s", obj.GetName())
					}
					if _, ok := obj.(*corev1.Pod); ok {
						t.Fatalf("unexpected Pod Patch call on %s", obj.GetName())
					}
					return errors.New("unexpected Patch")
				},
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := cl.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if u, ok := obj.(*unstructured.Unstructured); ok && u.GetKind() == "Pod" {
						spec, _ := u.Object["spec"].(map[string]any)
						if spec == nil {
							spec = map[string]any{}
							u.Object["spec"] = spec
						}
						spec["futureUnknownField"] = "preserve-me"
					}
					return nil
				},
				Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if u, ok := obj.(*unstructured.Unstructured); ok && u.GetKind() == "Pod" {
						updatedUnstructured = u.DeepCopy()
					}
					return cl.Update(ctx, obj, opts...)
				},
			}).Build()

		r := New(c, c, cluster, &kafkaclient.MockedProvider{})
		require.NoError(t, r.reconcileBrokerPodUpdate(logr.Discard(), desiredPod, currentPod, reflect.TypeOf(desiredPod), false))

		require.NotNil(t, updatedUnstructured, "label update must call Update with an *unstructured.Unstructured Pod")
		spec, ok := updatedUnstructured.Object["spec"].(map[string]any)
		require.True(t, ok)
		require.Equal(t, "preserve-me", spec["futureUnknownField"], "unknown spec fields on live Pod must be preserved")
		require.Equal(t, "v2", updatedUnstructured.GetLabels()["added"])
		require.Equal(t, "same", updatedUnstructured.GetLabels()["keep-me"])
		require.NotContains(t, updatedUnstructured.GetLabels(), "remove-me")
		require.NotEmpty(t, updatedUnstructured.GetAnnotations()[patch.LastAppliedConfig])

		var got corev1.Pod
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(currentPod), &got))
		require.Equal(t, currentPod.UID, got.UID)
		require.Equal(t, "v2", got.Labels["added"])
		require.NotContains(t, got.Labels, "remove-me")
	})

	t.Run("returns ResourceNotReady conflict when live Pod UID or ResourceVersion changed before Update", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name   string
			mutate func(*corev1.Pod)
		}{
			{name: "UID mismatch", mutate: func(p *corev1.Pod) { p.UID = "different-uid" }},
			{name: "ResourceVersion mismatch", mutate: func(p *corev1.Pod) { p.ResourceVersion = "88" }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				cluster, currentPod, desiredPod := makeSetup(t)
				liveCopy := currentPod.DeepCopy()
				tc.mutate(liveCopy)

				updateCalled := false
				c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
					WithObjects(cluster, liveCopy).
					WithInterceptorFuncs(interceptor.Funcs{
						Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
							t.Fatal("Patch must not be called")
							return nil
						},
						Update: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.UpdateOption) error {
							updateCalled = true
							return nil
						},
					}).Build()

				r := New(c, c, cluster, &kafkaclient.MockedProvider{})
				err := r.reconcileBrokerPodUpdate(logr.Discard(), desiredPod, currentPod, reflect.TypeOf(desiredPod), false)
				require.ErrorAs(t, err, &errorfactory.ResourceNotReady{})
				require.False(t, updateCalled, "Update must not be called when live Pod UID/RV already changed")
			})
		}
	})
}
