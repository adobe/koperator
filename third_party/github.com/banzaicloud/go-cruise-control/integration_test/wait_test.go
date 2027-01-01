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

package integration_test

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/banzaicloud/go-cruise-control/integration_test/helpers"
	"github.com/banzaicloud/go-cruise-control/pkg/api"
	"github.com/banzaicloud/go-cruise-control/pkg/types"
)

const (
	pollInterval   = 2 * time.Second
	requestTimeout = 3 * time.Minute
	readyTimeout   = 10 * time.Minute
	taskTimeout    = 10 * time.Minute
	// Cruise Control uses the same metadata of Kafka for up to 10 seconds, METADATA_TTL in LoadMonitor.java.
	metadataTTL = 10 * time.Second
)

// send repeats a request until Cruise Control accepts it. Right after a change of the cluster, Cruise Control
// can refuse requests for a while, for example because it has no complete window of metrics yet.
func send[Q any, R interface{ Failed() bool }](ctx context.Context, call func(context.Context, Q) (R, error), req Q) R {
	GinkgoHelper()
	var resp R
	Eventually(ctx, func(g Gomega) {
		var err error
		resp, err = call(ctx, req)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(resp.Failed()).To(BeFalse())
	}).WithTimeout(requestTimeout).WithPolling(pollInterval).Should(Succeed())
	return resp
}

func waitForCruiseControl(ctx context.Context) {
	GinkgoHelper()
	Eventually(ctx, func(g Gomega) {
		ready, err := helpers.IsCruiseControlReady(ctx, cruisecontrol)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(ready).To(BeTrue())
	}).WithTimeout(readyTimeout).WithPolling(pollInterval).Should(Succeed())
}

// waitForTask waits until a task is done and Cruise Control sees its result. A request that it plans from older
// metadata can do nothing, and still be reported as completed.
func waitForTask(ctx context.Context, taskID string) {
	GinkgoHelper()
	Eventually(ctx, func(g Gomega) {
		finished, err := helpers.HasUserTaskFinished(ctx, cruisecontrol, taskID)
		if finished && err != nil {
			StopTrying("task " + taskID + " failed").Wrap(err).Now()
		}
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(finished).To(BeTrue())
	}).WithTimeout(taskTimeout).WithPolling(pollInterval).Should(Succeed())
	select {
	case <-time.After(metadataTTL):
	case <-ctx.Done():
	}
}

// topicPartitions returns the healthy partitions of a topic.
func topicPartitions(ctx context.Context, topic string) []types.PartitionState {
	GinkgoHelper()
	req := api.KafkaClusterStateRequestWithDefaults()
	req.Topic = topic
	req.Verbose = true
	return send(ctx, cruisecontrol.KafkaClusterState, req).Result.KafkaPartitionState.Other
}
