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
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/banzaicloud/koperator/pkg/errorfactory"
)

// elrFeature is the Kafka feature for eligible leader replicas (KIP-966). Kafka 3.9 does not have it.
const elrFeature = "eligible.leader.replicas.version"

type ConfigEntry struct {
	Name  string
	Value string
}

func (k *kafkaClient) AlterClusterWideConfig(configChange map[string]*string, validateOnly bool) error {
	return k.alterBrokerConfig(configChange, validateOnly)
}

func (k *kafkaClient) DescribeClusterWideConfig() ([]ConfigEntry, error) {
	return k.describeBrokerConfig("", nil)
}

func (k *kafkaClient) IsELREnabled() (bool, error) {
	ctx, cancel := k.requestContext()
	defer cancel()
	req := kmsg.NewPtrApiVersionsRequest()
	req.ClientSoftwareName = clientID
	req.ClientSoftwareVersion = "unknown" // Kafka rejects an empty version.
	response, err := req.RequestWith(ctx, k.client)
	if err != nil {
		return false, err
	}
	if err := kerr.ErrorForCode(response.ErrorCode); err != nil {
		return false, err
	}
	return slices.ContainsFunc(response.FinalizedFeatures, func(feature kmsg.ApiVersionsResponseFinalizedFeature) bool {
		return feature.Name == elrFeature && feature.MaxVersionLevel > 0
	}), nil
}

func (k *kafkaClient) AlterPerBrokerConfig(brokerID int32, configChange map[string]*string, validateOnly bool) error {
	if err := k.requireBroker(brokerID); err != nil {
		return err
	}
	return k.alterBrokerConfig(configChange, validateOnly, brokerID)
}

func (k *kafkaClient) DescribePerBrokerConfig(brokerID int32, keys []string) ([]ConfigEntry, error) {
	if err := k.requireBroker(brokerID); err != nil {
		return nil, err
	}
	return k.describeBrokerConfig(strconv.Itoa(int(brokerID)), keys)
}

func (k *kafkaClient) requireBroker(brokerID int32) error {
	if !slices.ContainsFunc(k.brokers, func(broker Broker) bool { return broker.ID == brokerID }) {
		return errorfactory.New(errorfactory.BrokersNotReady{}, errors.New("brokerNotReady"), fmt.Sprintf("could not get %d broker", brokerID))
	}
	return nil
}

func (k *kafkaClient) alterBrokerConfig(changes map[string]*string, validateOnly bool, brokers ...int32) error {
	ctx, cancel := k.requestContext()
	defer cancel()
	alter := k.admin.AlterBrokerConfigsState
	if validateOnly {
		alter = k.admin.ValidateAlterBrokerConfigsState
	}
	name := ""
	if len(brokers) > 0 {
		name = strconv.Itoa(int(brokers[0]))
	}
	results, err := alter(ctx, replacementConfigEntries(changes), brokers...)
	return configReplacementResult(results, err, kmsg.ConfigResourceTypeBroker, name)
}

func replacementConfigEntries(changes map[string]*string) []kadm.AlterConfig {
	entries := make([]kadm.AlterConfig, 0, len(changes))
	for key, value := range changes {
		entries = append(entries, kadm.AlterConfig{Name: key, Value: value})
	}
	return entries
}

func configReplacementResult(results kadm.AlterConfigsResponses, err error, kind kmsg.ConfigResourceType, name string) error {
	if err != nil {
		return err
	}
	result, err := results.On(name, nil)
	if err != nil {
		return fmt.Errorf("missing alter config response for %s %q", kind, name)
	}
	if result.Err != nil && result.ErrMessage != "" {
		return fmt.Errorf("%s: %w", result.ErrMessage, result.Err)
	}
	return result.Err
}

func (k *kafkaClient) describeBrokerConfig(name string, keys []string) ([]ConfigEntry, error) {
	if len(keys) == 0 {
		keys = nil // Kafka uses a null filter to return all keys.
	}
	ctx, cancel := k.requestContext()
	defer cancel()
	req := kmsg.NewPtrDescribeConfigsRequest()
	req.Resources = []kmsg.DescribeConfigsRequestResource{{
		ResourceType: kmsg.ConfigResourceTypeBroker,
		ResourceName: name,
		ConfigNames:  keys,
	}}
	response, err := req.RequestWith(ctx, k.client)
	if err != nil {
		return nil, err
	}
	for _, result := range response.Resources {
		if result.ResourceType != kmsg.ConfigResourceTypeBroker || result.ResourceName != name {
			continue
		}
		if err := brokerResponseError(result.ErrorCode, result.ErrorMessage); err != nil {
			return nil, err
		}
		entries := make([]ConfigEntry, 0, len(result.Configs))
		for _, config := range result.Configs {
			entry := ConfigEntry{Name: config.Name}
			if config.Value != nil {
				entry.Value = *config.Value
			}
			entries = append(entries, entry)
		}
		return entries, nil
	}
	if name == "" {
		return nil, nil
	}
	return nil, fmt.Errorf("missing describe config response for broker %s", name)
}

func brokerResponseError(code int16, message *string) error {
	err := kerr.ErrorForCode(code)
	if err != nil && message != nil && *message != "" {
		return fmt.Errorf("%s: %w", *message, err)
	}
	return err
}
