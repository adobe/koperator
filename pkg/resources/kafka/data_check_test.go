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

	"emperror.dev/errors"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
)

// The time budget for asking Kafka covers the broker checks only. With no time left, a broker is unknown and counts
// as alive, while the disk checks still ask and use no time.
func TestKafkaCheckBudgetCoversBrokerChecksOnly(t *testing.T) {
	t.Parallel()
	const mount = "/kafka-logs"
	cluster := newRecoveryTestCluster(0)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "kafka-0", Namespace: cluster.Namespace, Labels: brokerTestLabels(cluster.Name, "0")},
		Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	setClusterControllerOwnerRef(pod, cluster)
	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithObjects(pod).Build()
	// Broker 0 is not listed as live, and its disk is readable and empty.
	r := New(c, c, cluster, &dataKafka{
		assignments: kafkaclient.ReplicaAssignments{Live: []int32{1}},
		logDirs:     map[string]kafkaclient.LogDir{"/kafka-logs/kafka": {}},
	})

	require.False(t, r.checks().isBrokerAlive("0", pod))
	r.checks().spent = kafkaCheckBudget
	require.True(t, r.checks().isBrokerAlive("0", pod))
	state, _ := r.checks().brokerData("0")
	require.Equal(t, dataUnknown, state)

	state, _ = r.checks().logDirData("0", mount)
	require.Equal(t, dataEmpty, state)
	alive, err := r.checks().isDiskAlive(context.Background(), "0", "/other")
	require.NoError(t, err)
	require.False(t, alive)
	require.Equal(t, kafkaCheckBudget, r.checks().spent)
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
	return oneLogDir(k.replicas), nil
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
			state, reason := r.checks().brokerData("1")
			require.Equal(t, tc.wantState, state, reason)
			require.Equal(t, tc.wantAsked, kafka.asked)
		})
	}
}

func TestBrokerDataStopsAskingWhenTheTimeIsUsedUp(t *testing.T) {
	t.Parallel()
	kafka := &scriptedKafka{live: []int32{0}}
	r := New(nil, nil, newRecoveryTestCluster(0), kafka)
	r.checks().spent = kafkaCheckBudget

	state, _ := r.checks().brokerData("1")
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
				state, reason := New(nil, nil, newRecoveryTestCluster(0), kafka).checks().brokerData("1")
				require.Equal(t, answer.wantState, state, reason)
				require.Equal(t, []int32{0}, kafka.asked)
				if answer.wantState == dataUnknown {
					require.Contains(t, reason, problem.reason)
				}
			})
		}
	}
}

// A forgotten assignment must never read as "empty, delete it".
func TestUnsetDataStateKeepsData(t *testing.T) {
	var state dataState
	require.Equal(t, dataUnknown, state)
}

// A broker that runs but has not opened its port, for example during a log recovery, can still hold data. It counts as
// alive until Kafka says otherwise. A pod whose Kafka is ready while the pod is not has lost its node or a helper.
func TestStartingBrokerIsNotDead(t *testing.T) {
	t.Parallel()
	cluster := newRecoveryTestCluster(0)
	for _, tc := range []struct {
		name   string
		status corev1.ContainerStatus
		want   bool
	}{
		{name: "starting", status: corev1.ContainerStatus{State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}, want: true},
		{name: "exited", status: corev1.ContainerStatus{State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}}},
		{name: "node lost", status: corev1.ContainerStatus{Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.status.Name = kafkaContainerName
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "kafka-0", Namespace: cluster.Namespace, Labels: brokerTestLabels(cluster.Name, "0")},
				Status: corev1.PodStatus{
					Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}},
					ContainerStatuses: []corev1.ContainerStatus{tc.status},
				},
			}
			setClusterControllerOwnerRef(pod, cluster)
			c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithObjects(pod).Build()
			r := New(c, c, cluster, &dataKafka{
				assignments: kafkaclient.ReplicaAssignments{Live: []int32{0}},
				logDirs:     map[string]kafkaclient.LogDir{"/kafka-logs/kafka": {}},
			})
			require.Equal(t, tc.want, r.checks().isBrokerAlive("0", pod))
			alive, err := r.checks().isDiskAlive(t.Context(), "0", "/kafka-logs")
			require.NoError(t, err)
			require.Equal(t, tc.want, alive)
		})
	}
}
