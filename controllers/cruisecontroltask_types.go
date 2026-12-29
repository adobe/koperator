// Copyright © 2022 Cisco Systems, Inc. and/or its affiliates
// Copyright 2025 Adobe. All rights reserved.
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
	corev1 "k8s.io/api/core/v1"

	koperatorv1alpha1 "github.com/banzaicloud/koperator/api/v1alpha1"
	koperatorv1beta1 "github.com/banzaicloud/koperator/api/v1beta1"
)

// CruiseControlTask defines a task to be performed via Cruise Control.
type CruiseControlTask struct {
	BrokerID                        string
	BrokerState                     koperatorv1beta1.CruiseControlState
	Volume                          string
	VolumeState                     koperatorv1beta1.CruiseControlVolumeState
	Operation                       koperatorv1alpha1.CruiseControlTaskOperation
	CruiseControlOperationReference *corev1.LocalObjectReference
}

// IsRequired returns true if the task needs to be executed.
func (t *CruiseControlTask) IsRequired() bool {
	// nolint:exhaustive // Note: Not all CC operations have to be checked.
	switch t.Operation {
	case koperatorv1alpha1.OperationAddBroker, koperatorv1alpha1.OperationRemoveBroker:
		return t.BrokerState.IsRequiredState()
	case koperatorv1alpha1.OperationRebalance, koperatorv1alpha1.OperationRemoveDisks:
		return t.VolumeState.IsRequiredState()
	}
	return false
}

// Apply takes a koperatorv1beta1.KafkaCluster instance and updates its Status field to reflect the state of the task.
func (t *CruiseControlTask) Apply(instance *koperatorv1beta1.KafkaCluster) {
	// nolint:exhaustive // Note: Not all CC operations require updates to the KafkaCluster status.
	switch t.Operation {
	case koperatorv1alpha1.OperationAddBroker, koperatorv1alpha1.OperationRemoveBroker:
		if state, ok := instance.Status.BrokersState[t.BrokerID]; ok {
			state.GracefulActionState.CruiseControlState = t.BrokerState
			state.GracefulActionState.CruiseControlOperationReference = t.CruiseControlOperationReference
			instance.Status.BrokersState[t.BrokerID] = state
		}
	case koperatorv1alpha1.OperationRebalance, koperatorv1alpha1.OperationRemoveDisks:
		if state, ok := instance.Status.BrokersState[t.BrokerID]; ok {
			if volState, ok := state.GracefulActionState.VolumeStates[t.Volume]; ok {
				volState.CruiseControlVolumeState = t.VolumeState
				volState.CruiseControlOperationReference = t.CruiseControlOperationReference
				instance.Status.BrokersState[t.BrokerID].GracefulActionState.VolumeStates[t.Volume] = volState
			}
		}
	}
}

func (t *CruiseControlTask) SetCruiseControlOperationRef(ref corev1.LocalObjectReference) {
	t.CruiseControlOperationReference = &ref
}

func (t *CruiseControlTask) SetStateScheduled() {
	t.setState(taskScheduled)
}

// taskOutcome is what a CruiseControlOperation tells about its task.
type taskOutcome int

const (
	taskMissing taskOutcome = iota
	taskScheduled
	taskRunning
	taskSucceeded
	taskPaused
	taskFailed
)

// brokerStates and volumeStates give the state to record for each outcome of an operation.
var (
	brokerStates = map[koperatorv1alpha1.CruiseControlTaskOperation]map[taskOutcome]koperatorv1beta1.CruiseControlState{
		koperatorv1alpha1.OperationAddBroker: {
			taskMissing:   koperatorv1beta1.GracefulUpscaleSucceeded,
			taskScheduled: koperatorv1beta1.GracefulUpscaleScheduled,
			taskRunning:   koperatorv1beta1.GracefulUpscaleRunning,
			taskSucceeded: koperatorv1beta1.GracefulUpscaleSucceeded,
			taskPaused:    koperatorv1beta1.GracefulUpscalePaused,
			taskFailed:    koperatorv1beta1.GracefulUpscaleCompletedWithError,
		},
		koperatorv1alpha1.OperationRemoveBroker: {
			// A missing operation does not tell that the broker is empty, so drain it again.
			taskMissing:   koperatorv1beta1.GracefulDownscaleRequired,
			taskScheduled: koperatorv1beta1.GracefulDownscaleScheduled,
			taskRunning:   koperatorv1beta1.GracefulDownscaleRunning,
			taskSucceeded: koperatorv1beta1.GracefulDownscaleSucceeded,
			taskPaused:    koperatorv1beta1.GracefulDownscalePaused,
			taskFailed:    koperatorv1beta1.GracefulDownscaleCompletedWithError,
		},
	}
	volumeStates = map[koperatorv1alpha1.CruiseControlTaskOperation]map[taskOutcome]koperatorv1beta1.CruiseControlVolumeState{
		koperatorv1alpha1.OperationRemoveDisks: {
			// A missing operation does not tell that the disk is empty, so remove it again.
			taskMissing:   koperatorv1beta1.GracefulDiskRemovalRequired,
			taskScheduled: koperatorv1beta1.GracefulDiskRemovalScheduled,
			taskRunning:   koperatorv1beta1.GracefulDiskRemovalRunning,
			taskSucceeded: koperatorv1beta1.GracefulDiskRemovalSucceeded,
			taskPaused:    koperatorv1beta1.GracefulDiskRemovalPaused,
			taskFailed:    koperatorv1beta1.GracefulDiskRemovalCompletedWithError,
		},
		koperatorv1alpha1.OperationRebalance: {
			taskMissing:   koperatorv1beta1.GracefulDiskRebalanceSucceeded,
			taskScheduled: koperatorv1beta1.GracefulDiskRebalanceScheduled,
			taskRunning:   koperatorv1beta1.GracefulDiskRebalanceRunning,
			taskSucceeded: koperatorv1beta1.GracefulDiskRebalanceSucceeded,
			taskPaused:    koperatorv1beta1.GracefulDiskRebalancePaused,
			taskFailed:    koperatorv1beta1.GracefulDiskRebalanceCompletedWithError,
		},
	}
)

// setState records the outcome. It changes nothing for operations that are not in the status of the KafkaCluster.
func (t *CruiseControlTask) setState(outcome taskOutcome) {
	if states, ok := brokerStates[t.Operation]; ok {
		t.BrokerState = states[outcome]
	}
	if states, ok := volumeStates[t.Operation]; ok {
		t.VolumeState = states[outcome]
	}
}

// FromResult updates the state of the task from the given operation, which is nil if it does not exist anymore.
func (t *CruiseControlTask) FromResult(operation *koperatorv1alpha1.CruiseControlOperation) {
	if operation == nil {
		t.setState(taskMissing)
		if t.IsRequired() {
			t.CruiseControlOperationReference = nil
		}
		return
	}

	switch operation.CurrentTaskState() {
	case "":
		t.setState(taskScheduled)
	case koperatorv1beta1.CruiseControlTaskActive, koperatorv1beta1.CruiseControlTaskInExecution:
		t.setState(taskRunning)
	case koperatorv1beta1.CruiseControlTaskCompleted:
		t.setState(taskSucceeded)
	case koperatorv1beta1.CruiseControlTaskCompletedWithError:
		switch {
		case operation.IsErrorPolicyIgnore():
			t.setState(taskSucceeded)
		case operation.IsPaused():
			t.setState(taskPaused)
		default:
			t.setState(taskFailed)
		}
	}
}

// CruiseControlTasksAndStates is a container for CruiseControlTask objects.
type CruiseControlTasksAndStates struct {
	tasks     []*CruiseControlTask
	tasksByOp map[koperatorv1alpha1.CruiseControlTaskOperation][]*CruiseControlTask
}

// Add registers the provided CruiseControlTask instance.
func (s *CruiseControlTasksAndStates) Add(t *CruiseControlTask) {
	s.tasks = append(s.tasks, t)
	s.tasksByOp[t.Operation] = append(s.tasksByOp[t.Operation], t)
}

// IsEmpty returns true if CruiseControlTasksAndStates has no CruiseControlTask added.
func (s CruiseControlTasksAndStates) IsEmpty() bool {
	return len(s.tasks) == 0
}

// GetActiveTasksByOp returns a list of active CruiseControlTask filtered by the provided CruiseControlOperation type.
func (s *CruiseControlTasksAndStates) GetActiveTasksByOp(o koperatorv1alpha1.CruiseControlTaskOperation) []*CruiseControlTask {
	tasks := make([]*CruiseControlTask, 0, len(s.tasksByOp[o]))
	for _, task := range s.tasksByOp[o] {
		if task.IsRequired() {
			tasks = append(tasks, task)
		}
	}
	return tasks
}

// NumActiveTasksByOp the number of active CruiseControlTask instances stored.
func (s *CruiseControlTasksAndStates) NumActiveTasksByOp(o koperatorv1alpha1.CruiseControlTaskOperation) int {
	return len(s.GetActiveTasksByOp(o))
}

// SyncState makes sure that the status of the provided koperatorv1beta1.KafkaCluster reflects the state of the
// CruiseControlTask instances.
func (s *CruiseControlTasksAndStates) SyncState(instance *koperatorv1beta1.KafkaCluster) {
	for _, task := range s.tasks {
		task.Apply(instance)
	}
}

// newCruiseControlTasksAndStates returns an initialized CruiseControlTasksAndStates instance.
func newCruiseControlTasksAndStates() *CruiseControlTasksAndStates {
	return &CruiseControlTasksAndStates{
		tasks:     make([]*CruiseControlTask, 0),
		tasksByOp: make(map[koperatorv1alpha1.CruiseControlTaskOperation][]*CruiseControlTask),
	}
}
