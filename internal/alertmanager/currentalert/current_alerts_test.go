// Copyright 2026 Adobe. All rights reserved.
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

package currentalert

import (
	"sync"
	"testing"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
)

// Each alert request has its own goroutine. A map that one of them reads while another one writes ends the operator,
// and nothing can recover from that.
func TestAlertsAreSafeForConcurrentRequests(t *testing.T) {
	const alerts = 1000
	stored := &currentAlerts{alerts: map[model.Fingerprint]*currentAlertStruct{}}
	add := func(fingerprint int) {
		stored.AddAlert(AlertState{
			FingerPrint: model.Fingerprint(fingerprint), Labels: model.LabelSet{"rollingupgrade": "true"},
		})
	}
	for i := range alerts {
		add(i)
	}

	var otherRequest sync.WaitGroup
	done := make(chan struct{})
	otherRequest.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
				add(alerts)
				_ = stored.DeleteAlert(alerts)
			}
		}
	})
	for range 500 {
		for _, alert := range stored.ListAlerts() {
			require.False(t, alert.Processed)
		}
		require.GreaterOrEqual(t, stored.GetRollingUpgradeAlertCount(), alerts)
	}
	close(done)
	otherRequest.Wait()
}
