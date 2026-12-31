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

var _ = Describe("Pause Sampling", Label("api:pause_sampling", "api:resume_sampling", "api:state"), func() {

	BeforeEach(func(ctx SpecContext) {
		By("waiting until Cruise Control is ready")
		waitForCruiseControl(ctx)
	})

	AfterEach(func(ctx SpecContext) {
		By("resuming metric sampling Cruise Control")
		req := api.ResumeSamplingRequestWithDefaults()
		req.Reason = "integration testing"
		send(ctx, cruisecontrol.ResumeSampling, req)
		waitForCruiseControl(ctx)
	})

	Describe("Pausing metric sampling in Cruise Control", func() {
		It("should return no error", func(ctx SpecContext) {
			By("sending a bootstrap request to Cruise Control")
			req := api.PauseSamplingRequestWithDefaults()
			req.Reason = "integration testing"
			send(ctx, cruisecontrol.PauseSampling, req)

			By("waiting until monitor state is changed to paused")
			Eventually(ctx, func() bool {
				req2 := api.StateRequestWithDefaults()
				req2.Substates = []types.Substate{
					types.SubstateMonitor,
				}

				resp2 := send(ctx, cruisecontrol.State, req2)
				state := resp2.Result.MonitorState.State
				log.V(0).Info("cruise control monitor state", "state", state)

				return state == types.MonitorStatePaused
			}, 300, 2).Should(BeTrue())
		})
	})
})
