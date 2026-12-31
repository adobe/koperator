/*
Copyright © 2021 Cisco and/or its affiliates. All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package types

const (
	ReplicaMovementStrategyUndefined ReplicaMovementStrategy = iota
	ReplicaMovementStrategyPrioritizeLarge
	ReplicaMovementStrategyPostponeURP
	ReplicaMovementStrategyPrioritizeMinIsrWithOffline
	ReplicaMovementStrategyPrioritizeSmall
	ReplicaMovementStrategyPrioritizeOneAboveMinIsrWithOffline
	ReplicaMovementStrategyBase
)

type ReplicaMovementStrategy int8

func (s ReplicaMovementStrategy) String() string {
	switch s {
	case ReplicaMovementStrategyPrioritizeLarge:
		return "PrioritizeLargeReplicaMovementStrategy"
	case ReplicaMovementStrategyPostponeURP:
		return "PostponeUrpReplicaMovementStrategy"
	case ReplicaMovementStrategyPrioritizeMinIsrWithOffline:
		return "PrioritizeMinIsrWithOfflineReplicasStrategy"
	case ReplicaMovementStrategyPrioritizeSmall:
		return "PrioritizeSmallReplicaMovementStrategy"
	case ReplicaMovementStrategyPrioritizeOneAboveMinIsrWithOffline:
		return "PrioritizeOneAboveMinIsrWithOfflineReplicasStrategy"
	case ReplicaMovementStrategyBase:
		return "BaseReplicaMovementStrategy"
	case ReplicaMovementStrategyUndefined:
		fallthrough
	default:
		return Undefined
	}
}

func (s *ReplicaMovementStrategy) MarshalJSON() ([]byte, error) {
	return []byte(addQuotes(s.String())), nil
}

func (s *ReplicaMovementStrategy) UnmarshalJSON(data []byte) error {
	switch removeQuotes(string(data)) {
	case ReplicaMovementStrategyPrioritizeLarge.String():
		*s = ReplicaMovementStrategyPrioritizeLarge
	case ReplicaMovementStrategyPostponeURP.String():
		*s = ReplicaMovementStrategyPostponeURP
	case ReplicaMovementStrategyPrioritizeMinIsrWithOffline.String():
		*s = ReplicaMovementStrategyPrioritizeMinIsrWithOffline
	case ReplicaMovementStrategyPrioritizeSmall.String():
		*s = ReplicaMovementStrategyPrioritizeSmall
	case ReplicaMovementStrategyPrioritizeOneAboveMinIsrWithOffline.String():
		*s = ReplicaMovementStrategyPrioritizeOneAboveMinIsrWithOffline
	case ReplicaMovementStrategyBase.String():
		*s = ReplicaMovementStrategyBase
	case ReplicaMovementStrategyUndefined.String():
		fallthrough
	default:
		*s = ReplicaMovementStrategyUndefined
	}
	return nil
}

func (s *ReplicaMovementStrategy) UnmarshalText(data []byte) error {
	return s.UnmarshalJSON(data)
}
