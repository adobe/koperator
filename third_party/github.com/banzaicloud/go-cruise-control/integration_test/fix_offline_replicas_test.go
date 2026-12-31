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

package integration_test

import (
	"fmt"

	"github.com/banzaicloud/go-cruise-control/pkg/api"
	"github.com/banzaicloud/go-cruise-control/pkg/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Fix Offline Replicas",
	Label("api:fix_offline_replicas", "api:rebalance", "api:user_tasks", "api:kafka_cluster_state",
		"api:kafka_cluster_load", "api:state"),
	Ordered,
	func() {

		var (
			brokerID   int32 = 2
			brokerName       = fmt.Sprintf("kafka-%d", brokerID)
		)

		BeforeEach(func(ctx SpecContext) {
			By("waiting until Cruise Control is ready")
			waitForCruiseControl(ctx)

			By("taking the broker offline")
			err := testEnv.StopService(ctx, brokerName)
			Expect(err).NotTo(HaveOccurred())

			By("waiting until Cruise Control detects the offline broker")
			req2 := api.KafkaClusterLoadRequestWithDefaults()
			Eventually(ctx, func() bool {
				resp := send(ctx, cruisecontrol.KafkaClusterLoad, req2)
				var offlineBrokerStats *types.BrokerLoadStats
				for _, broker := range resp.Result.Brokers {
					if broker.Broker == brokerID {
						offlineBrokerStats = &broker
					}
				}
				if offlineBrokerStats == nil || offlineBrokerStats.BrokerState == types.BrokerStateDead {
					return true
				}
				return false
			}, 300, 2).Should(BeTrue())
		})

		AfterAll(func(ctx SpecContext) {
			By("taking the broker online")
			err := testEnv.StartService(ctx, brokerName)
			Expect(err).NotTo(HaveOccurred())

			By("waiting until Cruise Control detects that the broker is online")
			req := api.KafkaClusterLoadRequestWithDefaults()
			Eventually(ctx, func() bool {
				resp := send(ctx, cruisecontrol.KafkaClusterLoad, req)
				var offlineBroker *types.BrokerLoadStats
				for _, broker := range resp.Result.Brokers {
					if broker.Broker == brokerID {
						offlineBroker = &broker
					}
				}
				if offlineBroker != nil &&
					(offlineBroker.BrokerState == types.BrokerStateNew ||
						offlineBroker.BrokerState == types.BrokerStateAlive) {
					return true
				}
				return false
			}, 300, 2).Should(BeTrue())

			By("rebalancing the Kafka cluster")
			req2 := api.RebalanceRequestWithDefaults()
			req2.DryRun = false
			resp2 := send(ctx, cruisecontrol.Rebalance, req2)
			waitForTask(ctx, resp2.TaskID)
		})

		Describe("Fixing offline replicas in Kafka cluster", func() {
			Context("when one of the brokers are down", func() {
				It("should return no error", func(ctx SpecContext) {
					By("waiting until the cluster has offline replicas")
					req := api.KafkaClusterStateRequestWithDefaults()
					Eventually(ctx, func() int {
						resp := send(ctx, cruisecontrol.KafkaClusterState, req)
						return len(resp.Result.KafkaPartitionState.WithOfflineReplicas)
					}, taskTimeout, pollInterval).Should(BeNumerically(">", 0))

					By("sending fixing offline replicas request to Cruise Control")
					req2 := api.FixOfflineReplicasRequestWithDefaults()
					req2.Reason = "integration testing"
					req2.DryRun = false
					resp2 := send(ctx, cruisecontrol.FixOfflineReplicas, req2)
					waitForTask(ctx, resp2.TaskID)

					By("waiting until Cruise Control fixes all the offline replicas")
					Eventually(ctx, func() bool {
						resp := send(ctx, cruisecontrol.KafkaClusterState, req)
						state := resp.Result.KafkaPartitionState
						if len(state.Offline) > 0 || len(state.WithOfflineReplicas) > 0 {
							log.V(0).Info("Kafka cluster state",
								"offline partitions", len(state.Offline),
								"partitions with offline replicas", len(state.WithOfflineReplicas))
							return false
						}
						return true
					}, 300, 2).Should(BeTrue())
				})
			})
		})
	})
