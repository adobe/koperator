// Copyright © 2021 Cisco Systems, Inc. and/or its affiliates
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

package util

import (
	"maps"
)

// Well-known label keys/values applied to Kafka resources.
const (
	appLabelKey        = "app"
	kafkaAppLabelValue = "kafka"
	kafkaCRLabelKey    = "kafka_cr"
)

// CloneMap returns a copy of original. The copy of a nil map is an empty map.
func CloneMap(original map[string]string) map[string]string {
	if original == nil {
		return map[string]string{}
	}
	return maps.Clone(original)
}

// MergeLabels merges two given labels
func MergeLabels(l ...map[string]string) map[string]string {
	res := make(map[string]string)

	for _, v := range l {
		maps.Copy(res, v)
	}
	return res
}

// LabelsForKafka returns the labels for selecting the resources
// belonging to the given kafka CR name.
func LabelsForKafka(name string) map[string]string {
	return map[string]string{appLabelKey: kafkaAppLabelValue, kafkaCRLabelKey: name}
}

func LabelsForBroker(name string) map[string]string {
	return map[string]string{"isBrokerNode": "true", appLabelKey: kafkaAppLabelValue, kafkaCRLabelKey: name}
}

func LabelsForController(name string) map[string]string {
	return map[string]string{"isControllerNode": "true", appLabelKey: kafkaAppLabelValue, kafkaCRLabelKey: name}
}
