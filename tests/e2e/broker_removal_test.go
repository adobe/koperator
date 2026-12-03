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
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
)

func TestOwnedBrokerRemovalsCountsAttemptsWithoutStatus(t *testing.T) {
	t.Parallel()
	cluster := &v1beta1.KafkaCluster{ObjectMeta: metav1.ObjectMeta{Name: "kafka", UID: "current"}}
	oldCluster := &v1beta1.KafkaCluster{ObjectMeta: metav1.ObjectMeta{Name: "kafka", UID: "old"}}
	clusterKind := v1beta1.GroupVersion.WithKind("KafkaCluster")
	owner := []metav1.OwnerReference{*metav1.NewControllerRef(cluster, clusterKind)}
	oldOwner := []metav1.OwnerReference{*metav1.NewControllerRef(oldCluster, clusterKind)}
	operations := []v1alpha1.CruiseControlOperation{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "kafka-removebroker-finished", OwnerReferences: owner},
			Status: v1alpha1.CruiseControlOperationStatus{CurrentTask: &v1alpha1.CruiseControlTask{
				Operation: v1alpha1.OperationRemoveBroker,
				State:     v1beta1.CruiseControlTaskCompleted,
			}},
		},
		{ObjectMeta: metav1.ObjectMeta{Name: "kafka-removebroker-orphan", OwnerReferences: owner}},
		{ObjectMeta: metav1.ObjectMeta{Name: "kafka-removebroker-old", OwnerReferences: oldOwner}},
		{ObjectMeta: metav1.ObjectMeta{Name: "kafka-addbroker-waiting", OwnerReferences: owner}},
	}

	var names []string
	for _, operation := range ownedBrokerRemovals(cluster, operations) {
		names = append(names, operation.Name)
	}
	want := []string{"kafka-removebroker-finished", "kafka-removebroker-orphan"}
	if !slices.Equal(names, want) {
		t.Fatalf("broker removal operations = %v, want %v", names, want)
	}
}
