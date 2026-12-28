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

package kafka

import (
	stderrors "errors"
	"time"

	"emperror.dev/errors"

	banzaiv1beta1 "github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
)

// passResult collects why a pass over the brokers cannot finish, and decides which reason the reconcile returns.
type passResult struct {
	// rollGateErr is set when a rolling upgrade has to wait.
	rollGateErr error
	// brokerConfigErr holds the brokers whose dynamic config could not be set.
	brokerConfigErr error
	// deferredDeleteErr is set when the removal of a broker waits for Cruise Control.
	deferredDeleteErr error
	// diskRemovalPending is set while a disk that left the spec is still being emptied.
	diskRemovalPending bool
	// recoveryBackoff is the shortest wait before a failed pod is replaced, or 0.
	recoveryBackoff time.Duration
}

// recoveryOnly reports whether this pass only brings back missing and failed pods.
func (p *passResult) recoveryOnly() bool {
	return p.diskRemovalPending || p.deferredDeleteErr != nil
}

func (p *passResult) addBackoff(wait time.Duration) {
	if p.recoveryBackoff == 0 || wait < p.recoveryBackoff {
		p.recoveryBackoff = wait
	}
}

// stop returns why the reconcile ends right after the pass over the brokers, before the cluster-wide config, the
// version status and the cleanup of Services. It returns nil if the reconcile goes on.
func (p *passResult) stop(cluster *banzaiv1beta1.KafkaCluster) error {
	switch {
	case p.rollGateErr != nil:
		return p.rollGateErr
	case p.brokerConfigErr != nil:
		// Preserve broker readiness errors so the controller can retry at its startup interval.
		return errors.WrapIfWithDetails(p.brokerConfigErr, "setting dynamic configs for some brokers has failed",
			"component", componentName,
			"clusterName", cluster.Name,
			"clusterNamespace", cluster.Namespace)
	case p.deferredDeleteErr != nil:
		return p.deferredDeleteErr
	case p.diskRemovalPending:
		err := errorfactory.New(errorfactory.CruiseControlTaskRunning{}, errors.New("Disk removal pending"), "Disk removal pending")
		if p.recoveryBackoff > 0 {
			return stderrors.Join(err, p.backoffError("waiting for failed broker pod recovery backoff"))
		}
		return err
	}
	return nil
}

// end returns how a reconcile that ran to its end finishes. unfinishedRemoval says that some data was not deleted, or
// that Kafka did not forget a removed broker.
func (p *passResult) end(unfinishedRemoval bool) error {
	switch {
	case unfinishedRemoval:
		p.addBackoff(retainedDataRequeue)
		return p.backoffError("waiting until the removal of brokers or disks can be finished")
	case p.recoveryBackoff > 0:
		return p.backoffError("waiting for failed broker pod recovery backoff")
	}
	return nil
}

// backoffError asks for a requeue after the backoff. An unfinished removal uses the type too, only for its requeue
// delay.
func (p *passResult) backoffError(reason string) error {
	return errorfactory.BrokerRecoveryBackoff{Err: errors.New(reason), RequeueAfter: p.recoveryBackoff}
}
