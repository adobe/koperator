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
	"reflect"
	"strconv"
	"testing"
	"time"

	"emperror.dev/errors"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/banzaicloud/k8s-objectmatcher/patch"

	apiutil "github.com/banzaicloud/koperator/api/util"
	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	"github.com/banzaicloud/koperator/pkg/resources/kafka/mocks"
	"github.com/banzaicloud/koperator/pkg/scale"
)

func TestPodRecoveryBackoff(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	b := NewPodRecoveryBackoff()
	b.now = func() time.Time { return now }

	key := brokerRecoveryKey("kafka", "cluster-a", types.UID("uid-a"), "0")
	otherKey := brokerRecoveryKey("kafka", "cluster-b", types.UID("uid-b"), "0")

	// First failure is always immediate.
	allow, wait := b.AllowDelete(key, types.UID("uid-1"))
	require.True(t, allow)
	require.Zero(t, wait)

	// Re-checking the same first failed pod stays immediate.
	allow, wait = b.AllowDelete(key, types.UID("uid-1"))
	require.True(t, allow)
	require.Zero(t, wait)

	// Second distinct pod backs off by baseDelay (10s) and does not double-count on rechecks.
	allow, wait = b.AllowDelete(key, types.UID("uid-2"))
	require.False(t, allow)
	require.Equal(t, 10*time.Second, wait)

	now = now.Add(3 * time.Second)
	allow, wait = b.AllowDelete(key, types.UID("uid-2"))
	require.False(t, allow)
	require.Equal(t, 7*time.Second, wait)

	now = now.Add(7 * time.Second)
	allow, wait = b.AllowDelete(key, types.UID("uid-2"))
	require.True(t, allow)
	require.Zero(t, wait)

	// Consecutive failures double up to maxDelay (5m).
	wantDelays := []time.Duration{
		20 * time.Second,
		40 * time.Second,
		80 * time.Second,
		160 * time.Second,
		5 * time.Minute,
		5 * time.Minute,
	}
	for i, want := range wantDelays {
		uid := types.UID("uid-next-" + string(rune('a'+i)))
		allow, wait = b.AllowDelete(key, uid)
		require.False(t, allow)
		require.Equal(t, want, wait)
		now = now.Add(want)
		allow, wait = b.AllowDelete(key, uid)
		require.True(t, allow)
		require.Zero(t, wait)
	}

	// At the 5m cap, the 5m backoff wait must NOT count toward the 10m reset window:
	// a crash 6m after the replacement was allowed (11m after the prior failure was first seen)
	// must still incur the 5m cap.
	now = now.Add(6 * time.Minute)
	allow, wait = b.AllowDelete(key, types.UID("uid-6m-after-cap"))
	require.False(t, allow)
	require.Equal(t, 5*time.Minute, wait)
	now = now.Add(5 * time.Minute)
	allow, wait = b.AllowDelete(key, types.UID("uid-6m-after-cap"))
	require.True(t, allow)
	require.Zero(t, wait)

	// Surviving a full 10m resetWindow after the replacement was allowed clears failure history.
	now = now.Add(defaultPodRecoveryResetWindow)
	allow, wait = b.AllowDelete(key, types.UID("uid-after-window"))
	require.True(t, allow)
	require.Zero(t, wait)

	// Reset restores immediate first retry.
	allow, wait = b.AllowDelete(key, types.UID("uid-before-reset"))
	require.False(t, allow)
	require.Equal(t, 10*time.Second, wait)
	b.Reset(key)
	allow, wait = b.AllowDelete(key, types.UID("uid-after-reset"))
	require.True(t, allow)
	require.Zero(t, wait)

	// DeleteCluster scopes cleanup to the deleted cluster only.
	allow, _ = b.AllowDelete(otherKey, types.UID("other-1"))
	require.True(t, allow)
	b.DeleteCluster("kafka", "cluster-a")

	allow, wait = b.AllowDelete(key, types.UID("uid-post-cluster-delete"))
	require.True(t, allow)
	require.Zero(t, wait)

	allow, wait = b.AllowDelete(otherKey, types.UID("other-2"))
	require.False(t, allow)
	require.Equal(t, 10*time.Second, wait)
}

func TestPodRecoveryBackoffRepeatedLateCrashesAndPrune(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	b := NewPodRecoveryBackoffWithClock(func() time.Time { return now })

	key0 := brokerRecoveryKey("kafka", "cluster-a", types.UID("uid-a"), "0")
	key1 := brokerRecoveryKey("kafka", "cluster-a", types.UID("uid-a"), "1")
	otherClusterKey := brokerRecoveryKey("kafka", "cluster-b", types.UID("uid-b"), "0")

	// 20 consecutive crashes occurring 45s after each replacement (e.g. an ordinary broker
	// without a readiness probe that OOMs during log recovery) must still back off up to 5m.
	expectedDelays := []time.Duration{
		0,
		10 * time.Second,
		20 * time.Second,
		40 * time.Second,
		80 * time.Second,
		160 * time.Second,
		5 * time.Minute,
	}
	for i := 0; i < 20; i++ {
		uid := types.UID("late-crash-" + strconv.Itoa(i))
		allow, wait := b.AllowDelete(key0, uid)
		want := expectedDelays[len(expectedDelays)-1]
		if i < len(expectedDelays) {
			want = expectedDelays[i]
		}
		if want == 0 {
			require.True(t, allow)
			require.Zero(t, wait)
		} else {
			require.False(t, allow)
			require.Equal(t, want, wait)
			now = now.Add(want)
			allow, wait = b.AllowDelete(key0, uid)
			require.True(t, allow)
			require.Zero(t, wait)
		}
		now = now.Add(45 * time.Second)
	}

	// PruneClusterBrokers removes entries for downscaled/absent brokers in cluster-a only.
	allow, _ := b.AllowDelete(key1, "uid-1-1")
	require.True(t, allow)
	allow, _ = b.AllowDelete(otherClusterKey, "uid-b-1")
	require.True(t, allow)

	b.PruneClusterBrokers("kafka", "cluster-a", types.UID("uid-a"), map[string]struct{}{"0": {}})
	allow, wait := b.AllowDelete(key1, "uid-1-2")
	require.True(t, allow, "pruned broker must start with fresh immediate recovery if re-added")
	require.Zero(t, wait)

	allow, wait = b.AllowDelete(otherClusterKey, "uid-b-2")
	require.False(t, allow, "other clusters must not be affected by PruneClusterBrokers")
	require.Equal(t, 10*time.Second, wait)
}

func TestReconcileKafkaPodDeleteResetsAndPrunesBackoff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, v1beta1.AddToScheme(scheme))

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	backoff := NewPodRecoveryBackoffWithClock(func() time.Time { return now })

	cluster := &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "kafka", UID: types.UID("cluster-uid")},
		Spec: v1beta1.KafkaClusterSpec{
			HeadlessServiceEnabled: true,
			Brokers:                []v1beta1.Broker{{Id: 0}},
		},
		Status: v1beta1.KafkaClusterStatus{
			BrokersState: map[string]v1beta1.BrokerState{
				"0": {ConfigurationState: v1beta1.ConfigInSync},
				"1": {
					ConfigurationState: v1beta1.ConfigInSync,
					GracefulActionState: v1beta1.GracefulActionState{
						CruiseControlState: v1beta1.GracefulDownscaleSucceeded,
					},
				},
			},
		},
	}

	downscaledPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-1-old",
			Namespace: cluster.Namespace,
			UID:       "uid-downscaled-1",
			Labels: apiutil.MergeLabels(
				apiutil.LabelsForKafka(cluster.Name),
				map[string]string{v1beta1.BrokerIdLabelKey: "1"},
			),
		},
	}
	setClusterControllerOwnerRef(downscaledPod, cluster)

	// Pre-populate backoff history for broker 1 (being downscaled) and broker 9 (orphaned).
	key1 := brokerRecoveryKey(cluster.Namespace, cluster.Name, cluster.UID, "1")
	key9 := brokerRecoveryKey(cluster.Namespace, cluster.Name, cluster.UID, "9")
	key0 := brokerRecoveryKey(cluster.Namespace, cluster.Name, cluster.UID, "0")
	allow, _ := backoff.AllowDelete(key0, "b0-1")
	require.True(t, allow)
	allow, _ = backoff.AllowDelete(key1, "b1-1")
	require.True(t, allow)
	allow, _ = backoff.AllowDelete(key9, "b9-1")
	require.True(t, allow)

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(cluster, downscaledPod).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	r := New(c, c, cluster, kafkaclient.NewMockProvider()).WithPodRecoveryBackoff(backoff)
	r.CruiseControlScalerFactory = func(ctx context.Context, cluster *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
		t.Fatal("Cruise Control must not be called for GracefulDownscaleSucceeded broker")
		return nil, nil
	}

	require.NoError(t, r.reconcileKafkaPodDelete(ctx, logr.Discard()))

	// Broker 1 (downscaled) and broker 9 (orphaned) must have their backoff cleared.
	allow, wait := backoff.AllowDelete(key1, "b1-readded")
	require.True(t, allow)
	require.Zero(t, wait)

	allow, wait = backoff.AllowDelete(key9, "b9-readded")
	require.True(t, allow)
	require.Zero(t, wait)

	// Active broker 0 retains its backoff history.
	allow, wait = backoff.AllowDelete(key0, "b0-2")
	require.False(t, allow)
	require.Equal(t, 10*time.Second, wait)
}

func TestHandleRollingUpgradePodRecoveryBackoff(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	backoff := NewPodRecoveryBackoff()
	backoff.now = func() time.Time { return now }

	cluster := &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka", UID: types.UID("cluster-uid")},
		Spec: v1beta1.KafkaClusterSpec{
			Brokers: []v1beta1.Broker{{Id: 0}},
			RollingUpgradeConfig: v1beta1.RollingUpgradeConfig{
				FailureThreshold:                    1,
				ConcurrentBrokerRestartCountPerRack: 1,
			},
		},
		Status: v1beta1.KafkaClusterStatus{
			State: v1beta1.KafkaClusterRunning,
			BrokersState: map[string]v1beta1.BrokerState{
				"0": {ConfigurationState: v1beta1.ConfigInSync},
			},
		},
	}

	makePod := func(name string, uid types.UID, phase corev1.PodPhase, ready corev1.ConditionStatus) (*corev1.Pod, *corev1.Pod) {
		desired := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "kafka",
				Labels:    map[string]string{v1beta1.BrokerIdLabelKey: "0"},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "kafka", Image: "kafka:v1"}},
			},
		}
		setClusterControllerOwnerRef(desired, cluster)
		current := desired.DeepCopy()
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(current))
		current.UID = uid
		current.Status.Phase = phase
		if ready != "" {
			current.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: ready}}
		}
		return desired, current
	}

	mockCtrl := gomock.NewController(t)
	mockClient := mocks.NewMockClient(mockCtrl)
	r := New(mockClient, mockClient, cluster, new(kafkaclient.MockedProvider)).WithPodRecoveryBackoff(backoff)

	// 1. First failure deletes immediately.
	desired1, failed1 := makePod("kafka-0-a", "uid-1", corev1.PodFailed, "")
	failed1.Status.Reason = "UnexpectedAdmissionError"
	mockClient.EXPECT().Delete(context.TODO(), failed1, client.Preconditions{UID: &failed1.UID, ResourceVersion: &failed1.ResourceVersion}).Return(nil)
	require.NoError(t, r.reconcileBrokerPodUpdate(logf.Log, desired1, failed1, reflect.TypeOf(desired1), false))

	// 2. Pending replacement pod (not Ready) does NOT reset backoff.
	desiredPending, pending := makePod("kafka-0-b", "uid-2", corev1.PodPending, corev1.ConditionFalse)
	require.NoError(t, r.reconcileBrokerPodUpdate(logf.Log, desiredPending, pending, reflect.TypeOf(desiredPending), false))

	// 3. Second failure on replacement pod backs off without calling Delete.
	desired2, failed2 := makePod("kafka-0-b", "uid-2", corev1.PodFailed, "")
	failed2.Status.Reason = "UnexpectedAdmissionError"
	err := r.reconcileBrokerPodUpdate(logf.Log, desired2, failed2, reflect.TypeOf(desired2), false)
	var backoffErr errorfactory.BrokerRecoveryBackoff
	require.True(t, errors.As(err, &backoffErr))
	require.Equal(t, 10*time.Second, backoffErr.RequeueAfter)

	// 4. Once backoff elapses, replacement pod is deleted (using a fresh desired pod like a new reconcile).
	now = now.Add(10 * time.Second)
	desired2Retry, _ := makePod("kafka-0-b", "uid-2", corev1.PodFailed, "")
	mockClient.EXPECT().Delete(context.TODO(), failed2, client.Preconditions{UID: &failed2.UID, ResourceVersion: &failed2.ResourceVersion}).Return(nil)
	require.NoError(t, r.reconcileBrokerPodUpdate(logf.Log, desired2Retry, failed2, reflect.TypeOf(desired2Retry), false))

	// 5. Ready broker that crashes 45s later (within the 10m resetWindow) still backs off (20s).
	desiredReady, runningPod := makePod("kafka-0-c", "uid-3", corev1.PodRunning, corev1.ConditionTrue)
	runningPod.Status.Conditions[0].LastTransitionTime = metav1.NewTime(now)
	require.NoError(t, r.reconcileBrokerPodUpdate(logf.Log, desiredReady, runningPod, reflect.TypeOf(desiredReady), false))

	now = now.Add(45 * time.Second)
	desired3, failed3 := makePod("kafka-0-c", "uid-3", corev1.PodFailed, "")
	err = r.reconcileBrokerPodUpdate(logf.Log, desired3, failed3, reflect.TypeOf(desired3), false)
	require.True(t, errors.As(err, &backoffErr))
	require.Equal(t, 20*time.Second, backoffErr.RequeueAfter)

	// 6. ConfigOutOfSync (e.g. corrected server.properties without a pod spec change) resets backoff immediately.
	cluster.Status.BrokersState["0"] = v1beta1.BrokerState{ConfigurationState: v1beta1.ConfigOutOfSync}
	desiredConfigFix, failedConfigFix := makePod("kafka-0-cfg", "uid-cfg", corev1.PodFailed, "")
	mockClient.EXPECT().Delete(context.TODO(), failedConfigFix, client.Preconditions{UID: &failedConfigFix.UID, ResourceVersion: &failedConfigFix.ResourceVersion}).Return(nil)
	require.NoError(t, r.reconcileBrokerPodUpdate(logf.Log, desiredConfigFix, failedConfigFix, reflect.TypeOf(desiredConfigFix), false))
	cluster.Status.BrokersState["0"] = v1beta1.BrokerState{ConfigurationState: v1beta1.ConfigInSync}

	// Re-arm failure history and advance a full 10m resetWindow -> next failure deletes immediately.
	desired3b, failed3b := makePod("kafka-0-c2", "uid-3b", corev1.PodFailed, "")
	mockClient.EXPECT().Delete(context.TODO(), failed3b, client.Preconditions{UID: &failed3b.UID, ResourceVersion: &failed3b.ResourceVersion}).Return(nil)
	require.NoError(t, r.reconcileBrokerPodUpdate(logf.Log, desired3b, failed3b, reflect.TypeOf(desired3b), false))

	now = now.Add(defaultPodRecoveryResetWindow)
	desired3c, failed3c := makePod("kafka-0-c3", "uid-3c", corev1.PodFailed, "")
	mockClient.EXPECT().Delete(context.TODO(), failed3c, client.Preconditions{UID: &failed3c.UID, ResourceVersion: &failed3c.ResourceVersion}).Return(nil)
	require.NoError(t, r.reconcileBrokerPodUpdate(logf.Log, desired3c, failed3c, reflect.TypeOf(desired3c), false))

	// 7. Spec change on a failing pod bypasses backoff immediately AND resets history so the replacement pod's first failure is also immediate.
	desired4, failed4 := makePod("kafka-0-d", "uid-4", corev1.PodFailed, "")
	desired4.Spec.Containers[0].Image = "kafka:v2"
	mockClient.EXPECT().Delete(context.TODO(), failed4, client.Preconditions{UID: &failed4.UID, ResourceVersion: &failed4.ResourceVersion}).Return(nil)
	require.NoError(t, r.reconcileBrokerPodUpdate(logf.Log, desired4, failed4, reflect.TypeOf(desired4), false))

	desired4Next, failed4Next := makePod("kafka-0-d2", "uid-4b", corev1.PodFailed, "")
	desired4Next.Spec.Containers[0].Image = "kafka:v2"
	failed4Next.Spec.Containers[0].Image = "kafka:v2"
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(desired4Next))
	failed4Next.Annotations = desired4Next.Annotations
	desired4Next.Annotations = nil
	mockClient.EXPECT().Delete(context.TODO(), failed4Next, client.Preconditions{UID: &failed4Next.UID, ResourceVersion: &failed4Next.ResourceVersion}).Return(nil)
	require.NoError(t, r.reconcileBrokerPodUpdate(logf.Log, desired4Next, failed4Next, reflect.TypeOf(desired4Next), false))

	// 8. TaintedBrokersSelector does NOT bypass active backoff on an unchanged failed pod;
	// the pod must still wait out the backoff window before replacement.
	// failed4Next above armed failure history (failures=1), so another distinct UID backs off for 10s.
	desiredTainted, failedTainted := makePod("kafka-0-t", "uid-t1", corev1.PodFailed, "")
	desiredTainted.Labels["taint"] = "true"
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(desiredTainted))
	failedTainted.Labels["taint"] = "true"
	failedTainted.Annotations = desiredTainted.Annotations
	desiredTainted.Annotations = nil
	err = r.reconcileBrokerPodUpdate(logf.Log, desiredTainted, failedTainted, reflect.TypeOf(desiredTainted), false)
	require.True(t, errors.As(err, &backoffErr), "broker must be in backoff before testing TaintedBrokersSelector")
	require.Equal(t, 10*time.Second, backoffErr.RequeueAfter)

	cluster.Spec.TaintedBrokersSelector = &metav1.LabelSelector{
		MatchLabels: map[string]string{"taint": "true"},
	}
	desiredTainted2, _ := makePod("kafka-0-t", "uid-t1", corev1.PodFailed, "")
	desiredTainted2.Labels["taint"] = "true"
	err = r.reconcileBrokerPodUpdate(logf.Log, desiredTainted2, failedTainted, reflect.TypeOf(desiredTainted2), false)
	require.True(t, errors.As(err, &backoffErr), "TaintedBrokersSelector must not bypass active backoff")
	require.Equal(t, 10*time.Second, backoffErr.RequeueAfter)

	now = now.Add(10 * time.Second)
	mockClient.EXPECT().Delete(context.TODO(), failedTainted, client.Preconditions{UID: &failedTainted.UID, ResourceVersion: &failedTainted.ResourceVersion}).Return(nil)
	require.NoError(t, r.reconcileBrokerPodUpdate(logf.Log, desiredTainted2, failedTainted, reflect.TypeOf(desiredTainted2), false))
	cluster.Spec.TaintedBrokersSelector = nil

	// 9. Already-terminating failed pod is skipped without calling Delete.
	desired5, terminating := makePod("kafka-0-e", "uid-5", corev1.PodFailed, "")
	ts := metav1.NewTime(now)
	terminating.DeletionTimestamp = &ts
	require.NoError(t, r.reconcileBrokerPodUpdate(logf.Log, desired5, terminating, reflect.TypeOf(desired5), false))
}

type clusterWideConfigRecordingClient struct {
	kafkaclient.KafkaClient
	alteredConfigs []map[string]*string
	validateOnly   []bool
}

func (c *clusterWideConfigRecordingClient) AlterClusterWideConfig(configs map[string]*string, validateOnly bool) error {
	c.alteredConfigs = append(c.alteredConfigs, configs)
	c.validateOnly = append(c.validateOnly, validateOnly)
	return nil
}

func TestReconcileMultiBrokerRecoveryBackoffContinuesAndReturnsShortestRequeue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, v1beta1.AddToScheme(scheme))

	cluster := &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "kafka", UID: types.UID("cluster-uid")},
		Spec: v1beta1.KafkaClusterSpec{
			HeadlessServiceEnabled: true,
			ClusterWideConfig:      "log.retention.hours=48\n",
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
				{Id: 0, BrokerConfig: &v1beta1.BrokerConfig{Image: "kafka:3.9.0"}},
				{Id: 1, BrokerConfig: &v1beta1.BrokerConfig{Image: "kafka:3.9.0"}},
				{Id: 2, BrokerConfig: &v1beta1.BrokerConfig{Image: "kafka:3.9.0"}},
				{Id: 3, BrokerConfig: &v1beta1.BrokerConfig{Image: "kafka:3.9.0"}},
			},
		},
		Status: v1beta1.KafkaClusterStatus{
			BrokersState: map[string]v1beta1.BrokerState{
				"0": {ConfigurationState: v1beta1.ConfigInSync, Version: "3.9.0", Image: "kafka:3.9.0"},
				"1": {ConfigurationState: v1beta1.ConfigInSync, Version: "3.9.0", Image: "kafka:3.9.0"},
				"2": {ConfigurationState: v1beta1.ConfigInSync, Version: "3.9.0", Image: "kafka:3.9.0"},
				"3": {ConfigurationState: v1beta1.ConfigInSync, Version: "3.9.0", Image: "kafka:3.9.0"},
			},
		},
	}

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	backoff := NewPodRecoveryBackoff()
	backoff.now = func() time.Time { return now }

	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(cluster).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	provider := &kafkaclient.MockedProvider{}
	baseKafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
	require.NoError(t, err)
	recordingClient := &clusterWideConfigRecordingClient{KafkaClient: baseKafkaClient}
	provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(recordingClient, closeClient, nil)

	r := New(c, c, cluster, provider).WithPodRecoveryBackoff(backoff)
	makeFailedPod := func(brokerID int32, name string, uid types.UID) *corev1.Pod {
		desired := r.pod(brokerID, cluster.Spec.Brokers[brokerID].BrokerConfig, nil, -1, cluster.Spec.HeadlessServiceEnabled, false, logr.Discard()).(*corev1.Pod)
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(desired))
		pod := desired.DeepCopy()
		pod.Name = name
		pod.UID = uid
		pod.Labels = apiutil.MergeLabels(pod.Labels, map[string]string{v1beta1.BrokerIdLabelKey: strconv.Itoa(int(brokerID))})
		pod.Status = corev1.PodStatus{Phase: corev1.PodFailed, Reason: "OOMKilled"}
		return pod
	}

	pod0 := makeFailedPod(0, "test-cluster-0-failed", "b0-uid-3")
	pod1 := makeFailedPod(1, "test-cluster-1-failed", "b1-uid-2")
	pod2 := makeFailedPod(2, "test-cluster-2-failed", "b2-uid-4")
	pod3 := makeFailedPod(3, "test-cluster-3-failed", "b3-uid-1")
	require.NoError(t, c.Create(ctx, pod0))
	require.NoError(t, c.Create(ctx, pod1))
	require.NoError(t, c.Create(ctx, pod2))
	require.NoError(t, c.Create(ctx, pod3))

	// Broker 0 is on its 3rd failure -> 20s backoff (processed first).
	backoff.AllowDelete(brokerRecoveryKey(cluster.Namespace, cluster.Name, cluster.UID, "0"), "b0-uid-1")
	backoff.AllowDelete(brokerRecoveryKey(cluster.Namespace, cluster.Name, cluster.UID, "0"), "b0-uid-2")
	// Broker 1 is on its 2nd failure -> 10s backoff (shortest, processed second).
	backoff.AllowDelete(brokerRecoveryKey(cluster.Namespace, cluster.Name, cluster.UID, "1"), "b1-uid-1")
	// Broker 2 is on its 4th failure -> 40s backoff (longest, processed after the 10s broker).
	backoff.AllowDelete(brokerRecoveryKey(cluster.Namespace, cluster.Name, cluster.UID, "2"), "b2-uid-1")
	backoff.AllowDelete(brokerRecoveryKey(cluster.Namespace, cluster.Name, cluster.UID, "2"), "b2-uid-2")
	backoff.AllowDelete(brokerRecoveryKey(cluster.Namespace, cluster.Name, cluster.UID, "2"), "b2-uid-3")
	// Broker 3 has no prior failure -> must be deleted immediately even though brokers 0, 1, and 2 are backed off.

	err = r.Reconcile(logr.Discard())
	var backoffErr errorfactory.BrokerRecoveryBackoff
	require.ErrorAs(t, err, &backoffErr)
	require.Equal(t, 10*time.Second, backoffErr.RequeueAfter)

	// Post-loop reconcileClusterWideDynamicConfig must still validate and apply ClusterWideConfig while brokers are in backoff.
	require.Equal(t, []bool{true, false}, recordingClient.validateOnly)
	require.Len(t, recordingClient.alteredConfigs, 2)
	for _, cfg := range recordingClient.alteredConfigs {
		require.Contains(t, cfg, "log.retention.hours")
		require.NotNil(t, cfg["log.retention.hours"])
		require.Equal(t, "48", *cfg["log.retention.hours"])
	}

	// Broker 0, 1, and 2 pods remain (backed off), while broker 3 pod was deleted immediately.
	var got corev1.Pod
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod0), &got))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod1), &got))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod2), &got))
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pod3), &got)))
}

func TestPodRecoveryBackoffClusterUIDIsolationAndPruning(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	b := NewPodRecoveryBackoffWithClock(func() time.Time { return now })

	oldKey := brokerRecoveryKey("kafka", "cluster", types.UID("uid-old"), "0")
	newKey := brokerRecoveryKey("kafka", "cluster", types.UID("uid-new"), "0")
	otherClusterKey := brokerRecoveryKey("kafka", "other", types.UID("uid-other"), "0")

	// Arm backoff for the old cluster instance and an unrelated cluster.
	allowed, wait := b.AllowDelete(oldKey, "pod-old-1")
	require.True(t, allowed)
	require.Zero(t, wait)
	allowed, wait = b.AllowDelete(oldKey, "pod-old-2")
	require.False(t, allowed)
	require.Equal(t, 10*time.Second, wait)

	allowed, wait = b.AllowDelete(otherClusterKey, "pod-other-1")
	require.True(t, allowed)
	require.Zero(t, wait)

	// Recreated cluster with the same namespace/name but a new UID must NOT inherit backoff history.
	allowed, wait = b.AllowDelete(newKey, "pod-new-1")
	require.True(t, allowed)
	require.Zero(t, wait)

	// Pruning the new cluster instance drops stale entries for the same namespace/name with a different UID,
	// while keeping entries for the new UID and unrelated clusters.
	b.PruneClusterBrokers("kafka", "cluster", types.UID("uid-new"), map[string]struct{}{"0": {}})
	require.NotContains(t, b.entries, oldKey)
	require.Contains(t, b.entries, newKey)
	require.Contains(t, b.entries, otherClusterKey)

	// DeleteCluster drops all entries for that namespace/name regardless of UID.
	b.DeleteCluster("kafka", "cluster")
	require.NotContains(t, b.entries, newKey)
	require.Contains(t, b.entries, otherClusterKey)
}
