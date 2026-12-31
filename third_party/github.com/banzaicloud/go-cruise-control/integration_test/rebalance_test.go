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
	"strconv"

	"github.com/banzaicloud/go-cruise-control/pkg/api"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Rebalance",
	Label("api:demote_broker", "api:user_tasks", "api:rebalance", "api:state"), func() {

		var (
			brokerID int32 = 2
		)

		BeforeEach(func(ctx SpecContext) {
			By("waiting until Cruise Control is ready")
			waitForCruiseControl(ctx)
		})

		Describe("Re-balancing Kafka cluster", func() {
			Context("after a broker got demoted", func() {
				It("should return no error", func(ctx SpecContext) {
					By("demoting broker")
					req := api.DemoteBrokerRequestWithDefaults()
					req.BrokerIDs = []int32{brokerID}
					req.Reason = "integration testing"
					req.DryRun = false

					resp := send(ctx, cruisecontrol.DemoteBroker, req)

					By("waiting until executing demote request finished")
					waitForTask(ctx, resp.TaskID)

					By("checking that the broker has no leader partitions")
					Eventually(ctx, func() int32 {
						req2 := api.KafkaClusterStateRequestWithDefaults()
						req2.Reason = "integration testing"

						resp3 := send(ctx, cruisecontrol.KafkaClusterState, req2)

						// A broker with a count of zero is not in the count maps, so check that the broker is known.
						Expect(resp3.Result.KafkaBrokerState.IsController).To(HaveKey(strconv.Itoa(int(brokerID))))
						leaders := resp3.Result.KafkaBrokerState.LeaderCountByBrokerID[strconv.Itoa(int(brokerID))]
						log.V(0).Info("leader partitions on broker",
							"broker_id", brokerID, "leaders", leaders)

						return leaders
					}, 300, 2).Should(BeNumerically("==", 0))

					By("re-balancing cluster after broker got demoted")
					req3 := api.RebalanceRequestWithDefaults()
					req3.DryRun = false
					req3.ExcludeRecentlyDemotedBrokers = false
					resp4 := send(ctx, cruisecontrol.Rebalance, req3)

					By("waiting until re-balancing Kafka cluster finished")
					waitForTask(ctx, resp4.TaskID)
				})
			})
		})
	})
