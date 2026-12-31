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
	"github.com/banzaicloud/go-cruise-control/pkg/api"
	"github.com/banzaicloud/go-cruise-control/pkg/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Remove Disks",
	Label("api:remove_disks", "api:user_tasks", "api:kafka_cluster_load", "api:state"),
	Serial,
	func() {
		const (
			brokerID = 0
			logDir   = "/var/lib/kafka/data0"
		)

		BeforeEach(func(ctx SpecContext) {
			By("waiting until Cruise Control is ready")
			waitForCruiseControl(ctx)
		})

		AfterEach(func(ctx SpecContext) {
			By("moving replicas back to the removed disk")
			req := api.RebalanceRequestWithDefaults()
			req.DryRun = false
			req.RebalanceDisk = true
			resp := send(ctx, cruisecontrol.Rebalance, req)
			waitForTask(ctx, resp.TaskID)
		})

		Describe("Removing a disk in Kafka cluster", func() {
			It("should return no error", func(ctx SpecContext) {
				By("sending a remove request to Cruise Control")
				req := &api.RemoveDisksRequest{}

				req.BrokerIDAndLogDirs = map[int32][]string{
					brokerID: {logDir},
				}
				req.Reason = "integration testing"

				resp := send(ctx, cruisecontrol.RemoveDisks, req)

				By("waiting until the remove task finished")
				waitForTask(ctx, resp.TaskID)

				By("checking that the disk has been drained")
				// The load can be older than the move, so poll.
				Eventually(ctx, func(g Gomega) {
					req2 := api.KafkaClusterLoadRequestWithDefaults()
					req2.PopulateDiskInfo = true
					req2.Reason = "integration testing"

					resp2 := send(ctx, cruisecontrol.KafkaClusterLoad, req2)

					g.Expect(resp2.Result.Brokers).ToNot(BeEmpty())

					var affectedBroker types.BrokerLoadStats
					var brokerFound bool
					for _, broker := range resp2.Result.Brokers {
						if broker.Broker == brokerID {
							affectedBroker = broker
							brokerFound = true
							break
						}
					}

					g.Expect(brokerFound).To(BeTrue())

					affectedDiskState, found := affectedBroker.DiskState[logDir]
					g.Expect(found).To(BeTrue())

					replicas := affectedDiskState.NumReplicas
					log.V(0).Info("partition replicas on broker disk", "broker_id", brokerID, "logDir", logDir, "replicas", replicas)
					g.Expect(replicas).To(BeNumerically("==", 0))
				}).WithTimeout(taskTimeout).WithPolling(pollInterval).Should(Succeed())
			})
		})
	})
