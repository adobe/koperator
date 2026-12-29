// Copyright © 2019 Cisco Systems, Inc. and/or its affiliates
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

package kafkaclient

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/banzaicloud/koperator/pkg/errorfactory"
)

type TopicDetail struct {
	NumPartitions     int32
	ReplicationFactor int16
	ConfigEntries     map[string]*string
}

// CreateTopicOptions holds info about topic configuration
type CreateTopicOptions struct {
	Name              string
	Partitions        int32
	ReplicationFactor int16
	Config            map[string]*string
}

func topicMetadataRequest(names ...string) *kmsg.MetadataRequest {
	req := kmsg.NewPtrMetadataRequest()
	for _, name := range names {
		req.Topics = append(req.Topics, kmsg.MetadataRequestTopic{Topic: kmsg.StringPtr(name)})
	}
	return req
}

// GetTopic reads the metadata and the configuration of a topic. It returns nil if the topic does not exist.
func (k *kafkaClient) GetTopic(parent context.Context, topicName string) (*TopicDetail, error) {
	if topicName == "" {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(parent, k.timeout)
	// Read fresh topic metadata and describe configs on the same broker.
	metadata, broker, err := k.fetchMetadataWithBroker(ctx, topicMetadataRequest(topicName))
	cancel()
	if err != nil {
		return nil, err
	}
	ctx, cancel = context.WithTimeout(parent, k.timeout)
	defer cancel()
	detail, err := readTopic(ctx, topicName, metadata, broker)
	if !isBrokerConnectionError(err) {
		return detail, err
	}

	// Repeat both reads under the original configuration deadline. Another
	// broker's older metadata must not turn a known topic into a missing one.
	metadata, broker, retryErr := k.fetchMetadataWithBroker(ctx, topicMetadataRequest(topicName))
	if retryErr != nil {
		return nil, retryErr
	}
	detail, retryErr = readTopic(ctx, topicName, metadata, broker)
	if retryErr == nil && detail == nil {
		return nil, fmt.Errorf("could not confirm config for previously observed topic %q: %w", topicName, err)
	}
	return detail, retryErr
}

// readTopic returns nil if the metadata does not have the topic.
func readTopic(ctx context.Context, name string, metadata *kmsg.MetadataResponse, broker *kgo.Broker) (*TopicDetail, error) {
	meta, err := findTopic(metadata, name)
	if errors.Is(err, kerr.UnknownTopicOrPartition) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	partitions, replicas := len(meta.Partitions), 0
	if partitions > 0 {
		replicas = len(meta.Partitions[0].Replicas)
	}
	if partitions > math.MaxInt32 || replicas > math.MaxInt16 {
		return nil, fmt.Errorf("topic %q has an invalid partition or replica count", name)
	}

	req := kmsg.NewPtrDescribeConfigsRequest()
	req.Resources = []kmsg.DescribeConfigsRequestResource{{ResourceType: kmsg.ConfigResourceTypeTopic, ResourceName: name}}
	configs, err := req.RequestWith(ctx, broker)
	if err != nil {
		return nil, err
	}
	for _, resource := range configs.Resources {
		if resource.ResourceName != name {
			continue
		}
		// Keep visible topics when config authorization differs from metadata authorization.
		if err := brokerResponseError(resource.ErrorCode, resource.ErrorMessage); err != nil && resource.ErrorCode != kerr.TopicAuthorizationFailed.Code {
			return nil, fmt.Errorf("could not describe config for topic %q: %w", name, err)
		}
		detail := &TopicDetail{NumPartitions: int32(partitions), ReplicationFactor: int16(replicas), ConfigEntries: map[string]*string{}}
		for _, config := range resource.Configs {
			if !config.IsDefault && config.Source != kmsg.ConfigSourceDefaultConfig && !config.IsSensitive {
				detail.ConfigEntries[config.Name] = config.Value
			}
		}
		return detail, nil
	}
	return nil, fmt.Errorf("missing describe config response for topic %q", name)
}

// findTopic returns the error of the topic, which is kerr.UnknownTopicOrPartition if it is not in the metadata.
func findTopic(metadata *kmsg.MetadataResponse, name string) (*kmsg.MetadataResponseTopic, error) {
	for i := range metadata.Topics {
		if topic := &metadata.Topics[i]; topic.Topic != nil && *topic.Topic == name {
			return topic, kerr.ErrorForCode(topic.ErrorCode)
		}
	}
	return nil, kerr.UnknownTopicOrPartition
}

// topicMetadata asks Kafka for the topic, and returns kerr.UnknownTopicOrPartition if there is no such topic.
func (k *kafkaClient) topicMetadata(topic string) (*kmsg.MetadataResponseTopic, error) {
	ctx, cancel := k.requestContext()
	defer cancel()
	metadata, err := topicMetadataRequest(topic).RequestWith(ctx, k.client)
	if err != nil {
		return nil, err
	}
	return findTopic(metadata, topic)
}

// CreateTopic creates a topic with the given options
func (k *kafkaClient) CreateTopic(opts *CreateTopicOptions) error {
	ctx, cancel := k.requestContext()
	defer cancel()
	result, err := k.admin.CreateTopic(ctx, opts.Partitions, opts.ReplicationFactor, opts.Config, opts.Name)
	if err != nil {
		if result.ErrMessage != "" {
			err = fmt.Errorf("%s: %w", result.ErrMessage, err)
		}
		return errorfactory.New(errorfactory.CreateTopicError{}, err, "failed to create topic")
	}
	return nil
}

// topicDeletionWait limits how long DeleteTopic waits, so that a topic that does not go away blocks no worker.
const topicDeletionWait = 30 * time.Second

// DeleteTopic deletes a topic, and waits until the topic doesn't appear in the metadata of the cluster.
func (k *kafkaClient) DeleteTopic(topicName string) error {
	ctx, cancel := k.requestContext()
	deleted, err := k.admin.DeleteTopic(ctx, topicName)
	cancel()
	if err != nil {
		return err
	}
	for range int(topicDeletionWait / time.Second) {
		time.Sleep(time.Second)
		topic, err := k.topicMetadata(topicName)
		if errors.Is(err, kerr.UnknownTopicOrPartition) {
			return nil
		}
		if err != nil {
			return err
		}
		// A client can create a topic with the same name at once. Kafka before 2.8 has no topic IDs.
		if unknown := (kadm.TopicID{}); deleted.ID != unknown && topic.TopicID != unknown && deleted.ID != topic.TopicID {
			return nil
		}
		log.Info(fmt.Sprintf("Topic %s still going down for deletion", topicName))
	}
	return fmt.Errorf("topic %s is still there %s after its deletion", topicName, topicDeletionWait)
}

// EnsurePartitionCount will check if a partition increase is requested and apply
// the changed.
func (k *kafkaClient) EnsurePartitionCount(topic string, desired int32) (bool, error) {
	current, err := k.topicMetadata(topic)
	if err != nil {
		if errors.Is(err, kerr.UnknownTopicOrPartition) {
			return false, errorfactory.New(errorfactory.TopicNotFound{}, err, fmt.Sprintf("could not find topic %s", topic))
		}
		return false, errorfactory.New(errorfactory.BrokersRequestError{}, err, "error describing topics")
	}
	if int(desired) == len(current.Partitions) {
		return false, nil
	}

	ctx, cancel := k.requestContext()
	defer cancel()
	results, err := k.admin.UpdatePartitions(ctx, int(desired), topic)
	if err != nil {
		return true, err
	}
	result, ok := results[topic]
	if !ok {
		return true, fmt.Errorf("missing create partitions response for topic %q", topic)
	}
	if result.Err != nil && result.ErrMessage != "" {
		return true, fmt.Errorf("%s: %w", result.ErrMessage, result.Err)
	}
	return true, result.Err
}

// EnsureTopicConfig is an idempotent call to ensure topic configuration overrides
func (k *kafkaClient) EnsureTopicConfig(topic string, desiredConf map[string]*string) error {
	ctx, cancel := k.requestContext()
	defer cancel()
	results, err := k.admin.AlterTopicConfigsState(ctx, replacementConfigEntries(desiredConf), topic)
	return configReplacementResult(results, err, kmsg.ConfigResourceTypeTopic, topic)
}
