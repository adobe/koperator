/*
Copyright © 2026 Adobe. All rights reserved.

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

package api

import (
	"encoding/json"
	"testing"

	. "github.com/onsi/gomega"

	"github.com/banzaicloud/go-cruise-control/pkg/internal/encoder"
	"github.com/banzaicloud/go-cruise-control/pkg/types"
)

// Cruise Control defaults these parameters to true: false must reach it, and an unset one must not be sent.
func TestServerDefaultTrueParamsCanBeFalse(t *testing.T) {
	testCases := map[string]struct {
		unset, disabled any
		param           string
	}{
		"clearmetrics": {&BootstrapRequest{}, &BootstrapRequest{ClearMetrics: new(false)}, "clearmetrics"},
		"fast_mode":    {&RebalanceRequest{}, &RebalanceRequest{FastMode: new(false)}, "fast_mode"},
		"excluded removed brokers": {
			&RemoveBrokerRequest{}, &RemoveBrokerRequest{ExcludeRecentlyRemovedBrokers: new(false)},
			"exclude_recently_removed_brokers",
		},
		"added broker throttle": {
			&AddBrokerRequest{}, &AddBrokerRequest{ThrottleAddedBroker: new(false)}, "throttle_added_broker",
		},
		"removed broker throttle": {
			&RemoveBrokerRequest{}, &RemoveBrokerRequest{ThrottleRemovedBroker: new(false)}, "throttle_removed_broker",
		},
		"minimum ISR adjustment": {
			&AdminRequest{}, &AdminRequest{MinIsrBasedConcurrencyAdjustment: new(false)},
			"min_isr_based_concurrency_adjustment",
		},
		"external agent": {
			&StopProposalExecutionRequest{}, &StopProposalExecutionRequest{StopExternalAgent: new(false)},
			"stop_external_agent",
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)

			params, err := encoder.MarshalParams(tc.unset)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(params).NotTo(HaveKey(tc.param))

			params, err = encoder.MarshalParams(tc.disabled)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(params).To(HaveKeyWithValue(tc.param, []string{"false"}))
		})
	}
}

// Limits that the client sends override the configuration of Cruise Control: the defaults must send none.
func TestRequestDefaultsSendNoLimits(t *testing.T) {
	for name, req := range map[string]any{
		"add broker":          AddBrokerRequestWithDefaults(),
		"admin":               AdminRequestWithDefaults(),
		"demote broker":       DemoteBrokerRequestWithDefaults(),
		"fix offline":         FixOfflineReplicasRequestWithDefaults(),
		"rebalance":           RebalanceRequestWithDefaults(),
		"remove broker":       RemoveBrokerRequestWithDefaults(),
		"topic configuration": TopicConfigurationRequestWithDefaults(),
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)

			params, err := encoder.MarshalParams(req)
			g.Expect(err).NotTo(HaveOccurred())
			for param := range params {
				g.Expect(param).NotTo(Or(ContainSubstring("concurren"), ContainSubstring("movements"),
					ContainSubstring("check_interval")))
			}
		})
	}
}

// The names that Cruise Control knows: it rejects a request with another one.
func TestConcurrencyTypesAndStrategiesUseServerNames(t *testing.T) {
	g := NewWithT(t)

	params, err := encoder.MarshalParams(&AdminRequest{EnableConcurrencyAdjusterFor: []types.ConcurrencyType{
		types.ConcurrencyTypeLeadershipCluster, types.ConcurrencyTypeLeadershipBroker,
	}})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(params).To(HaveKeyWithValue("enable_concurrency_adjuster_for",
		[]string{"LEADERSHIP_CLUSTER", "LEADERSHIP_BROKER"}))

	var goal types.Goal
	g.Expect(goal.UnmarshalJSON([]byte(`"TopicLeaderReplicaDistributionGoal"`))).To(Succeed())
	g.Expect(goal).To(Equal(types.TopicLeaderReplicaDistributionGoal))

	for _, name := range []string{
		"PrioritizeOneAboveMinIsrWithOfflineReplicasStrategy", "BaseReplicaMovementStrategy",
	} {
		var strategy types.ReplicaMovementStrategy
		g.Expect(strategy.UnmarshalText([]byte(name))).To(Succeed())
		g.Expect(strategy.String()).To(Equal(name))
	}
}

// Cruise Control reads the resource as the name of its enum, and sends the requests under review as a list.
func TestResourceNamesAndReviewResult(t *testing.T) {
	g := NewWithT(t)

	params, err := encoder.MarshalParams(&KafkaPartitionLoadRequest{SortByResource: types.ResourceTypeNetworkIn})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(params).To(HaveKeyWithValue("resource", []string{"nw_in"}))

	var result types.ReviewResult
	g.Expect(json.Unmarshal([]byte(`{"RequestInfo":[{"Id":1},{"Id":2}],"version":1}`), &result)).To(Succeed())
	g.Expect(result.RequestInfo).To(HaveLen(2))
}
