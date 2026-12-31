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
	"time"

	"github.com/banzaicloud/go-cruise-control/pkg/api"
	"github.com/banzaicloud/go-cruise-control/pkg/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Bootstrap", Label("api:bootstrap", "api:state"), func() {

	BeforeEach(func(ctx SpecContext) {
		By("waiting until Cruise Control is ready")
		waitForCruiseControl(ctx)
	})

	Describe("Bootstrapping Cruise Control", func() {
		Context("with recent metrics data", func() {
			It("should return no error", func(ctx SpecContext) {
				By("sending a bootstrap request to Cruise Control")
				req := api.BootstrapRequestWithDefaults()
				// Cruise Control replays the range one sampling interval (15s) at a time, so keep it short. Keep the
				// collected metrics: without them, the next tests wait until the windows are full again.
				req.ClearMetrics = new(false)
				req.Start = time.Now().UTC().Add(-2 * time.Minute).UnixMilli()
				req.End = time.Now().UTC().UnixMilli()

				send(ctx, cruisecontrol.Bootstrap, req)
				By("waiting until monitor state is changed back to running")
				Eventually(ctx, func() bool {
					req2 := api.StateRequestWithDefaults()
					req2.Substates = []types.Substate{
						types.SubstateMonitor,
					}

					resp2 := send(ctx, cruisecontrol.State, req2)
					state := resp2.Result.MonitorState.State
					log.V(0).Info("cruise control monitor state", "state", state)

					return state == types.MonitorStateRunning
				}, 300, 2).Should(BeTrue())
			})
		})
	})
})
