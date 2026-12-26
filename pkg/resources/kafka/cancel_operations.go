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
	"context"
	"maps"
	"slices"
	"strconv"

	"emperror.dev/errors"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"

	"github.com/banzaicloud/koperator/api/v1alpha1"
	banzaiv1beta1 "github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/k8sutil"
	"github.com/banzaicloud/koperator/pkg/scale"
	"github.com/banzaicloud/koperator/pkg/util"
)

// isBeingAdded reports whether an add_broker operation was created for the broker and has not finished.
func isBeingAdded(state banzaiv1beta1.CruiseControlState) bool {
	return slices.Contains([]banzaiv1beta1.CruiseControlState{
		banzaiv1beta1.GracefulUpscaleScheduled, banzaiv1beta1.GracefulUpscaleRunning,
		banzaiv1beta1.GracefulUpscaleCompletedWithError, banzaiv1beta1.GracefulUpscalePaused,
	}, state)
}

// cancelAdditionOfRemovedBrokers cancels the add_broker operations of brokers that left the spec, so that they are
// drained instead of being filled first. Brokers that shared such an operation and stay get a new one. removed maps
// the brokers that left the spec to their pod, or nil.
//
// The states are written before the operations are deleted. The operations are found from their list, so that a
// failed delete is repeated. If Cruise Control cannot be asked, nothing changes, and the returned brokers must not
// be removed yet: that could delete an operation that they share.
func (r *Reconciler) cancelAdditionOfRemovedBrokers(ctx context.Context, removed map[string]*corev1.Pod,
	log logr.Logger) (map[string]bool, error) {
	var ids, adding []string
	for brokerID := range removed {
		ids = append(ids, brokerID)
		if isBeingAdded(r.KafkaCluster.Status.BrokersState[brokerID].GracefulActionState.CruiseControlState) {
			adding = append(adding, brokerID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	slices.Sort(ids)
	slices.Sort(adding)
	operations, err := r.unfinishedOperations(ctx, v1alpha1.OperationAddBroker, scale.ParamBrokerID, ids)
	if err != nil || (len(adding) == 0 && len(operations) == 0) {
		return nil, err
	}

	available, err := r.availableBrokersFromCruiseControl(ctx, log)
	if err != nil {
		waiting := map[string]bool{}
		for _, brokerID := range adding {
			waiting[brokerID] = true
		}
		for _, operation := range operations {
			for _, brokerID := range targetsOf(operation, scale.ParamBrokerID) {
				waiting[brokerID] = true
			}
		}
		return waiting, err
	}

	var drain, refill []string
	for _, brokerID := range adding {
		pod := removed[brokerID]
		if slices.Contains(available, brokerID) ||
			(pod != nil && (pod.DeletionTimestamp != nil || r.isRecoverableFailedBrokerPod(pod))) {
			drain = append(drain, brokerID)
		} else {
			// Unknown to Cruise Control: handled like a broker that waits for its add, which is removed once Kafka
			// confirms that it holds no data.
			refill = append(refill, brokerID)
		}
	}
	for _, broker := range r.KafkaCluster.Spec.Brokers {
		brokerID := strconv.Itoa(int(broker.Id))
		if refersTo(r.KafkaCluster.Status.BrokersState[brokerID].GracefulActionState.CruiseControlOperationReference, operations) {
			refill = append(refill, brokerID)
		}
	}

	for state, brokerIDs := range map[banzaiv1beta1.CruiseControlState][]string{
		banzaiv1beta1.GracefulDownscaleRequired: drain,
		banzaiv1beta1.GracefulUpscaleRequired:   refill,
	} {
		if len(brokerIDs) == 0 {
			continue
		}
		log.Info("cancelling the addition of brokers that left the spec", "brokers", brokerIDs, "state", state)
		if err := k8sutil.UpdateBrokerStatus(r.Client, brokerIDs, r.KafkaCluster,
			k8sutil.SetGracefulActionState(banzaiv1beta1.GracefulActionState{CruiseControlState: state}), log); err != nil {
			return nil, errors.WrapIfWithDetails(err, "could not update status for brokers", "ids", brokerIDs)
		}
	}
	for _, operation := range operations {
		if err := r.deleteUnfinished(ctx, operation); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// refersTo reports whether the reference names one of the operations.
func refersTo(ref *corev1.LocalObjectReference, operations []*v1alpha1.CruiseControlOperation) bool {
	return ref != nil && slices.ContainsFunc(operations, func(o *v1alpha1.CruiseControlOperation) bool { return o.Name == ref.Name })
}

// cancelDiskOperationsOfRemovedBrokers cancels the disk rebalances and disk removals that name a broker which is
// not in the spec: Cruise Control cannot finish them once the broker is gone. The volumes of the brokers that stay
// ask for a new one. Only operations that the operator created are cancelled. The names in the operation decide, so
// that this also works after the removed broker has left the status.
//
// As for an add, the states are written before the operations are deleted, so that a failed delete is repeated.
func (r *Reconciler) cancelDiskOperationsOfRemovedBrokers(ctx context.Context, log logr.Logger) error {
	inSpec := util.SpecBrokerIDs(r.KafkaCluster.Spec.Brokers)
	// The parameter holds broker IDs for a rebalance, and disk targets for a disk removal.
	removed := func(target string) bool {
		brokerID, _, _ := scale.CutDiskTarget(target)
		return brokerID != "" && !inSpec[brokerID]
	}

	for _, disk := range []struct {
		operation v1alpha1.CruiseControlTaskOperation
		parameter string
		required  banzaiv1beta1.CruiseControlVolumeState
	}{
		{v1alpha1.OperationRebalance, scale.ParamDestbrokerIDs, banzaiv1beta1.GracefulDiskRebalanceRequired},
		{v1alpha1.OperationRemoveDisks, scale.ParamBrokerIDAndLogDirs, banzaiv1beta1.GracefulDiskRemovalRequired},
	} {
		operations, err := r.unfinishedOperationsWhere(ctx, disk.operation, disk.parameter, removed)
		if err != nil {
			return err
		}
		if len(operations) == 0 {
			continue
		}
		volumes := map[string]map[string]banzaiv1beta1.VolumeState{}
		for brokerID := range inSpec {
			for mountPath, state := range r.KafkaCluster.Status.BrokersState[brokerID].GracefulActionState.VolumeStates {
				if !refersTo(state.CruiseControlOperationReference, operations) {
					continue
				}
				if volumes[brokerID] == nil {
					volumes[brokerID] = map[string]banzaiv1beta1.VolumeState{}
				}
				volumes[brokerID][mountPath] = banzaiv1beta1.VolumeState{CruiseControlVolumeState: disk.required}
			}
		}
		brokerIDs := slices.Sorted(maps.Keys(volumes))
		log.Info("cancelling disk operations that name a removed broker", "operation", disk.operation,
			"brokersThatGetANewOne", brokerIDs)
		if len(brokerIDs) > 0 {
			if err := k8sutil.UpdateBrokerStatus(r.Client, brokerIDs, r.KafkaCluster, k8sutil.SetVolumeStates(volumes), log); err != nil {
				return errors.WrapIfWithDetails(err, "could not update status for brokers", "ids", brokerIDs)
			}
		}
		for _, operation := range operations {
			if err := r.deleteUnfinished(ctx, operation); err != nil {
				return err
			}
		}
	}
	return nil
}
