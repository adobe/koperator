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
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
)

// passKafka is a healthy Kafka, except for the replicas that it reports out of sync, and that the dynamic config of a
// broker cannot be read.
type passKafka struct {
	*dataKafka
	outOfSync []int32
}

func (k passKafka) ReplicaHealth() (offline, outOfSync []int32, err error) {
	return nil, k.outOfSync, nil
}

func (k passKafka) NewFromCluster(client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
	return k, func() {}, nil
}

func (k passKafka) DescribePerBrokerConfig(int32, []string) ([]kafkaclient.ConfigEntry, error) {
	return nil, errors.New("describe failed")
}

func (k passKafka) DescribeClusterWideConfig() ([]kafkaclient.ConfigEntry, error) { return nil, nil }

// The reasons why a pass over the brokers can end early.
type passOutcomes struct {
	rollingGate  bool // broker 0 needs a restart that has to wait
	configError  bool // the dynamic config of broker 1 cannot be set
	deferred     bool // broker 3 left the spec and Cruise Control is not ready
	diskRemoval  bool // broker 0 has a disk that left the spec and still has to drain
	retainedData bool // broker 0 has a drained disk that cannot be proven empty
	backoff      bool // the failed pod of broker 2 has to wait before it is replaced
	longBackoff  bool // and it waits longer than the time after which kept data is checked again
}

// TestPassResultPriority pins which of the outcomes of one pass decides the returned error.
func TestPassResultPriority(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		outcomes passOutcomes
		want     string
	}{
		{passOutcomes{}, "no error"},
		{passOutcomes{rollingGate: true}, "rolling upgrade"},
		{passOutcomes{configError: true}, "dynamic config"},
		{passOutcomes{deferred: true}, "Cruise Control not ready"},
		{passOutcomes{diskRemoval: true}, "disk removal"},
		{passOutcomes{retainedData: true}, "retained data 20s"},
		{passOutcomes{backoff: true}, "backoff 10s"},
		// A pass that waits for Cruise Control or for a disk removal restarts no broker and sets no dynamic config.
		{passOutcomes{rollingGate: true, configError: true}, "rolling upgrade"},
		{passOutcomes{rollingGate: true, deferred: true}, "Cruise Control not ready"},
		{passOutcomes{rollingGate: true, diskRemoval: true}, "disk removal"},
		{passOutcomes{rollingGate: true, retainedData: true}, "rolling upgrade"},
		{passOutcomes{rollingGate: true, backoff: true}, "rolling upgrade"},
		{passOutcomes{configError: true, deferred: true}, "Cruise Control not ready"},
		{passOutcomes{configError: true, diskRemoval: true}, "disk removal"},
		{passOutcomes{configError: true, retainedData: true}, "dynamic config"},
		{passOutcomes{configError: true, backoff: true}, "dynamic config"},
		{passOutcomes{deferred: true, diskRemoval: true}, "Cruise Control not ready"},
		{passOutcomes{deferred: true, retainedData: true}, "Cruise Control not ready"},
		{passOutcomes{deferred: true, backoff: true}, "Cruise Control not ready"},
		{passOutcomes{diskRemoval: true, retainedData: true}, "disk removal"},
		{passOutcomes{diskRemoval: true, backoff: true}, "disk removal + backoff 10s"},
		{passOutcomes{retainedData: true, backoff: true}, "retained data 10s"},
		{passOutcomes{retainedData: true, backoff: true, longBackoff: true}, "retained data 20s"},
		{passOutcomes{diskRemoval: true, backoff: true, longBackoff: true}, "disk removal + backoff 40s"},
	}

	for _, tc := range testCases {
		t.Run(fmt.Sprintf("%+v", tc.outcomes), func(t *testing.T) {
			t.Parallel()
			status, err := runPass(t, tc.outcomes)
			require.Equal(t, tc.want, describePassError(err), "%v", err)

			// What the pass found is in the status, however the pass ended.
			volumes := status.BrokersState["0"].GracefulActionState.VolumeStates
			if tc.outcomes.diskRemoval {
				require.Equal(t, v1beta1.GracefulDiskRemovalRequired, volumes["/new-disk"].CruiseControlVolumeState)
			}
			var retained []string
			for _, data := range status.RetainedData {
				retained = append(retained, data.BrokerID+data.MountPath)
			}
			if tc.outcomes.retainedData {
				require.Contains(t, retained, "0/done-disk")
			}
		})
	}
}

func describePassError(err error) string {
	if err == nil {
		return "no error"
	}
	var parts []string
	if errors.As(err, &errorfactory.ReconcileRollingUpgrade{}) {
		parts = append(parts, "rolling upgrade")
	}
	if strings.Contains(err.Error(), "setting dynamic configs") {
		parts = append(parts, "dynamic config")
	}
	if errors.As(err, &errorfactory.CruiseControlNotReady{}) {
		parts = append(parts, "Cruise Control not ready")
	}
	if errors.As(err, &errorfactory.CruiseControlTaskRunning{}) {
		parts = append(parts, "disk removal")
	}
	var backoff errorfactory.BrokerRecoveryBackoff
	if errors.As(err, &backoff) {
		what := "backoff"
		if strings.Contains(backoff.Error(), "removal of brokers or disks") {
			what = "retained data"
		}
		parts = append(parts, what+" "+backoff.RequeueAfter.String())
	}
	if len(parts) == 0 {
		return err.Error()
	}
	return strings.Join(parts, " + ")
}

func runPass(t *testing.T, outcomes passOutcomes) (v1beta1.KafkaClusterStatus, error) {
	t.Helper()
	ctx := context.Background()

	brokerIDs := []int32{0, 1}
	if outcomes.backoff {
		brokerIDs = append(brokerIDs, 2)
	}
	cluster := newRecoveryTestCluster(brokerIDs...)
	cluster.UID = "test-cluster-uid"
	cluster.Spec.RollingUpgradeConfig.FailureThreshold = 1
	cluster.Spec.RollingUpgradeConfig.ConcurrentBrokerRestartCountPerRack = 1
	if outcomes.configError {
		cluster.Spec.Brokers[1].BrokerConfig.Config = "num.io.threads=4\n"
	}
	logDirs := map[string]kafkaclient.LogDir{"/kafka-logs-0/kafka": {}}

	objects := []client.Object{cluster}
	for _, id := range brokerIDs {
		name := fmt.Sprintf("%d", id)
		objects = append(objects, makeBoundTestPVC(t, cluster, "storage-"+name, name, "/kafka-logs-0"))
	}
	volumes := map[string]v1beta1.VolumeState{}
	addDisk := func(mountPath string, state v1beta1.CruiseControlVolumeState) {
		volumes[mountPath] = v1beta1.VolumeState{CruiseControlVolumeState: state}
		objects = append(objects, makeBoundTestPVC(t, cluster, "storage-0"+strings.ReplaceAll(mountPath, "/", "-"), "0", mountPath))
	}
	if outcomes.diskRemoval {
		addDisk("/new-disk", v1beta1.GracefulDiskRebalanceSucceeded)
	}
	if outcomes.retainedData {
		addDisk("/done-disk", v1beta1.GracefulDiskRemovalSucceeded)
		logDirs["/done-disk/kafka"] = kafkaclient.LogDir{Err: errors.New("offline")}
	}
	state := cluster.Status.BrokersState["0"]
	state.GracefulActionState.VolumeStates = volumes
	cluster.Status.BrokersState["0"] = state
	if outcomes.deferred {
		cluster.Status.BrokersState["3"] = v1beta1.BrokerState{
			GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleSucceeded},
		}
	}

	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithStatusSubresource(cluster).WithObjects(objects...).Build()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	kafka := passKafka{dataKafka: &dataKafka{logDirs: logDirs, assignments: assigned(0, 1, 2, 3)}}
	if outcomes.rollingGate {
		kafka.outOfSync = []int32{1}
	}
	r := New(c, c, cluster, kafka).WithPodRecoveryBackoff(NewPodRecoveryBackoffWithClock(func() time.Time { return now }))

	createPod := func(id string, phase corev1.PodPhase, spec *corev1.Pod) {
		pod := spec.DeepCopy()
		setClusterControllerOwnerRef(pod, cluster)
		pod.Name, pod.GenerateName = "test-cluster-"+id, ""
		pod.UID = "uid-" + pod.UID
		pod.Status = corev1.PodStatus{Phase: phase}
		if phase == corev1.PodRunning {
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		}
		require.NoError(t, c.Create(ctx, pod))
	}
	for _, broker := range cluster.Spec.Brokers {
		brokerConfig, err := broker.GetBrokerConfig(cluster.Spec)
		require.NoError(t, err)
		desired, err := r.desiredPodForBroker(ctx, broker, brokerConfig, nil, -1, cluster.Spec.HeadlessServiceEnabled, false, logr.Discard())
		require.NoError(t, err)
		if outcomes.rollingGate && broker.Id == 0 {
			desired.Spec.Containers[0].Image = "kafka:3.8.0"
		}
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(desired))
		phase := corev1.PodRunning
		if broker.Id == 2 {
			phase = corev1.PodFailed
		}
		createPod(fmt.Sprintf("%d", broker.Id), phase, desired)
	}
	if outcomes.deferred {
		removed := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: cluster.Namespace, Labels: brokerTestLabels(cluster.Name, "3")},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
		}
		createPod("3", corev1.PodRunning, removed)
	}
	if outcomes.backoff {
		failed := &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: "test-cluster-2"}, failed))
		// An earlier pod of the broker was already replaced.
		failed.UID = "uid-of-the-earlier-pod"
		require.NoError(t, r.checkPodRecoveryBackoff(logr.Discard(), failed, "2", false))
		if outcomes.longBackoff {
			for _, uid := range []types.UID{"second", "third"} {
				failed.UID = uid
				_ = r.checkPodRecoveryBackoff(logr.Discard(), failed, "2", false)
				now = now.Add(time.Hour / 100)
			}
		}
	}

	err := r.Reconcile(logr.Discard())
	latest := &v1beta1.KafkaCluster{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), latest))
	return latest.Status, err
}

// countingKafka counts how often a connection is opened and closed.
type countingKafka struct {
	kafkaclient.KafkaClient
	err            error
	opened, closed int
}

func (k *countingKafka) NewFromCluster(client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
	k.opened++
	return k, func() { k.closed++ }, k.err
}

func TestKafkaClientIsOpenedOncePerPass(t *testing.T) {
	t.Parallel()
	for _, wantErr := range []error{nil, errors.New("frozen")} {
		kafka := &countingKafka{err: wantErr}
		r := New(nil, nil, &v1beta1.KafkaCluster{}, kafka)
		r.closeKafkaClient()
		for range 3 {
			_, err := r.kafkaClient()
			require.ErrorIs(t, err, wantErr)
			require.Equal(t, wantErr != nil, errors.As(err, &errorfactory.BrokersUnreachable{}))
		}
		r.closeKafkaClient()
		require.Equal(t, 1, kafka.opened)
		require.Equal(t, wantErr == nil, kafka.closed == 1)
	}
}
