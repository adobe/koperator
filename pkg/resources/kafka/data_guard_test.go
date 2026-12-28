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
	"testing"
	"time"

	"emperror.dev/errors"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clocktesting "k8s.io/utils/clock/testing"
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
	// unregistered lists the brokers that Kafka was asked to forget. unregisterErr is its answer.
	unregistered  []int32
	unregisterErr error
	connections   int
}

func (k *dataKafka) UnregisterBroker(id int32) error {
	k.unregistered = append(k.unregistered, id)
	return k.unregisterErr
}

func (k *dataKafka) ActiveController(bool) (int32, error) { return -1, nil }

func (k *dataKafka) NewFromCluster(client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
	k.connections++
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

// oneLogDir is the log dirs of a broker with one disk that holds the replicas.
func oneLogDir(replicas int) map[string]kafkaclient.LogDir {
	return map[string]kafkaclient.LogDir{"/kafka-logs/kafka": {Replicas: replicas}}
}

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
			kafka:     dataKafka{assignments: assigned(0, 1), logDirs: oneLogDir(2)},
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
				logDirs:     oneLogDir(2),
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
			kafka:     dataKafka{assignments: assigned(0, 1), logDirs: oneLogDir(2)},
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

func TestReconcileTriesAgainToUnregisterABroker(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cluster := newRecoveryTestCluster(0)
	cluster.Spec.KRaftMode = true
	cluster.Spec.Brokers[0].BrokerConfig.Roles = []string{"broker", "controller"}
	cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
		GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleSucceeded},
	}
	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithStatusSubresource(cluster).WithObjects(
		cluster, makeBoundTestPVC(t, cluster, "storage-0", "0", "/kafka-logs-0"),
	).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	mockClient, closeClient, err := kafkaclient.NewMockFromCluster(ctx, c, cluster)
	require.NoError(t, err)
	defer closeClient()
	kafka := &dataKafka{KafkaClient: mockClient, assignments: assigned(0), unregisterErr: errors.New("no controller")}

	err = New(c, c, cluster, kafka).Reconcile(logr.Discard())
	var requeue errorfactory.BrokerRecoveryBackoff
	require.ErrorAs(t, err, &requeue)
	require.Equal(t, retainedDataRequeue, requeue.RequeueAfter)
	require.Contains(t, cluster.Status.BrokersState, "1")
	require.Equal(t, []int32{1}, kafka.unregistered)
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

	mockClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
	require.NoError(t, err)
	defer closeClient()
	kafka := &dataKafka{KafkaClient: mockClient, assignments: assigned(0)}
	r := New(c, c, cluster, kafka)

	err = r.Reconcile(logr.Discard())
	var requeue errorfactory.BrokerRecoveryBackoff
	require.ErrorAs(t, err, &requeue)
	require.Equal(t, retainedDataRequeue, requeue.RequeueAfter)
	require.Equal(t, 1, kafka.connections, "the whole reconcile shares one connection")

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
	record := func(incomplete bool, kept ...v1beta1.RetainedData) []v1beta1.RetainedData {
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		r.pass.retained = kept
		require.NoError(t, r.recordRetainedData(ctx, incomplete))
		latest := &v1beta1.KafkaCluster{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), latest))
		return latest.Status.RetainedData
	}
	disk := v1beta1.RetainedData{BrokerID: "0", MountPath: "/data", Reason: "has replicas"}
	broker := v1beta1.RetainedData{BrokerID: "1", Reason: "has replicas"}
	want := []v1beta1.RetainedData{{BrokerID: "0", MountPath: "/data", Reason: "has replicas"}, {BrokerID: "1", Reason: "has replicas"}}

	require.Equal(t, want, record(false, broker, disk, disk))
	require.Equal(t, want[1:], record(true), "unfinished checks keep the entries of brokers outside the spec")
	require.Empty(t, record(false))
}

// A disk that still holds replicas after its removal is drained again. The wait grows each time, until the disk is empty.
func TestDiskWithReplicasLeftIsDrainedAgainWithBackoff(t *testing.T) {
	t.Parallel()
	const mount = "/kafka-logs"
	ctx := context.Background()
	clock := clocktesting.NewFakeClock(time.Now().Truncate(time.Second))
	backoff := NewDiskDrainBackoff()
	backoff.Clock = clock

	cluster := newRecoveryTestCluster(0)
	pvc := makeBoundTestPVC(t, cluster, "storage-0", "0", mount)
	setClusterControllerOwnerRef(pvc, cluster)
	kafka := &dataKafka{logDirs: oneLogDir(2)}
	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithStatusSubresource(cluster).WithObjects(cluster, pvc).Build()

	// reconcile returns whether another drain is started, after a drain that finished at the given time.
	expired := false // ttlSecondsAfterFinished has deleted the operation
	reconcile := func(finished time.Time) bool {
		operation := &v1alpha1.CruiseControlOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "remove", Namespace: cluster.Namespace},
			Status: v1alpha1.CruiseControlOperationStatus{CurrentTask: &v1alpha1.CruiseControlTask{
				Operation: v1alpha1.OperationRemoveDisks, State: v1beta1.CruiseControlTaskCompleted,
				Finished: &metav1.Time{Time: finished},
			}},
		}
		require.NoError(t, client.IgnoreNotFound(c.Delete(ctx, operation.DeepCopy())))
		if !expired {
			require.NoError(t, c.Create(ctx, operation))
		}
		cluster.Status.BrokersState = map[string]v1beta1.BrokerState{"0": {GracefulActionState: v1beta1.GracefulActionState{
			VolumeStates: map[string]v1beta1.VolumeState{mount: {
				CruiseControlVolumeState:        v1beta1.GracefulDiskRemovalSucceeded,
				CruiseControlOperationReference: &corev1.LocalObjectReference{Name: operation.Name},
			}},
		}}}
		// Every reconcile has a new Reconciler, only the backoff stays.
		r := New(c, c, cluster, kafka).WithDiskDrainBackoff(backoff)
		r.now = clock.Now
		volumes, pending, err := r.handleDiskRemoval(ctx, []corev1.PersistentVolumeClaim{*pvc}, nil, "0", logr.Discard())
		require.NoError(t, err)
		require.Equal(t, pending, volumes[mount].CruiseControlVolumeState == v1beta1.GracefulDiskRemovalRequired)
		return pending
	}

	for _, wait := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute, 5 * time.Minute} {
		finished := clock.Now()
		clock.Step(wait - time.Second)
		require.False(t, reconcile(finished), "too early, wait %s", wait)
		clock.Step(time.Second)
		require.True(t, reconcile(finished), "wait %s", wait)
	}

	expired = true
	clock.Step(5*time.Minute - time.Second)
	require.False(t, reconcile(clock.Now()), "the wait also counts without the operation")
	clock.Step(time.Second)
	require.True(t, reconcile(clock.Now()))
	expired = false

	kafka.logDirs = oneLogDir(0)
	require.False(t, reconcile(clock.Now()))
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pvc), &corev1.PersistentVolumeClaim{})))

	kafka.logDirs = oneLogDir(2)
	finished := clock.Now()
	clock.Step(30 * time.Second)
	require.True(t, reconcile(finished), "an empty disk starts the backoff again")
}

// The operator writes a disk target without the trailing slash of the mount path. Both places that rebuild a target
// must do the same, or they silently match nothing.
func TestDiskTargetOfAMountPathWithTrailingSlash(t *testing.T) {
	t.Parallel()
	const mount, target = "/kafka-logs/", "0-/kafka-logs/kafka"
	ctx := context.Background()

	t.Run("a disk that is drained again", func(t *testing.T) {
		cluster := newRecoveryTestCluster(0)
		cluster.Status.BrokersState = map[string]v1beta1.BrokerState{"0": {GracefulActionState: v1beta1.GracefulActionState{
			VolumeStates: map[string]v1beta1.VolumeState{mount: {
				CruiseControlVolumeState: v1beta1.GracefulDiskRemovalSucceeded,
			}},
		}}}
		pvc := makeBoundTestPVC(t, cluster, "storage-0", "0", mount)
		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).Build()
		r := New(c, c, cluster, &dataKafka{logDirs: oneLogDir(2)})

		_, _, err := r.handleDiskRemoval(ctx, []corev1.PersistentVolumeClaim{*pvc}, nil, "0", logr.Discard())
		require.NoError(t, err)
		require.Equal(t, []string{target}, r.pass.replacedDiskDrains)
	})

	t.Run("a removal that is stopped", func(t *testing.T) {
		cluster := newRecoveryTestCluster(0)
		operation := &v1alpha1.CruiseControlOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "remove", Namespace: cluster.Namespace, Labels: apiutil.LabelsForKafka(cluster.Name)},
			Status: v1alpha1.CruiseControlOperationStatus{CurrentTask: &v1alpha1.CruiseControlTask{
				Operation:  v1alpha1.OperationRemoveDisks,
				Parameters: map[string]string{scale.ParamBrokerIDAndLogDirs: target},
			}},
		}
		setClusterControllerOwnerRef(operation, cluster)
		c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithObjects(operation).Build()

		require.NoError(t, New(c, c, cluster, &dataKafka{}).stopDiskRemoval(ctx, "0", mount, nil))
		left := &v1alpha1.CruiseControlOperationList{}
		require.NoError(t, c.List(ctx, left, client.InNamespace(cluster.Namespace)))
		require.Empty(t, left.Items)
	})
}

// Kafka does not check that a broker is gone before it forgets it, so the operator has to wait for the end of its pod.
func TestRemovedBrokerIsUnregisteredOnceItsPodIsGone(t *testing.T) {
	t.Parallel()
	for _, kRaft := range []bool{true, false} {
		t.Run(fmt.Sprintf("kRaft=%t", kRaft), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			cluster := newRecoveryTestCluster(0)
			cluster.Spec.KRaftMode = kRaft
			cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
				GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleSucceeded},
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-1", Namespace: cluster.Namespace, UID: "uid-1",
				Labels: brokerTestLabels(cluster.Name, "1"), Finalizers: []string{"test/still-stopping"}}}
			setClusterControllerOwnerRef(pod, cluster)
			c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithStatusSubresource(cluster).WithObjects(cluster, pod).Build()
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
			kafka := &dataKafka{}
			reconcile := func() (inStatus bool) {
				t.Helper()
				r := New(c, c, cluster, kafka)
				require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))
				_, inStatus = cluster.Status.BrokersState["1"]
				return inStatus
			}

			for range 2 {
				require.Equal(t, kRaft, reconcile(), "the pod still stops")
				require.Empty(t, kafka.unregistered)
			}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), pod))
			require.NotNil(t, pod.DeletionTimestamp)
			pod.Finalizers = nil
			require.NoError(t, c.Update(ctx, pod))

			kafka.unregisterErr = errors.New("no controller")
			require.Equal(t, kRaft, reconcile(), "the status stays for the next try")
			kafka.unregisterErr = nil
			require.False(t, reconcile())
			if kRaft {
				require.Equal(t, []int32{1, 1}, kafka.unregistered)
			} else {
				require.Empty(t, kafka.unregistered)
			}
		})
	}
}
