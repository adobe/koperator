// Copyright © 2019 Cisco Systems, Inc. and/or its affiliates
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

package kafka

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	runtimeClient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	"github.com/banzaicloud/koperator/pkg/k8sutil"
	properties "github.com/banzaicloud/koperator/properties/pkg"
)

// The rack of a broker can come from its own readOnlyConfig, from the rack recorded in the status, from the labels of
// its node or from the cluster-wide readOnlyConfig. Each use has its own order, on purpose:
//
//   - What to record (rackAwarenessStateForPod): recorded, own, node. A recorded empty rack gives way to an own rack
//     or to node labels.
//   - What Kafka gets (getBrokerReadOnlyConfig): own, recorded, cluster-wide.
//   - Which brokers share a zone (getBrokerAzMap): own, recorded.

// brokerRackProperty is the Kafka property that holds the rack of a broker.
const brokerRackProperty = "broker.rack"

// isRackRecorded reports whether the state holds a rack. Older releases also stored "Configured" and
// "WaitingForRackAwareness" there.
func isRackRecorded(state v1beta1.RackAwarenessState) bool {
	return state != "" && state != v1beta1.Configured && state != v1beta1.WaitingForRackAwareness
}

// rackAwarenessStateForPod returns the rack to record in the status of the pod's broker: the recorded one, else the
// one of the broker's own readOnlyConfig, else the labels of its node. If the node has none of the labels, the rack is
// empty, which lets the broker start and is replaced once the labels appear. It does not change the KafkaCluster.
func rackAwarenessStateForPod(pod *corev1.Pod, cr *v1beta1.KafkaCluster, directClient runtimeClient.Reader, log logr.Logger) (v1beta1.RackAwarenessState, error) {
	rackConfigMap, err := getSpecificNodeLabels(pod.Spec.NodeName, directClient, cr.Spec.RackAwareness.Labels)
	if err != nil {
		return "", errorfactory.New(errorfactory.StatusUpdateError{}, err, "getting rack awareness info failed")
	}
	fromNode := rackState(strings.Join(slices.Sorted(maps.Values(rackConfigMap)), ","))
	noRack := rackState("")

	brokerID := pod.Labels[v1beta1.BrokerIdLabelKey]
	specRack, inSpec := specRack(cr, brokerID)
	recorded := cr.Status.BrokersState[brokerID].RackAwarenessState
	// A recorded empty rack is not final, unless the spec of the broker says so.
	if isRackRecorded(recorded) && (recorded != noRack || inSpec || fromNode == noRack) {
		// Changing the rack of a running broker would move its replicas, so the first one is kept.
		if !inSpec && fromNode != noRack && recorded != fromNode {
			log.Info("the node of the broker is in another rack than the recorded one, keeping the recorded one",
				v1beta1.BrokerIdLabelKey, brokerID, "recorded", recorded, "node", pod.Spec.NodeName, "nodeRack", fromNode)
		}
		return recorded, nil
	}
	if inSpec {
		return rackState(specRack), nil
	}
	if fromNode == noRack {
		log.Info("the node of the broker has none of the rack awareness labels, using an empty rack",
			v1beta1.BrokerIdLabelKey, brokerID, "node", pod.Spec.NodeName, "labels", cr.Spec.RackAwareness.Labels)
	}
	return fromNode, nil
}

func rackState(rack string) v1beta1.RackAwarenessState {
	return v1beta1.RackAwarenessState(fmt.Sprintf("%s=%s\n", brokerRackProperty, rack))
}

// specRack returns broker.rack of the broker's own readOnlyConfig. The cluster-wide one does not count: it is the
// same for all brokers, and the labels of the node win over it.
func specRack(cr *v1beta1.KafkaCluster, brokerID string) (string, bool) {
	for i := range cr.Spec.Brokers {
		if strconv.Itoa(int(cr.Spec.Brokers[i].Id)) != brokerID {
			continue
		}
		rack, found, _ := rackInProperties(cr.Spec.Brokers[i].ReadOnlyConfig)
		return rack, found
	}
	return "", false
}

// rackFromStatus returns the rack that was recorded for the broker, if rack awareness is on.
func rackFromStatus(kafkaCluster *v1beta1.KafkaCluster, brokerID int32) (string, bool) {
	if kafkaCluster.Spec.RackAwareness == nil {
		return "", false
	}
	state := kafkaCluster.Status.BrokersState[strconv.Itoa(int(brokerID))].RackAwarenessState
	if !isRackRecorded(state) {
		return "", false
	}
	rack, found, _ := rackInProperties(string(state))
	return rack, found
}

// getBrokerAzMap returns the rack of each broker. A broker whose config does not parse has none, also with a recorded
// rack. If any broker has none, every broker counts as its own zone.
func getBrokerAzMap(cluster *v1beta1.KafkaCluster) map[int32]string {
	brokerAzMap := make(map[int32]string)
	for _, broker := range cluster.Spec.Brokers {
		ownRack, found, err := rackInProperties(broker.ReadOnlyConfig)
		if err != nil {
			continue
		}
		if found {
			brokerAzMap[broker.Id] = ownRack
		} else if rack, recorded := rackFromStatus(cluster, broker.Id); recorded {
			brokerAzMap[broker.Id] = rack
		}
	}
	// if incomplete broker AZ information, consider all brokers as being in different AZs
	if len(brokerAzMap) != len(cluster.Spec.Brokers) {
		for _, broker := range cluster.Spec.Brokers {
			brokerAzMap[broker.Id] = fmt.Sprintf("%d", broker.Id)
		}
	}
	return brokerAzMap
}

// rackInProperties reads broker.rack from a broker config or from a recorded rack. An error means that the
// properties do not parse, which getBrokerAzMap treats differently from a missing rack.
func rackInProperties(text string) (rack string, found bool, err error) {
	parsed, err := properties.NewFromString(text)
	if err != nil {
		return "", false, err
	}
	property, found := parsed.Get(brokerRackProperty)
	if !found {
		return "", false, nil
	}
	return property.Value(), true, nil
}

func getSpecificNodeLabels(nodeName string, client runtimeClient.Reader, filter []string) (map[string]string, error) {
	node := &corev1.Node{}
	err := client.Get(context.TODO(), types.NamespacedName{Name: nodeName, Namespace: ""}, node)
	if err != nil {
		return nil, k8sutil.ExplainNodeAccessError(err)
	}
	requestedLabels := map[string]string{}

	for _, label := range filter {
		if val, ok := node.Labels[label]; ok {
			requestedLabels[label] = val
		}
	}
	return requestedLabels, nil
}
