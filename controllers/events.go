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

package controllers

import (
	"slices"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

// Events are only for what needs a person. Each reason has one fixed message, so that Kubernetes counts a
// repeated event instead of adding one.
const (
	eventEmptyBrokerList        = "EmptyBrokerList"
	eventEmptyBrokerListMessage = "spec.brokers is empty, so the cluster is not reconciled: add the brokers back, " +
		"or delete the KafkaCluster to remove it"

	eventDataRetained        = "DataRetained"
	eventDataRetainedMessage = "a broker or disk was not deleted because it could not be proven empty, see status.retainedData"

	eventOperationStuck        = "CruiseControlOperationFailing"
	eventOperationStuckMessage = "a CruiseControlOperation is paused or keeps failing, see status.cruiseControlRetryState"

	eventNodeAccessForbidden        = "NodeAccessForbidden"
	eventNodeAccessForbiddenMessage = "the operator is not allowed to read Nodes, see the operator log"

	eventBrokerShutdownExpired        = "BrokerShutdownWaitExpired"
	eventBrokerShutdownExpiredMessage = "a broker pod did not exit in time, so the deletion of the cluster goes on without " +
		"it: check the pod and its node, see the operator log"

	eventJVMOptionIgnored        = "JVMOptionIgnored"
	eventJVMOptionIgnoredMessage = "-Dsun.net.inetaddr.ttl in the JVM options is ignored, because the operator always sets " +
		"it to 5 seconds: remove it from kafkaJvmPerfOpts or KAFKA_JVM_PERFORMANCE_OPTS"
)

// problemEvents emits a warning event when a problem of a cluster starts, not on every pass. A nil recorder emits
// nothing.
type problemEvents struct {
	current sync.Map // key: UID of the cluster and reason, value: what the problem is about
}

// set reports whether the problem started.
func (e *problemEvents) set(recorder record.EventRecorder, cluster *v1beta1.KafkaCluster, reason, message, subject string) bool {
	key := string(cluster.UID) + "/" + reason
	if subject == "" {
		e.current.Delete(key)
		return false
	}
	previous, found := e.current.Swap(key, subject)
	started := !found || previous != subject
	if started && recorder != nil {
		recorder.Event(cluster, corev1.EventTypeWarning, reason, message)
	}
	return started
}

// keptMoreData reports whether a broker or disk is in now that was not in before.
func keptMoreData(before, now []v1beta1.RetainedData) bool {
	return slices.ContainsFunc(now, func(data v1beta1.RetainedData) bool {
		return !slices.ContainsFunc(before, func(old v1beta1.RetainedData) bool {
			return old.BrokerID == data.BrokerID && old.MountPath == data.MountPath
		})
	})
}
