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

	"github.com/twmb/franz-go/pkg/kmsg"
)

// PartitionHealth returns the number of partitions without a leader and the brokers that are listed, from one
// metadata answer that lists brokers.
func (k *kafkaClient) PartitionHealth() (leaderless int, brokers []int32, err error) {
	ctx, cancel := k.requestContext()
	defer cancel()
	metadata, err := k.metadataWithBrokers(ctx)
	if err != nil {
		return 0, nil, fmt.Errorf("could not fetch metadata: %w", err)
	}
	for _, broker := range metadata.Brokers {
		brokers = append(brokers, broker.NodeID)
	}
	for _, topic := range metadata.Topics {
		for _, partition := range topic.Partitions {
			if partition.Leader < 0 {
				leaderless++
			}
		}
	}
	return leaderless, brokers, nil
}

// metadataWithBrokers returns the topic metadata of the first broker that lists any broker. A broker that has just
// started can answer with none, which says nothing about the cluster.
func (k *kafkaClient) metadataWithBrokers(ctx context.Context) (*kmsg.MetadataResponse, error) {
	metadata, err := topicMetadataRequest().RequestWith(ctx, k.client)
	for i := 0; (err != nil || len(metadata.Brokers) == 0) && i < len(k.brokers); i++ {
		metadata, err = k.metadataOfBroker(ctx, k.brokers[i].ID, topicMetadataRequest())
	}
	if err == nil && len(metadata.Brokers) == 0 {
		err = errors.New("no broker lists any broker")
	}
	return metadata, err
}
