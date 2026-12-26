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
	"path"
	"slices"
	"strconv"
	"time"

	"emperror.dev/errors"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	apiutil "github.com/banzaicloud/koperator/api/util"
	banzaiv1beta1 "github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	"github.com/banzaicloud/koperator/pkg/scale"
)

// kafkaCheckBudget limits the time that one reconcile spends on asking Kafka about removed brokers. It is shared,
// so that several kept brokers cannot add up. Four request deadlines: enough for a full topic list from each of
// 30 brokers at 4 seconds each.
const kafkaCheckBudget = 2 * time.Minute

type dataState int

const (
	// dataUnknown is the zero value, so that a state that was never set keeps the data.
	dataUnknown dataState = iota
	dataPresent
	dataEmpty
)

// dataCheck answers what Kafka says about the data of the brokers and disks of one reconcile. It does not decide
// what happens with the data, and it does not look at the storage: see noDataLeft.
type dataCheck struct {
	client   client.Client
	reader   client.Reader
	cluster  *banzaiv1beta1.KafkaCluster
	provider kafkaclient.Provider
	// spent is how much of kafkaCheckBudget the broker checks used. The disk checks are not counted.
	spent time.Duration
}

// checks returns the data check of this reconcile.
func (r *Reconciler) checks() *dataCheck {
	if r.pass.check == nil {
		r.pass.check = &dataCheck{client: r.Client, reader: r.DirectClient, cluster: r.KafkaCluster,
			provider: r.kafkaClientProvider}
	}
	return r.pass.check
}

func (d *dataCheck) withKafkaClient(f func(kafkaclient.KafkaClient) error) error {
	kafkaClient, closeClient, err := d.provider.NewFromCluster(d.client, d.cluster)
	if err != nil {
		return errors.WrapIf(err, "could not connect to Kafka")
	}
	defer closeClient()
	return f(kafkaClient)
}

// withBrokerCheck runs f with a Kafka client, within what is left of kafkaCheckBudget.
func (d *dataCheck) withBrokerCheck(f func(context.Context, kafkaclient.KafkaClient) error) error {
	left := kafkaCheckBudget - d.spent
	if left <= 0 {
		return errors.New("no time is left in this reconcile to ask Kafka")
	}
	start := time.Now()
	defer func() { d.spent += time.Since(start) }()
	ctx, cancel := context.WithTimeout(context.Background(), left)
	defer cancel()
	return d.withKafkaClient(func(kafkaClient kafkaclient.KafkaClient) error {
		return f(ctx, kafkaClient)
	})
}

// brokerData asks Kafka whether a broker still holds replicas. A full topic list is expensive on a large cluster,
// so a live broker is asked for its log dirs first.
func (d *dataCheck) brokerData(brokerID string) (dataState, string) {
	state, reason := dataUnknown, ""
	err := d.withBrokerCheck(func(ctx context.Context, kafkaClient kafkaclient.KafkaClient) error {
		parsed, err := strconv.ParseInt(brokerID, 10, 32)
		if err != nil {
			return err
		}
		id := int32(parsed)
		live, err := kafkaClient.LiveBrokers(ctx)
		if err != nil {
			return err
		}
		if len(live) == 0 {
			return errors.New("Kafka lists no live broker")
		}
		if slices.Contains(live, id) {
			state, reason, err = liveBrokerData(ctx, kafkaClient, id, live)
		} else {
			state, reason, err = deadBrokerData(ctx, kafkaClient, id, live)
		}
		return err
	})
	if err != nil {
		return dataUnknown, err.Error()
	}
	return state, reason
}

const stillAssigned = "Kafka still assigns replicas to the broker"

func liveBrokerData(ctx context.Context, kafkaClient kafkaclient.KafkaClient, id int32, live []int32) (dataState, string, error) {
	// A problem with the log dirs never makes the broker empty. It does not stop a drain either: replicas that Kafka
	// assigns to the broker have other copies to move, and without a drain the removal stays stuck.
	replicas, dirsErr := logDirReplicas(kafkaClient, id)
	// One topic list is enough next to the log dirs. Ask another broker if there is one: it does not share a
	// delay in the metadata of this broker.
	from := id
	if other := slices.IndexFunc(live, func(broker int32) bool { return broker != id }); other >= 0 {
		from = live[other]
	}
	assignments, err := kafkaClient.ReplicaAssignments(ctx, from)
	switch {
	case err == nil && assignments.Assigned[id]:
		return dataPresent, stillAssigned, nil
	case dirsErr != nil:
		return dataUnknown, "", errors.Combine(dirsErr, err)
	case err != nil:
		return dataUnknown, "", err
	case replicas > 0:
		// The metadata does not assign these replicas, so a drain would not move them. Keep the data.
		return dataUnknown, fmt.Sprintf("the broker holds %d replicas that Kafka does not assign to it", replicas), nil
	}
	return dataEmpty, "", nil
}

// logDirReplicas counts the replicas in the log dirs of a live broker. It fails unless it can read every one.
func logDirReplicas(kafkaClient kafkaclient.KafkaClient, id int32) (int, error) {
	dirs, err := kafkaClient.LogDirs(id)
	if err != nil {
		return 0, err
	}
	// Every broker has a log dir. An empty list is how an old broker answers a caller that is not authorized.
	if len(dirs) == 0 {
		return 0, errors.New("the broker reports no log dirs")
	}
	replicas := 0
	for name, dir := range dirs {
		if dir.Err != nil {
			return 0, errors.WrapIff(dir.Err, "log dir %s cannot be read", name)
		}
		replicas += dir.Replicas
	}
	return replicas, nil
}

// deadBrokerData has only the metadata to go by, so every live broker must agree that nothing is assigned.
func deadBrokerData(ctx context.Context, kafkaClient kafkaclient.KafkaClient, id int32, live []int32) (dataState, string, error) {
	for i := 0; i < len(live); i++ {
		assignments, err := kafkaClient.ReplicaAssignments(ctx, live[i])
		if err != nil {
			return dataUnknown, "", err
		}
		if assignments.Assigned[id] {
			return dataPresent, stillAssigned, nil
		}
		for _, broker := range assignments.Live {
			if broker == id {
				return dataUnknown, "", errors.Errorf("broker %d lists the broker as live again", live[i])
			}
			if !slices.Contains(live, broker) {
				live = append(live, broker)
			}
		}
	}
	return dataEmpty, "", nil
}

// logDirData asks a broker whether one of its disks still holds replicas.
func (d *dataCheck) logDirData(brokerID, mountPath string) (dataState, string) {
	state, reason := dataUnknown, ""
	err := d.withKafkaClient(func(kafkaClient kafkaclient.KafkaClient) error {
		dir, found, err := logDirOfMount(kafkaClient, brokerID, mountPath)
		switch {
		case err != nil:
			return err
		case !found:
			reason = "the broker does not report the log dir"
		case dir.Err != nil:
			return errors.WrapIf(dir.Err, "the log dir cannot be read")
		case dir.Replicas > 0:
			state, reason = dataPresent, fmt.Sprintf("the log dir still holds %d replicas", dir.Replicas)
		default:
			state = dataEmpty
		}
		return nil
	})
	if err != nil {
		return dataUnknown, err.Error()
	}
	return state, reason
}

func logDirOfMount(kafkaClient kafkaclient.KafkaClient, brokerID, mountPath string) (kafkaclient.LogDir, bool, error) {
	id, err := strconv.ParseInt(brokerID, 10, 32)
	if err != nil {
		return kafkaclient.LogDir{}, false, err
	}
	dirs, err := kafkaClient.LogDirs(int32(id))
	if err != nil {
		return kafkaclient.LogDir{}, false, err
	}
	want := path.Clean(scale.LogDirOfMountPath(mountPath))
	for name, dir := range dirs {
		if path.Clean(name) == want {
			return dir, true, nil
		}
	}
	return kafkaclient.LogDir{}, false, nil
}

// isBrokerAlive reports whether the broker has a ready pod and Kafka counts it as live. If Kafka cannot tell,
// a broker with a ready pod is considered alive.
func (d *dataCheck) isBrokerAlive(brokerID string, pod *corev1.Pod) bool {
	if !isPodServing(pod) {
		return false
	}
	alive := true
	_ = d.withBrokerCheck(func(ctx context.Context, kafkaClient kafkaclient.KafkaClient) error {
		live, err := kafkaClient.LiveBrokers(ctx)
		if err != nil {
			return err
		}
		alive = slices.ContainsFunc(live, func(id int32) bool { return strconv.Itoa(int(id)) == brokerID })
		return nil
	})
	return alive
}

// isDiskAlive reports whether the broker can still read the disk, so that it can still be drained.
func (d *dataCheck) isDiskAlive(ctx context.Context, brokerID, mountPath string) (bool, error) {
	pods := &corev1.PodList{}
	if err := d.reader.List(ctx, pods, client.InNamespace(d.cluster.Namespace), client.MatchingLabels(
		apiutil.MergeLabels(apiutil.LabelsForKafka(d.cluster.Name), map[string]string{banzaiv1beta1.BrokerIdLabelKey: brokerID}),
	)); err != nil {
		return false, errors.WrapIfWithDetails(err, "could not list pods of broker", "id", brokerID)
	}
	ready := slices.ContainsFunc(filterManagedBrokerPods(pods.Items, d.cluster), func(pod corev1.Pod) bool {
		return isPodServing(&pod)
	})
	if !ready {
		return false, nil
	}
	alive := true
	_ = d.withKafkaClient(func(kafkaClient kafkaclient.KafkaClient) error {
		dir, found, err := logDirOfMount(kafkaClient, brokerID, mountPath)
		if err != nil {
			return err
		}
		alive = found && dir.Err == nil
		return nil
	})
	return alive, nil
}
