// Copyright © 2019 Cisco Systems, Inc. and/or its affiliates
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

package k8sutil

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"emperror.dev/errors"

	"github.com/go-logr/logr"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	properties "github.com/banzaicloud/koperator/properties/pkg"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	runtimeClient "sigs.k8s.io/controller-runtime/pkg/client"
)

// BrokerRackProperty is the Kafka property that holds the rack of a broker.
const BrokerRackProperty = "broker.rack"

// IsRackRecorded reports whether the state holds a rack. Older releases also stored "Configured" and
// "WaitingForRackAwareness" there.
func IsRackRecorded(state v1beta1.RackAwarenessState) bool {
	return state != "" && state != v1beta1.Configured && state != v1beta1.WaitingForRackAwareness
}

// RackAwarenessStateForPod returns the rack to record in the status of the pod's broker: the recorded one, else the
// one of the broker's own readOnlyConfig, else the labels of its node. If the node has none of the labels, the rack is
// empty, which lets the broker start and is replaced once the labels appear. It does not change the KafkaCluster.
func RackAwarenessStateForPod(pod *corev1.Pod, cr *v1beta1.KafkaCluster, directClient runtimeClient.Reader, log logr.Logger) (v1beta1.RackAwarenessState, error) {
	rackConfigMap, err := getSpecificNodeLabels(pod.Spec.NodeName, directClient, cr.Spec.RackAwareness.Labels)
	if err != nil {
		return "", errorfactory.New(errorfactory.StatusUpdateError{}, err, "getting rack awareness info failed")
	}
	rackConfigValues := make([]string, 0, len(rackConfigMap))
	for _, value := range rackConfigMap {
		rackConfigValues = append(rackConfigValues, value)
	}
	sort.Strings(rackConfigValues)
	fromNode := rackState(strings.Join(rackConfigValues, ","))
	unknown := rackState("")

	brokerID := pod.Labels[v1beta1.BrokerIdLabelKey]
	specRack, inSpec := specRack(cr, brokerID)
	recorded := cr.Status.BrokersState[brokerID].RackAwarenessState
	// A recorded empty rack is not final, unless the spec of the broker says so.
	if IsRackRecorded(recorded) && (recorded != unknown || inSpec || fromNode == unknown) {
		// Changing the rack of a running broker would move its replicas, so the first one is kept.
		if !inSpec && fromNode != unknown && recorded != fromNode {
			log.Info("the node of the broker is in another rack than the recorded one, keeping the recorded one",
				v1beta1.BrokerIdLabelKey, brokerID, "recorded", recorded, "node", pod.Spec.NodeName, "nodeRack", fromNode)
		}
		return recorded, nil
	}
	if inSpec {
		return rackState(specRack), nil
	}
	if fromNode == unknown {
		log.Info("the node of the broker has none of the rack awareness labels, using an empty rack",
			v1beta1.BrokerIdLabelKey, brokerID, "node", pod.Spec.NodeName, "labels", cr.Spec.RackAwareness.Labels)
	}
	return fromNode, nil
}

func rackState(rack string) v1beta1.RackAwarenessState {
	return v1beta1.RackAwarenessState(fmt.Sprintf("%s=%s\n", BrokerRackProperty, rack))
}

// specRack returns broker.rack of the broker's own readOnlyConfig. The cluster-wide one does not count: it is the
// same for all brokers, and the labels of the node win over it.
func specRack(cr *v1beta1.KafkaCluster, brokerID string) (string, bool) {
	for i := range cr.Spec.Brokers {
		if strconv.Itoa(int(cr.Spec.Brokers[i].Id)) != brokerID {
			continue
		}
		parsed, err := properties.NewFromString(cr.Spec.Brokers[i].ReadOnlyConfig)
		if err != nil {
			return "", false
		}
		rack, found := parsed.Get(BrokerRackProperty)
		if !found {
			return "", false
		}
		return rack.Value(), true
	}
	return "", false
}

// AddNewBrokerToCr modifies the CR and adds a new broker
func AddNewBrokerToCr(broker v1beta1.Broker, crName, namespace string, client runtimeClient.Client) error {
	cr, err := GetCr(crName, namespace, client)
	if err != nil {
		return err
	}
	cr.Spec.Brokers = append(cr.Spec.Brokers, broker)

	return UpdateCr(cr, client)
}

// RemoveBrokerFromCr modifies the CR and removes the given broker from the cluster
func RemoveBrokerFromCr(brokerID, crName, namespace string, client runtimeClient.Client) error {
	cr, err := GetCr(crName, namespace, client)
	if err != nil {
		return err
	}

	tmpBrokers := cr.Spec.Brokers[:0]
	for _, broker := range cr.Spec.Brokers {
		if strconv.Itoa(int(broker.Id)) != brokerID {
			tmpBrokers = append(tmpBrokers, broker)
		}
	}
	cr.Spec.Brokers = tmpBrokers
	return UpdateCr(cr, client)
}

// AddPvToSpecificBroker adds a new PV to a specific broker
func AddPvToSpecificBroker(brokerID, crName, namespace string, storageConfig *v1beta1.StorageConfig, client runtimeClient.Client) error {
	cr, err := GetCr(crName, namespace, client)
	if err != nil {
		return err
	}

	for i, broker := range cr.Spec.Brokers {
		if strconv.Itoa(int(broker.Id)) == brokerID {
			if broker.BrokerConfig == nil {
				cr.Spec.Brokers[i].BrokerConfig = &v1beta1.BrokerConfig{}
			}
			cr.Spec.Brokers[i].BrokerConfig.StorageConfigs = append(cr.Spec.Brokers[i].BrokerConfig.StorageConfigs, *storageConfig)
		}
	}

	return UpdateCr(cr, client)
}

// GetCr returns the given cr object
func GetCr(name, namespace string, client runtimeClient.Client) (*v1beta1.KafkaCluster, error) {
	cr := &v1beta1.KafkaCluster{}

	err := client.Get(context.TODO(), types.NamespacedName{Name: name, Namespace: namespace}, cr)
	if err != nil {
		return nil, errors.WrapIfWithDetails(err, "could not get cr from k8s", "crName", name, "namespace", namespace)
	}
	return cr, nil
}

func UpdateCr(cr *v1beta1.KafkaCluster, client runtimeClient.Client) error {
	typeMeta := cr.TypeMeta
	err := client.Update(context.TODO(), cr)
	if err != nil {
		return err
	}
	// update loses the typeMeta of the config that's used later when setting ownerrefs
	cr.TypeMeta = typeMeta
	return nil
}

// UpdateCrWithRollingUpgrade modifies CR status
func UpdateCrWithRollingUpgrade(errorCount int, cr *v1beta1.KafkaCluster, client runtimeClient.Client, logger logr.Logger) error {
	// Passed as the state, so that it is set again after a conflict.
	return UpdateCRStatus(client, cr, rollingUpgradeErrorCount(errorCount), logger)
}
