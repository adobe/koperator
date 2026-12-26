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
	"context"
	"slices"
	"strconv"
	"time"

	"emperror.dev/errors"
	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ccTypes "github.com/banzaicloud/go-cruise-control/pkg/types"

	apiutil "github.com/banzaicloud/koperator/api/util"
	banzaiv1alpha1 "github.com/banzaicloud/koperator/api/v1alpha1"
	banzaiv1beta1 "github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/scale"
)

const forgetRemovedBrokersRetry = time.Minute

// forgetRemovedBrokers makes Cruise Control forget that it removed brokers that are in the spec again. It marks a
// broker as "recently removed" when a drain starts, keeps the mark when the drain is stopped, and does not move
// replicas to a marked broker during self-healing. The list is read from Cruise Control, so nothing has to be
// recorded here. It reports whether to try again later.
func (r *CruiseControlTaskReconciler) forgetRemovedBrokers(ctx context.Context, kafkaCluster *banzaiv1beta1.KafkaCluster) (bool, error) {
	scaler, err := r.ScaleFactory(ctx, kafkaCluster)
	if err != nil {
		return true, errors.WrapIf(err, "failed to create Cruise Control Scaler instance")
	}
	status, err := scaler.Status(ctx)
	if err != nil {
		return true, errors.WrapIf(err, "could not get the state of Cruise Control")
	}
	if status.State == nil {
		// Cruise Control answered with a task that is still running.
		return status.TaskResult != nil, nil
	}

	var returned []string
	downscaling := false
	for _, broker := range kafkaCluster.Spec.Brokers {
		if !slices.Contains(status.State.ExecutorState.RecentlyRemovedBrokers, broker.Id) {
			continue
		}
		brokerID := strconv.Itoa(int(broker.Id))
		if kafkaCluster.Status.BrokersState[brokerID].GracefulActionState.CruiseControlState.IsDownscale() {
			downscaling = true
			continue
		}
		returned = append(returned, brokerID)
	}
	if len(returned) == 0 {
		return downscaling, nil
	}
	// Only after the drain has stopped.
	if status.State.ExecutorState.State != ccTypes.ExecutorStateTypeNoTaskInProgress {
		return true, nil
	}

	operations := &banzaiv1alpha1.CruiseControlOperationList{}
	if err := r.DirectClient.List(ctx, operations, client.InNamespace(kafkaCluster.Namespace),
		client.MatchingLabels(apiutil.LabelsForKafka(kafkaCluster.Name))); err != nil {
		return true, errors.WrapIf(err, "could not list CruiseControlOperations")
	}
	// Every operation with the labels of the cluster counts, also one of a user: forgetting a removal too late does
	// no harm.
	total := len(returned)
	for i := range operations.Items {
		operation := &operations.Items[i]
		if operation.CurrentTaskOperation() != banzaiv1alpha1.OperationRemoveBroker || operation.IsFinished() {
			continue
		}
		targeted := scale.SplitTargets(operation.CurrentTaskParameters()[scale.ParamBrokerID])
		returned = slices.DeleteFunc(returned, func(brokerID string) bool { return slices.Contains(targeted, brokerID) })
	}
	waiting := downscaling || len(returned) < total
	if len(returned) == 0 {
		return waiting, nil
	}

	if err := scaler.DropRecentlyRemovedBrokers(ctx, returned...); err != nil {
		return true, errors.WrapIf(err, "could not drop recently removed brokers")
	}
	logr.FromContextOrDiscard(ctx).Info("Cruise Control forgot the removal of brokers that are back in the spec", "brokers", returned)
	return waiting, nil
}
