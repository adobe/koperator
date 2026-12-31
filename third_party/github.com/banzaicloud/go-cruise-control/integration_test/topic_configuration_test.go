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
	"context"

	"github.com/banzaicloud/go-cruise-control/pkg/api"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Topic Configuration", Label("api:topic_configuration", "api:user_tasks", "api:state"),
	Ordered,
	func() {

		BeforeEach(func(ctx SpecContext) {
			By("waiting until Cruise Control is ready")
			waitForCruiseControl(ctx)
		})

		// hasReplicationFactor asserts that all partitions of the airports topic are healthy and have that many replicas.
		hasReplicationFactor := func(ctx context.Context, g Gomega, factor int32) {
			GinkgoHelper()
			req := api.KafkaClusterStateRequestWithDefaults()
			req.Topic = AirPortsTopicName
			req.Verbose = true
			state := send(ctx, cruisecontrol.KafkaClusterState, req).Result.KafkaPartitionState

			g.Expect(state.Offline).To(BeEmpty())
			g.Expect(state.WithOfflineReplicas).To(BeEmpty())
			g.Expect(state.UnderReplicatedPartitions).To(BeEmpty())
			g.Expect(state.UnderMinISR).To(BeEmpty())
			g.Expect(state.Other).NotTo(BeEmpty())
			for _, partition := range state.Other {
				g.Expect(partition.Replicas).To(HaveLen(int(factor)))
			}
		}

		// setReplicationFactor changes the airports topic and waits until Kafka shows the change.
		setReplicationFactor := func(ctx context.Context, factor int32) {
			GinkgoHelper()
			By("sending topic configuration request to Cruise Control")
			req := api.TopicConfigurationRequestWithDefaults()
			req.Topic = AirPortsTopicName
			req.ReplicationFactor = factor
			req.DryRun = false

			resp := send(ctx, cruisecontrol.TopicConfiguration, req)

			By("waiting until the topic configuration task finished")
			waitForTask(ctx, resp.TaskID)

			By("checking the replication factor of the topic")
			Eventually(ctx, func(g Gomega) {
				hasReplicationFactor(ctx, g, factor)
			}).WithTimeout(taskTimeout).WithPolling(pollInterval).Should(Succeed())

			By("waiting until Cruise Control is ready")
			waitForCruiseControl(ctx)
		}

		AfterAll(func(ctx SpecContext) {
			// Cruise Control rejects a change to the factor that the topic has, for example if the spec failed early.
			changed := InterceptGomegaFailure(func() {
				hasReplicationFactor(ctx, Default, AirportsTopicOldReplicationFactor)
			})
			if changed != nil {
				setReplicationFactor(ctx, AirportsTopicOldReplicationFactor)
			}
		})

		Describe("Updating topic configuration in Kafka cluster", func() {
			Context("by increasing it's replication factor", func() {
				It("should return no error", func(ctx SpecContext) {
					setReplicationFactor(ctx, AirportsTopicNewReplicationFactor)
				})
			})
		})
	})
