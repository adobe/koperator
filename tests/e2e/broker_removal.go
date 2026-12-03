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

package e2e

import (
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
)

func ownedBrokerRemovals(cluster *v1beta1.KafkaCluster, operations []v1alpha1.CruiseControlOperation) []v1alpha1.CruiseControlOperation {
	var removals []v1alpha1.CruiseControlOperation
	prefix := cluster.Name + "-removebroker-"
	for _, op := range operations {
		// The controller creates the object before writing the operation to status.
		operation := op.CurrentTaskOperation()
		isRemoval := operation == v1alpha1.OperationRemoveBroker || (operation == "" && strings.HasPrefix(op.Name, prefix))
		if isRemoval && metav1.IsControlledBy(&op, cluster) {
			removals = append(removals, op)
		}
	}
	return removals
}
