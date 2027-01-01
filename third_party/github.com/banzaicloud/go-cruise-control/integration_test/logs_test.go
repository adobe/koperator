// Copyright 2027 Adobe. All rights reserved.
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

package integration_test

import (
	"os/exec"
	"time"

	. "github.com/onsi/ginkgo/v2"
)

// The suite removes the containers when it ends, so a failed spec prints what Cruise Control logged during it.
var _ = JustAfterEach(func(ctx SpecContext) {
	if !CurrentSpecReport().Failed() {
		return
	}
	since := CurrentSpecReport().StartTime.Format(time.RFC3339)
	out, err := exec.CommandContext(ctx, "docker", "logs", "--since", since, "cruisecontrol").CombinedOutput()
	GinkgoWriter.Printf("Cruise Control log of this spec (error: %v):\n%s\n", err, out)
})
