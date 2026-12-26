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
	"slices"
	"testing"
	"time"

	"emperror.dev/errors"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	apiutil "github.com/banzaicloud/koperator/api/util"
	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/internal/testutil/scalemocks"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	"github.com/banzaicloud/koperator/pkg/scale"
)

// dataKafka is a Kafka client that reports the given replicas. It is its own provider.
type dataKafka struct {
	kafkaclient.KafkaClient
	assignments kafkaclient.ReplicaAssignments
	logDirs     map[string]kafkaclient.LogDir
	err         error
}

func (k *dataKafka) NewFromCluster(client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
	return k, func() {}, nil
}

// LiveBrokers reports broker 0 if the test does not say which brokers are live.
func (k *dataKafka) LiveBrokers(context.Context) ([]int32, error) {
	if len(k.assignments.Live) == 0 {
		return []int32{0}, k.err
	}
	return k.assignments.Live, k.err
}

func (k *dataKafka) ReplicaAssignments(context.Context, int32) (kafkaclient.ReplicaAssignments, error) {
	return k.assignments, k.err
}

func (k *dataKafka) LogDirs(int32) (map[string]kafkaclient.LogDir, error) { return k.logDirs, k.err }

func assigned(live ...int32) kafkaclient.ReplicaAssignments {
	return kafkaclient.ReplicaAssignments{Live: live, Assigned: map[int32]bool{1: true}}
}

// TestRemovedBrokerIsKeptUnlessItsDataIsProvenUnused removes broker 1 from a cluster of broker 0.
func TestRemovedBrokerIsKeptUnlessItsDataIsProvenUnused(t *testing.T) {
	t.Parallel()

	const opName = "remove-broker"
	operation := func(mutate func(*v1alpha1.CruiseControlOperation)) *v1alpha1.CruiseControlOperation {
		op := &v1alpha1.CruiseControlOperation{
			ObjectMeta: metav1.ObjectMeta{Name: opName, Namespace: "kafka"},
			Status: v1alpha1.CruiseControlOperationStatus{CurrentTask: &v1alpha1.CruiseControlTask{
				Operation: v1alpha1.OperationRemoveBroker,
				State:     v1beta1.CruiseControlTaskCompleted,
				Finished:  &metav1.Time{Time: time.Now().Add(-time.Hour)},
			}},
		}
		if mutate != nil {
			mutate(op)
		}
		return op
	}

	testCases := []struct {
		name          string
		kafka         dataKafka
		state         v1beta1.CruiseControlState // empty: the broker has no status
		noPod         bool
		podReady      bool
		emptyDir      bool
		pvcDeleted    bool
		pvcGone       bool
		operation     *v1alpha1.CruiseControlOperation
		mutatePVC     func(*corev1.PersistentVolumeClaim)
		wantDeleted   bool
		wantState     v1beta1.CruiseControlState
		wantOperation bool
	}{
		{
			name:        "drained and empty broker is deleted",
			kafka:       dataKafka{},
			state:       v1beta1.GracefulDownscaleSucceeded,
			wantDeleted: true,
		},
		{
			name:      "replicas left: keep and drain again",
			kafka:     dataKafka{assignments: assigned(0, 1), logDirs: map[string]kafkaclient.LogDir{"/kafka-logs/kafka": {Replicas: 2}}},
			state:     v1beta1.GracefulDownscaleSucceeded,
			wantState: v1beta1.GracefulDownscaleRequired,
		},
		{
			name:      "Kafka cannot tell: keep",
			kafka:     dataKafka{err: errors.New("unreachable")},
			state:     v1beta1.GracefulDownscaleSucceeded,
			wantState: v1beta1.GracefulDownscaleSucceeded,
		},
		{
			name: "log dirs disagree with metadata: keep",
			kafka: dataKafka{
				assignments: kafkaclient.ReplicaAssignments{Live: []int32{0, 1}},
				logDirs:     map[string]kafkaclient.LogDir{"/kafka-logs/kafka": {Replicas: 2}},
			},
			state:     v1beta1.GracefulDownscaleSucceeded,
			wantState: v1beta1.GracefulDownscaleSucceeded,
		},
		{
			name:      "live broker that reports no log dirs: keep",
			kafka:     dataKafka{assignments: kafkaclient.ReplicaAssignments{Live: []int32{0, 1}}},
			state:     v1beta1.GracefulDownscaleSucceeded,
			wantState: v1beta1.GracefulDownscaleSucceeded,
		},
		{
			name:      "PVC controlled by another owner is data",
			kafka:     dataKafka{assignments: assigned(0, 1)},
			state:     v1beta1.GracefulDownscaleRunning,
			podReady:  true,
			mutatePVC: func(pvc *corev1.PersistentVolumeClaim) { pvc.OwnerReferences[0].UID = "restored-elsewhere" },
			wantState: v1beta1.GracefulDownscaleRunning,
		},
		{
			name:      "PVC without mount path annotation is data",
			kafka:     dataKafka{assignments: assigned(0, 1)},
			state:     v1beta1.GracefulDownscaleRunning,
			podReady:  true,
			mutatePVC: func(pvc *corev1.PersistentVolumeClaim) { pvc.Annotations = nil },
			wantState: v1beta1.GracefulDownscaleRunning,
		},
		{
			name:      "mounted claim without the broker labels is data",
			kafka:     dataKafka{assignments: assigned(0, 1)},
			state:     v1beta1.GracefulDownscaleRunning,
			podReady:  true,
			mutatePVC: func(pvc *corev1.PersistentVolumeClaim) { pvc.Labels = nil },
			wantState: v1beta1.GracefulDownscaleRunning,
		},
		{
			name:          "errorPolicy ignore: keep and do not drain again",
			kafka:         dataKafka{assignments: assigned(0, 1)},
			state:         v1beta1.GracefulDownscaleSucceeded,
			operation:     operation(func(op *v1alpha1.CruiseControlOperation) { op.Spec.ErrorPolicy = v1alpha1.ErrorPolicyIgnore }),
			wantState:     v1beta1.GracefulDownscaleSucceeded,
			wantOperation: true,
		},
		{
			name:  "drain finished just now: wait before the next one",
			kafka: dataKafka{assignments: assigned(0, 1)},
			state: v1beta1.GracefulDownscaleSucceeded,
			operation: operation(func(op *v1alpha1.CruiseControlOperation) {
				op.Status.CurrentTask.Finished = &metav1.Time{Time: time.Now()}
			}),
			wantState:     v1beta1.GracefulDownscaleSucceeded,
			wantOperation: true,
		},
		{
			name:      "broker without status that holds replicas",
			kafka:     dataKafka{assignments: assigned(0)},
			wantState: v1beta1.GracefulDownscaleRequired,
		},
		{
			name:      "dead broker that was still upscaling and holds replicas",
			kafka:     dataKafka{assignments: assigned(0)},
			state:     v1beta1.GracefulUpscaleRequired,
			wantState: v1beta1.GracefulDownscaleRequired,
		},
		{
			name:      "drained broker without pod that holds replicas",
			kafka:     dataKafka{assignments: assigned(0)},
			state:     v1beta1.GracefulDownscaleSucceeded,
			noPod:     true,
			wantState: v1beta1.GracefulDownscaleRequired,
		},
		{
			name:      "emptyDir data is protected too",
			kafka:     dataKafka{assignments: assigned(0, 1), logDirs: map[string]kafkaclient.LogDir{"/kafka-logs/kafka": {Replicas: 2}}},
			state:     v1beta1.GracefulDownscaleSucceeded,
			emptyDir:  true,
			wantState: v1beta1.GracefulDownscaleRequired,
		},
		{
			name:       "dead broker whose PVC is being deleted by hand",
			kafka:      dataKafka{assignments: assigned(0)},
			state:      v1beta1.GracefulDownscaleRunning,
			pvcDeleted: true,
			operation: operation(func(op *v1alpha1.CruiseControlOperation) {
				op.Status.CurrentTask.State = v1beta1.CruiseControlTaskInExecution
				op.Status.CurrentTask.Finished = nil
			}),
			wantDeleted: true,
		},
		{
			name:        "dead broker whose PVC is gone keeps a finished operation",
			kafka:       dataKafka{assignments: assigned(0)},
			state:       v1beta1.GracefulDownscaleCompletedWithError,
			pvcGone:     true,
			operation:   operation(nil),
			wantDeleted: true, wantOperation: true,
		},
		{
			name:       "live broker finishes its drain although its PVC is being deleted",
			kafka:      dataKafka{assignments: assigned(0, 1)},
			state:      v1beta1.GracefulDownscaleRunning,
			podReady:   true,
			pvcDeleted: true,
			wantState:  v1beta1.GracefulDownscaleRunning,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()

			cluster := newRecoveryTestCluster(0)
			cluster.Namespace = "kafka"
			if tc.state != "" {
				gracefulState := v1beta1.GracefulActionState{CruiseControlState: tc.state}
				if tc.operation != nil {
					gracefulState.CruiseControlOperationReference = &corev1.LocalObjectReference{Name: opName}
				}
				cluster.Status.BrokersState["1"] = v1beta1.BrokerState{GracefulActionState: gracefulState}
			}

			pvc := makeBoundTestPVC(t, cluster, "storage-1", "1", "/kafka-logs")
			setClusterControllerOwnerRef(pvc, cluster)
			if tc.pvcDeleted {
				pvc.Finalizers = []string{"kubernetes.io/pvc-protection"}
				pvc.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			}
			if tc.mutatePVC != nil {
				tc.mutatePVC(pvc)
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "broker-1", Namespace: cluster.Namespace, UID: "pod-uid", Labels: brokerTestLabels(cluster.Name, "1"),
				},
				Spec: corev1.PodSpec{Volumes: []corev1.Volume{{
					Name: kafkaDataVolumeMount + "-0",
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvc.Name},
					},
				}}},
			}
			if tc.emptyDir {
				pod.Spec.Volumes[0].VolumeSource = corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
			}
			if tc.podReady {
				pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			}
			setClusterControllerOwnerRef(pod, cluster)

			objects := []client.Object{cluster}
			if !tc.noPod {
				objects = append(objects, pod)
			}
			if !tc.pvcGone && !tc.emptyDir {
				objects = append(objects, pvc)
			}
			if tc.operation != nil {
				objects = append(objects, tc.operation)
			}
			scheme := newKafkaTestScheme(t)
			require.NoError(t, v1alpha1.AddToScheme(scheme))
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithStatusSubresource(cluster).WithObjects(objects...).Build()
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

			r := New(c, c, cluster, &tc.kafka)
			r.CruiseControlScalerFactory = func(context.Context, *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
				return nil, errors.New("unavailable")
			}
			// Without a status or while upscaling, the removal also needs Cruise Control.
			if tc.state == "" || tc.state == v1beta1.GracefulUpscaleRequired {
				r.CruiseControlScalerFactory = scalerWithoutBrokers(t)
			}

			require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))

			latest := &v1beta1.KafkaCluster{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), latest))
			brokerState, hasStatus := latest.Status.BrokersState["1"]
			podErr := c.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{})
			if tc.wantDeleted {
				require.False(t, hasStatus, "broker status")
				require.True(t, apierrors.IsNotFound(podErr), "pod: %v", podErr)
			} else {
				require.Equal(t, tc.wantState, brokerState.GracefulActionState.CruiseControlState)
				if !tc.noPod {
					require.NoError(t, podErr, "pod must be kept")
				}
				if !tc.emptyDir {
					kept := &corev1.PersistentVolumeClaim{}
					require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pvc), kept), "PVC must be kept")
					require.Equal(t, tc.pvcDeleted, kept.DeletionTimestamp != nil)
				}
			}
			if tc.operation != nil {
				err := c.Get(ctx, client.ObjectKeyFromObject(tc.operation), &v1alpha1.CruiseControlOperation{})
				require.Equal(t, tc.wantOperation, err == nil, "operation: %v", err)
			}
		})
	}
}

// TestRemovedDiskIsKeptUnlessItsDataIsProvenUnused removes /kafka-logs from broker 0, which keeps /kafka-data.
func TestRemovedDiskIsKeptUnlessItsDataIsProvenUnused(t *testing.T) {
	t.Parallel()

	dirs := func(replicas int, err error) map[string]kafkaclient.LogDir {
		return map[string]kafkaclient.LogDir{"/kafka-logs/kafka": {Replicas: replicas, Err: err}}
	}
	testCases := []struct {
		name       string
		kafka      dataKafka
		state      v1beta1.CruiseControlVolumeState
		podReady   bool
		pvcDeleted bool
		pvcGone    bool
		noMount    bool // the PVC lost its mount path annotation
		wantPVC    bool
		wantState  v1beta1.CruiseControlVolumeState // empty: the volume state is dropped
	}{
		{
			name:  "empty disk is deleted",
			kafka: dataKafka{logDirs: dirs(0, nil)},
			state: v1beta1.GracefulDiskRemovalSucceeded,
		},
		{
			name:      "replicas left: keep and remove again",
			kafka:     dataKafka{logDirs: dirs(3, nil)},
			state:     v1beta1.GracefulDiskRemovalSucceeded,
			wantPVC:   true,
			wantState: v1beta1.GracefulDiskRemovalRequired,
		},
		{
			name:      "broker cannot tell: keep",
			kafka:     dataKafka{err: errors.New("unreachable")},
			state:     v1beta1.GracefulDiskRemovalSucceeded,
			wantPVC:   true,
			wantState: v1beta1.GracefulDiskRemovalSucceeded,
		},
		{
			name:      "log dir not reported: keep",
			kafka:     dataKafka{},
			state:     v1beta1.GracefulDiskRemovalSucceeded,
			wantPVC:   true,
			wantState: v1beta1.GracefulDiskRemovalSucceeded,
		},
		{
			name: "unreadable disk whose PVC is being deleted by hand",
			kafka: dataKafka{
				assignments: kafkaclient.ReplicaAssignments{Live: []int32{0}},
				logDirs:     dirs(0, errors.New("offline")),
			},
			state:      v1beta1.GracefulDiskRemovalRunning,
			podReady:   true,
			pvcDeleted: true,
			wantPVC:    true, // held by its finalizer
		},
		{
			name: "readable disk is drained first although its PVC is being deleted",
			kafka: dataKafka{
				assignments: kafkaclient.ReplicaAssignments{Live: []int32{0}},
				logDirs:     dirs(3, nil),
			},
			state:      v1beta1.GracefulDiskRemovalRunning,
			podReady:   true,
			pvcDeleted: true,
			wantPVC:    true,
			wantState:  v1beta1.GracefulDiskRemovalRunning,
		},
		{
			name:      "PVC without mount path annotation still exists",
			kafka:     dataKafka{},
			state:     v1beta1.GracefulDiskRemovalRequired,
			noMount:   true,
			wantPVC:   true,
			wantState: v1beta1.GracefulDiskRemovalRequired,
		},
		{
			name:    "PVC already gone",
			kafka:   dataKafka{},
			state:   v1beta1.GracefulDiskRemovalRequired,
			pvcGone: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()

			cluster := newRecoveryTestCluster(0)
			cluster.Status.BrokersState["0"] = v1beta1.BrokerState{GracefulActionState: v1beta1.GracefulActionState{
				VolumeStates: map[string]v1beta1.VolumeState{"/kafka-logs": {CruiseControlVolumeState: tc.state}},
			}}
			kept := makeBoundTestPVC(t, cluster, "kept", "0", "/kafka-data")
			setClusterControllerOwnerRef(kept, cluster)
			removed := makeBoundTestPVC(t, cluster, "removed", "0", "/kafka-logs")
			setClusterControllerOwnerRef(removed, cluster)
			if tc.pvcDeleted {
				removed.Finalizers = []string{"kubernetes.io/pvc-protection"}
				removed.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			}
			if tc.noMount {
				removed.Annotations = nil
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: "broker-0", Namespace: cluster.Namespace, Labels: brokerTestLabels(cluster.Name, "0"),
			}}
			if tc.podReady {
				pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			}
			setClusterControllerOwnerRef(pod, cluster)
			objects := []client.Object{cluster, kept, pod}
			if !tc.pvcGone {
				objects = append(objects, removed)
			}
			c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).
				WithStatusSubresource(cluster).WithObjects(objects...).Build()
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

			r := New(c, c, cluster, &tc.kafka)
			_, err := r.reconcileKafkaPvc(ctx, logr.Discard(), map[string][]*corev1.PersistentVolumeClaim{"0": {kept.DeepCopy()}})
			require.NoError(t, err)

			latest := &v1beta1.KafkaCluster{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), latest))
			require.Equal(t, tc.wantState, latest.Status.BrokersState["0"].GracefulActionState.VolumeStates["/kafka-logs"].CruiseControlVolumeState)
			err = c.Get(ctx, client.ObjectKeyFromObject(removed), &corev1.PersistentVolumeClaim{})
			require.Equal(t, tc.wantPVC, err == nil, "PVC: %v", err)
		})
	}
}

// scalerWithoutBrokers is a Cruise Control that is reachable and knows none of the brokers.
func scalerWithoutBrokers(t *testing.T) func(context.Context, *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
	scaler := scalemocks.NewMockCruiseControlScaler(gomock.NewController(t))
	scaler.EXPECT().BrokersWithState(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	return func(context.Context, *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) { return scaler, nil }
}

// A broker that is kept must not stop the reconciliation of the other brokers.
func TestKeptBrokerDoesNotBlockOtherBrokers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cluster := newRecoveryTestCluster(0)
	cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
		GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleSucceeded},
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "broker-1", Namespace: cluster.Namespace, Labels: brokerTestLabels(cluster.Name, "1"),
	}}
	setClusterControllerOwnerRef(pod, cluster)
	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithStatusSubresource(cluster).WithObjects(
		cluster, pod,
		makeBoundTestPVC(t, cluster, "storage-0", "0", "/kafka-logs-0"),
		makeBoundTestPVC(t, cluster, "storage-1", "1", "/kafka-logs-0"),
	).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	mockClient, closeClient, err := kafkaclient.NewMockFromCluster(c, cluster)
	require.NoError(t, err)
	defer closeClient()
	r := New(c, c, cluster, &dataKafka{KafkaClient: mockClient, assignments: assigned(0)})

	err = r.Reconcile(logr.Discard())
	var requeue errorfactory.BrokerRecoveryBackoff
	require.ErrorAs(t, err, &requeue)
	require.Equal(t, retainedDataRequeue, requeue.RequeueAfter)

	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: "test-cluster-config-0"}, &corev1.ConfigMap{}))
	pods := &corev1.PodList{}
	require.NoError(t, c.List(ctx, pods, client.MatchingLabels(brokerTestLabels(cluster.Name, "0"))))
	require.Len(t, pods.Items, 1, "broker 0 must get its pod")
}

// Brokers that need a new drain at the same time must be marked in one update, so that they share one operation.
func TestKeptBrokersRequireDrainTogether(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cluster := newRecoveryTestCluster(0)
	drained := v1beta1.BrokerState{
		GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleSucceeded},
	}
	cluster.Status.BrokersState["1"], cluster.Status.BrokersState["2"] = drained, drained

	var written []v1beta1.KafkaClusterStatus
	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithStatusSubresource(cluster).WithObjects(
		cluster,
		makeBoundTestPVC(t, cluster, "storage-1", "1", "/kafka-logs"),
		makeBoundTestPVC(t, cluster, "storage-2", "2", "/kafka-logs"),
	).WithInterceptorFuncs(interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			written = append(written, *obj.(*v1beta1.KafkaCluster).Status.DeepCopy())
			return c.SubResource(subResource).Update(ctx, obj, opts...)
		},
	}).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	r := New(c, c, cluster, &dataKafka{assignments: kafkaclient.ReplicaAssignments{Assigned: map[int32]bool{1: true, 2: true}}})
	require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))

	require.Len(t, written, 1)
	for _, id := range []string{"1", "2"} {
		require.Equal(t, v1beta1.GracefulDownscaleRequired, written[0].BrokersState[id].GracefulActionState.CruiseControlState, id)
	}
}

// A broker or disk that is back in the spec has its removal cancelled: the operation is deleted first.
func TestReturnedBrokerAndDiskCancelRemoval(t *testing.T) {
	t.Parallel()

	const opName = "removal"
	ref := &corev1.LocalObjectReference{Name: opName}
	operation := func(state v1beta1.CruiseControlUserTaskState) *v1alpha1.CruiseControlOperation {
		return &v1alpha1.CruiseControlOperation{
			ObjectMeta: metav1.ObjectMeta{Name: opName, Namespace: "kafka"},
			Status: v1alpha1.CruiseControlOperationStatus{CurrentTask: &v1alpha1.CruiseControlTask{
				Operation: v1alpha1.OperationRemoveBroker, State: state,
			}},
		}
	}
	testCases := []struct {
		name          string
		operation     *v1alpha1.CruiseControlOperation
		deleteFails   bool
		wantOperation bool
		wantReset     bool
	}{
		{name: "running removal is stopped", operation: operation(v1beta1.CruiseControlTaskInExecution), wantReset: true},
		{name: "finished operation is kept", operation: operation(v1beta1.CruiseControlTaskCompleted), wantOperation: true, wantReset: true},
		{name: "operation already gone", wantReset: true},
		{name: "failed delete keeps the reference", operation: operation(v1beta1.CruiseControlTaskInExecution), deleteFails: true, wantOperation: true},
	}

	build := func(t *testing.T, cluster *v1beta1.KafkaCluster, deleteFails bool, objects ...client.Object) client.Client {
		scheme := newKafkaTestScheme(t)
		require.NoError(t, v1alpha1.AddToScheme(scheme))
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).
			WithObjects(append(objects, cluster)...).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if deleteFails {
						return errors.New("delete failed")
					}
					return c.Delete(ctx, obj, opts...)
				},
			}).Build()
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(cluster), cluster))
		return c
	}
	checkOperation := func(t *testing.T, c client.Client, want bool) {
		err := c.Get(context.Background(), client.ObjectKey{Namespace: "kafka", Name: opName}, &v1alpha1.CruiseControlOperation{})
		require.Equal(t, want, err == nil, "operation: %v", err)
	}

	for _, tc := range testCases {
		t.Run("broker: "+tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			cluster := newRecoveryTestCluster(0)
			volumes := map[string]v1beta1.VolumeState{"/kafka-logs": {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded}}
			cluster.Status.BrokersState["0"] = v1beta1.BrokerState{GracefulActionState: v1beta1.GracefulActionState{
				CruiseControlState: v1beta1.GracefulDownscaleRunning, CruiseControlOperationReference: ref, VolumeStates: volumes,
			}}
			var objects []client.Object
			if tc.operation != nil {
				objects = append(objects, tc.operation.DeepCopy())
			}
			c := build(t, cluster, tc.deleteFails, objects...)

			err := New(c, c, cluster, &dataKafka{}).cancelRemovalOfReturnedBrokers(ctx, logr.Discard())
			require.Equal(t, tc.deleteFails, err != nil, "%v", err)

			latest := &v1beta1.KafkaCluster{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), latest))
			state := latest.Status.BrokersState["0"].GracefulActionState
			require.Equal(t, volumes, state.VolumeStates)
			if tc.wantReset {
				require.Equal(t, v1beta1.GracefulUpscaleSucceeded, state.CruiseControlState)
				require.Nil(t, state.CruiseControlOperationReference)
			} else {
				require.Equal(t, v1beta1.GracefulDownscaleRunning, state.CruiseControlState)
				require.Equal(t, ref, state.CruiseControlOperationReference)
			}
			checkOperation(t, c, tc.wantOperation)
		})

		for _, volumeState := range []v1beta1.CruiseControlVolumeState{v1beta1.GracefulDiskRemovalRunning, v1beta1.GracefulDiskRemovalSucceeded} {
			t.Run("disk "+string(volumeState)+": "+tc.name, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				cluster := newRecoveryTestCluster(0)
				cluster.Status.BrokersState["0"] = v1beta1.BrokerState{GracefulActionState: v1beta1.GracefulActionState{
					VolumeStates: map[string]v1beta1.VolumeState{"/kafka-logs": {
						CruiseControlVolumeState: volumeState, CruiseControlOperationReference: ref,
					}},
				}}
				pvc := makeBoundTestPVC(t, cluster, "storage-0", "0", "/kafka-logs")
				setClusterControllerOwnerRef(pvc, cluster)
				objects := []client.Object{pvc}
				if tc.operation != nil {
					objects = append(objects, tc.operation.DeepCopy())
				}
				c := build(t, cluster, tc.deleteFails, objects...)

				_, err := New(c, c, cluster, &dataKafka{}).reconcileKafkaPvc(ctx, logr.Discard(),
					map[string][]*corev1.PersistentVolumeClaim{"0": {pvc.DeepCopy()}})
				require.Equal(t, tc.deleteFails, err != nil, "%v", err)

				latest := &v1beta1.KafkaCluster{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), latest))
				state := latest.Status.BrokersState["0"].GracefulActionState.VolumeStates["/kafka-logs"]
				if tc.wantReset {
					require.Equal(t, v1beta1.GracefulDiskRebalanceRequired, state.CruiseControlVolumeState)
					require.Nil(t, state.CruiseControlOperationReference)
				} else {
					require.Equal(t, volumeState, state.CruiseControlVolumeState)
				}
				checkOperation(t, c, tc.wantOperation)
			})
		}
	}
}

// A paused failed operation resumes when it is unpaused, and an operation whose reference was never recorded
// still runs. Neither may drain a broker or disk that is back in the spec.
func TestReturnedBrokerAndDiskStopEveryRemovalThatCanRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := newKafkaTestScheme(t)
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	cluster := newRecoveryTestCluster(0)
	cluster.Status.BrokersState["0"] = v1beta1.BrokerState{GracefulActionState: v1beta1.GracefulActionState{
		CruiseControlState:              v1beta1.GracefulDownscalePaused,
		CruiseControlOperationReference: &corev1.LocalObjectReference{Name: "paused"},
		VolumeStates: map[string]v1beta1.VolumeState{"/kafka-logs": {
			CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRequired,
		}},
	}}
	operation := func(name string, operationType v1alpha1.CruiseControlTaskOperation, params map[string]string) *v1alpha1.CruiseControlOperation {
		op := &v1alpha1.CruiseControlOperation{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cluster.Namespace, Labels: apiutil.LabelsForKafka(cluster.Name)},
			Status: v1alpha1.CruiseControlOperationStatus{CurrentTask: &v1alpha1.CruiseControlTask{
				Operation: operationType, Parameters: params,
			}},
		}
		setClusterControllerOwnerRef(op, cluster)
		return op
	}
	paused := operation("paused", v1alpha1.OperationRemoveBroker, map[string]string{scale.ParamBrokerID: "0"})
	paused.Labels[v1alpha1.PauseLabel] = v1alpha1.True
	paused.Status.CurrentTask.State = v1beta1.CruiseControlTaskCompletedWithError
	orphan := operation("orphan", v1alpha1.OperationRemoveBroker, map[string]string{scale.ParamBrokerID: "5,0"})
	diskOrphan := operation("disk-orphan", v1alpha1.OperationRemoveDisks,
		map[string]string{scale.ParamBrokerIDAndLogDirs: "0-/kafka-logs/kafka"})
	// These stay: another broker, another disk, and an operation that can never run again.
	other := operation("other-broker", v1alpha1.OperationRemoveBroker, map[string]string{scale.ParamBrokerID: "10"})
	otherDisk := operation("other-disk", v1alpha1.OperationRemoveDisks,
		map[string]string{scale.ParamBrokerIDAndLogDirs: "0-/kafka-logs-2/kafka"})
	finished := operation("finished", v1alpha1.OperationRemoveBroker, map[string]string{scale.ParamBrokerID: "0"})
	finished.Status.CurrentTask.State = v1beta1.CruiseControlTaskCompleted

	pvc := makeBoundTestPVC(t, cluster, "storage-0", "0", "/kafka-logs")
	setClusterControllerOwnerRef(pvc, cluster)
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).
		WithObjects(cluster, pvc, paused, orphan, diskOrphan, other, otherDisk, finished).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	r := New(c, c, cluster, &dataKafka{})
	require.NoError(t, r.cancelRemovalOfReturnedBrokers(ctx, logr.Discard()))
	_, err := r.reconcileKafkaPvc(ctx, logr.Discard(), map[string][]*corev1.PersistentVolumeClaim{"0": {pvc.DeepCopy()}})
	require.NoError(t, err)

	operations := &v1alpha1.CruiseControlOperationList{}
	require.NoError(t, c.List(ctx, operations))
	var left []string
	for _, op := range operations.Items {
		left = append(left, op.Name)
	}
	require.ElementsMatch(t, []string{"other-broker", "other-disk", "finished"}, left)
}

// Kept data is recorded in the status, and leaves it when the broker is back in the spec.
func TestRecordRetainedData(t *testing.T) {
	ctx := context.Background()
	cluster := &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "ns"},
		Spec:       v1beta1.KafkaClusterSpec{Brokers: []v1beta1.Broker{{Id: 0}}},
	}
	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithStatusSubresource(cluster).WithObjects(cluster).Build()
	r := &Reconciler{}
	r.Client, r.KafkaCluster = c, cluster
	record := func(incomplete bool, kept ...retainedData) []v1beta1.RetainedData {
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		r.retained = kept
		require.NoError(t, r.recordRetainedData(ctx, incomplete))
		latest := &v1beta1.KafkaCluster{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), latest))
		return latest.Status.RetainedData
	}
	disk := retainedData{brokerID: "0", mountPath: "/data", reason: "has replicas"}
	broker := retainedData{brokerID: "1", reason: "has replicas"}
	want := []v1beta1.RetainedData{{BrokerID: "0", MountPath: "/data", Reason: "has replicas"}, {BrokerID: "1", Reason: "has replicas"}}

	require.Equal(t, want, record(false, broker, disk, disk))
	require.Equal(t, want[1:], record(true), "unfinished checks keep the entries of brokers outside the spec")
	require.Empty(t, record(false))
}

// scriptedKafka answers each broker with its own topic list and counts the requests.
type scriptedKafka struct {
	kafkaclient.KafkaClient
	live     []int32
	topics   map[int32]kafkaclient.ReplicaAssignments // by the broker that is asked
	failing  map[int32]error
	replicas int
	dirs     map[string]kafkaclient.LogDir // instead of one dir with replicas
	dirsErr  error
	asked    []int32
	connects int
}

func (k *scriptedKafka) NewFromCluster(client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
	k.connects++
	return k, func() {}, nil
}

func (k *scriptedKafka) LiveBrokers(context.Context) ([]int32, error) {
	return slices.Clone(k.live), nil
}

func (k *scriptedKafka) ReplicaAssignments(_ context.Context, from int32) (kafkaclient.ReplicaAssignments, error) {
	k.asked = append(k.asked, from)
	return k.topics[from], k.failing[from]
}

func (k *scriptedKafka) LogDirs(int32) (map[string]kafkaclient.LogDir, error) {
	if k.dirs != nil || k.dirsErr != nil {
		return k.dirs, k.dirsErr
	}
	return map[string]kafkaclient.LogDir{"/kafka-logs/kafka": {Replicas: k.replicas}}, nil
}

// TestBrokerDataAsksForFewTopicLists checks broker 1 and counts the full topic lists, which are expensive.
func TestBrokerDataAsksForFewTopicLists(t *testing.T) {
	t.Parallel()

	none := func(live ...int32) kafkaclient.ReplicaAssignments {
		return kafkaclient.ReplicaAssignments{Live: live, Assigned: map[int32]bool{0: true}}
	}
	all := func(answer kafkaclient.ReplicaAssignments) map[int32]kafkaclient.ReplicaAssignments {
		return map[int32]kafkaclient.ReplicaAssignments{0: answer, 1: answer, 2: answer, 3: answer}
	}

	testCases := []struct {
		name      string
		kafka     scriptedKafka
		wantState dataState
		wantAsked []int32
	}{
		{
			name:      "live broker with data that Kafka assigns",
			kafka:     scriptedKafka{live: []int32{0, 1, 2}, topics: all(assigned(0, 1, 2)), replicas: 3},
			wantState: dataPresent, wantAsked: []int32{0},
		},
		{
			name:      "live broker with replicas that Kafka does not assign",
			kafka:     scriptedKafka{live: []int32{0, 1, 2}, topics: all(none(0, 1, 2)), replicas: 3},
			wantState: dataUnknown, wantAsked: []int32{0},
		},
		{
			name:      "empty live broker",
			kafka:     scriptedKafka{live: []int32{0, 1, 2}, topics: all(none(0, 1, 2))},
			wantState: dataEmpty, wantAsked: []int32{0},
		},
		{
			name:      "empty live broker that Kafka still assigns replicas to",
			kafka:     scriptedKafka{live: []int32{1, 2}, topics: all(assigned(1, 2))},
			wantState: dataPresent, wantAsked: []int32{2},
		},
		{
			name:      "dead broker with data: stop at the first answer that assigns it",
			kafka:     scriptedKafka{live: []int32{0, 2, 3}, topics: all(assigned(0, 2, 3))},
			wantState: dataPresent, wantAsked: []int32{0},
		},
		{
			name:      "dead empty broker: every live broker answers",
			kafka:     scriptedKafka{live: []int32{0, 2, 3}, topics: all(none(0, 2, 3))},
			wantState: dataEmpty, wantAsked: []int32{0, 2, 3},
		},
		{
			name: "dead broker: a broker that only a topic list names is asked too",
			kafka: scriptedKafka{live: []int32{0}, topics: map[int32]kafkaclient.ReplicaAssignments{
				0: none(0, 2), 2: assigned(0, 2),
			}},
			wantState: dataPresent, wantAsked: []int32{0, 2},
		},
		{
			name: "dead broker that a topic list names as live again",
			kafka: scriptedKafka{live: []int32{0, 2}, topics: map[int32]kafkaclient.ReplicaAssignments{
				0: none(0, 1, 2), 2: none(0, 2),
			}},
			wantState: dataUnknown, wantAsked: []int32{0},
		},
		{
			name: "dead broker: one broker fails or times out",
			kafka: scriptedKafka{live: []int32{0, 2, 3}, topics: all(none(0, 2, 3)),
				failing: map[int32]error{2: context.DeadlineExceeded}},
			wantState: dataUnknown, wantAsked: []int32{0, 2},
		},
		{
			name: "hidden topics",
			kafka: scriptedKafka{live: []int32{0, 1}, topics: all(none(0, 1)),
				failing: map[int32]error{0: errors.New("metadata of broker 0 has no topics")}},
			wantState: dataUnknown, wantAsked: []int32{0},
		},
		{
			name:      "no live broker",
			kafka:     scriptedKafka{},
			wantState: dataUnknown,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			kafka := tc.kafka
			r := New(nil, nil, newRecoveryTestCluster(0), &kafka)
			state, reason := r.brokerData("1")
			require.Equal(t, tc.wantState, state, reason)
			require.Equal(t, tc.wantAsked, kafka.asked)
		})
	}
}

func TestBrokerDataStopsAskingWhenTheTimeIsUsedUp(t *testing.T) {
	t.Parallel()
	kafka := &scriptedKafka{live: []int32{0}}
	r := New(nil, nil, newRecoveryTestCluster(0), kafka)
	r.kafkaCheckTime = kafkaCheckBudget

	state, _ := r.brokerData("1")
	require.Equal(t, dataUnknown, state)
	require.Zero(t, kafka.connects)
}

// A live broker whose log dirs cannot be read is drained while Kafka assigns replicas to it, and is never empty.
func TestBrokerDataWithLogDirProblems(t *testing.T) {
	t.Parallel()

	problems := []struct {
		name    string
		dirs    map[string]kafkaclient.LogDir
		dirsErr error
		reason  string
	}{
		{name: "failed request", dirsErr: errors.New("request failed"), reason: "request failed"},
		{name: "no log dirs", dirs: map[string]kafkaclient.LogDir{}, reason: "no log dirs"},
		{name: "one unreadable log dir", reason: "cannot be read", dirs: map[string]kafkaclient.LogDir{
			"/kafka-logs/kafka": {}, "/kafka-logs2/kafka": {Err: errors.New("offline")},
		}},
	}
	answers := []struct {
		name      string
		assigned  int32
		listErr   error
		wantState dataState
	}{
		{name: "assigned", assigned: 1, wantState: dataPresent},
		{name: "not assigned", assigned: 0, wantState: dataUnknown},
		{name: "no topic list", assigned: 1, listErr: errors.New("list failed"), wantState: dataUnknown},
	}

	for _, problem := range problems {
		for _, answer := range answers {
			t.Run(problem.name+", "+answer.name, func(t *testing.T) {
				kafka := &scriptedKafka{
					live: []int32{0, 1}, dirs: problem.dirs, dirsErr: problem.dirsErr,
					topics: map[int32]kafkaclient.ReplicaAssignments{
						0: {Live: []int32{0, 1}, Assigned: map[int32]bool{answer.assigned: true}},
					},
					failing: map[int32]error{0: answer.listErr},
				}
				state, reason := New(nil, nil, newRecoveryTestCluster(0), kafka).brokerData("1")
				require.Equal(t, answer.wantState, state, reason)
				require.Equal(t, []int32{0}, kafka.asked)
				if answer.wantState == dataUnknown {
					require.Contains(t, reason, problem.reason)
				}
			})
		}
	}
}
