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

package kafkaclient

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/twmb/franz-go/pkg/kmsg"
)

// ReplicaAssignments is the topic metadata of one broker: the brokers that it lists as live, and those that hold
// a replica of any partition.
type ReplicaAssignments struct {
	Live     []int32
	Assigned map[int32]bool
}

// LogDir is the content of one log directory of a broker. Err is set if the broker cannot read the directory.
type LogDir struct {
	Replicas int
	Err      error
}

// LiveBrokers asks for the brokers only, without topics. It is used to decide whether data may be deleted, so it
// must not miss a live broker: an answer can be stale, so it asks every broker that any answer lists, and it fails
// if one of them does not answer. Each request has its own deadline within ctx.
func (k *kafkaClient) LiveBrokers(ctx context.Context) ([]int32, error) {
	var live []int32
	add := func(metadata *kmsg.MetadataResponse) error {
		if len(metadata.Brokers) == 0 {
			return errors.New("metadata has no brokers")
		}
		for _, broker := range metadata.Brokers {
			if !slices.Contains(live, broker.NodeID) {
				live = append(live, broker.NodeID)
			}
		}
		return nil
	}

	requestCtx, cancel := context.WithTimeout(ctx, k.timeout)
	defer cancel()
	first, err := brokerMetadataRequest().RequestWith(requestCtx, k.client)
	if err != nil {
		return nil, fmt.Errorf("could not fetch brokers: %w", err)
	}
	if err := add(first); err != nil {
		return nil, err
	}
	for i := 0; i < len(live); i++ {
		metadata, err := k.metadataOfBroker(ctx, live[i], brokerMetadataRequest())
		if err != nil {
			return nil, err
		}
		if err := add(metadata); err != nil {
			return nil, fmt.Errorf("metadata of broker %d: %w", live[i], err)
		}
	}
	slices.Sort(live)
	return live, nil
}

// ReplicaAssignments reads all topics from one broker. It is used to decide whether data may be deleted, so it
// fails unless the broker answers with the replicas of at least one topic.
func (k *kafkaClient) ReplicaAssignments(ctx context.Context, from int32) (ReplicaAssignments, error) {
	metadata, err := k.metadataOfBroker(ctx, from, topicMetadataRequest())
	if err != nil {
		return ReplicaAssignments{}, err
	}
	// Only to fail on an incomplete answer: the offline and out-of-sync brokers are not used here.
	if _, _, err := replicaHealthFromMetadata(metadata); err != nil {
		return ReplicaAssignments{}, fmt.Errorf("metadata of broker %d: %w", from, err)
	}
	if len(metadata.Topics) == 0 {
		return ReplicaAssignments{}, fmt.Errorf("metadata of broker %d has no topics", from)
	}
	result := ReplicaAssignments{Assigned: map[int32]bool{}}
	for _, broker := range metadata.Brokers {
		result.Live = append(result.Live, broker.NodeID)
	}
	for _, topic := range metadata.Topics {
		for _, partition := range topic.Partitions {
			for _, brokerID := range partition.Replicas {
				result.Assigned[brokerID] = true
			}
		}
	}
	return result, nil
}

func (k *kafkaClient) metadataOfBroker(ctx context.Context, brokerID int32, request *kmsg.MetadataRequest) (*kmsg.MetadataResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, k.timeout)
	defer cancel()
	response, err := k.client.Broker(int(brokerID)).Request(ctx, request)
	if err != nil {
		return nil, fmt.Errorf("could not fetch metadata from broker %d: %w", brokerID, err)
	}
	metadata, ok := response.(*kmsg.MetadataResponse)
	if !ok {
		return nil, fmt.Errorf("unexpected metadata response from broker %d", brokerID)
	}
	return metadata, nil
}

// LogDirs returns the log directories of a live broker, keyed by path, including replicas that are still moving in.
func (k *kafkaClient) LogDirs(brokerID int32) (map[string]LogDir, error) {
	ctx, cancel := k.requestContext()
	defer cancel()
	described, err := k.admin.DescribeBrokerLogDirs(ctx, brokerID, nil)
	if err != nil {
		return nil, fmt.Errorf("could not describe the log dirs of broker %d: %w", brokerID, err)
	}
	dirs := make(map[string]LogDir, len(described))
	for path, dir := range described {
		replicas := 0
		for _, partitions := range dir.Topics {
			replicas += len(partitions)
		}
		dirs[path] = LogDir{Replicas: replicas, Err: dir.Err}
	}
	return dirs, nil
}
