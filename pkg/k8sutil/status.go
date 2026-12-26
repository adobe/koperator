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

package k8sutil

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/client-go/util/retry"

	"emperror.dev/errors"
	"github.com/go-logr/logr"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	banzaicloudv1beta1 "github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/util"
	clientutil "github.com/banzaicloud/koperator/pkg/util/client"
	"github.com/banzaicloud/koperator/pkg/util/kafka"
)

// IsAlreadyOwnedError checks if a controller already own the instance
func IsAlreadyOwnedError(err error) bool {
	return errors.Is(err, &controllerutil.AlreadyOwnedError{})
}

// IsMarkedForDeletion determines if the object is marked for deletion
func IsMarkedForDeletion(m metav1.ObjectMeta) bool {
	return m.GetDeletionTimestamp() != nil
}

// UpdateBrokerConfigurationBackup updates the broker status with a backup from kafka broker configurations
func UpdateBrokerConfigurationBackup(c client.Client, cluster *banzaicloudv1beta1.KafkaCluster) error {
	ctx := context.Background()
	updateFn := func() error {
		needsUpdate, err := generateBrokerConfigurationBackups(cluster)
		if err != nil {
			return err
		}
		if !needsUpdate {
			return nil
		}
		err = c.Status().Update(ctx, cluster)
		if err == nil {
			return nil
		}
		if apierrors.IsConflict(err) {
			if errGet := c.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: cluster.Name}, cluster); errGet != nil {
				return errors.WrapIf(errGet, "could not get config for updating status")
			}
		}
		return err
	}

	return util.RetryOnConflict(util.DefaultBackOffForConflict, updateFn)
}

func generateBrokerConfigurationBackups(cluster *banzaicloudv1beta1.KafkaCluster) (bool, error) {
	needsUpdate := false
	if cluster.Status.BrokersState == nil {
		cluster.Status.BrokersState = make(map[string]banzaicloudv1beta1.BrokerState)
	}

	for _, broker := range cluster.Spec.Brokers {
		brokerState := cluster.Status.BrokersState[fmt.Sprint(broker.Id)]
		configurationBackup, err := util.GzipAndBase64BrokerConfiguration(&broker)
		if err != nil {
			return false, errors.WrapIfWithDetails(err, "could not generate broker configuration backup", banzaicloudv1beta1.BrokerIdLabelKey, broker.Id)
		}
		if !needsUpdate && configurationBackup != brokerState.ConfigurationBackup {
			needsUpdate = true
		}
		brokerState.ConfigurationBackup = configurationBackup
		cluster.Status.BrokersState[fmt.Sprint(broker.Id)] = brokerState
	}
	return needsUpdate, nil
}

// statusErrors holds the messages of one status writer.
type statusErrors struct {
	write, read, writeAgain string
}

// writeStatus applies change to the cluster and writes its status, also if that changes nothing. It falls back to
// Update if the status subresource is not found. After a conflict it reads the cluster again, applies change to what
// it read and writes once more.
func writeStatus(ctx context.Context, c client.Client, cluster *banzaicloudv1beta1.KafkaCluster,
	change func(*banzaicloudv1beta1.KafkaCluster), msg statusErrors) error {
	// update loses the typeMeta of the config that's used later when setting ownerrefs
	typeMeta := cluster.TypeMeta
	write := func() error {
		change(cluster)
		err := c.Status().Update(ctx, cluster)
		if apierrors.IsNotFound(err) {
			err = c.Update(ctx, cluster)
		}
		return err
	}

	err := write()
	if apierrors.IsConflict(err) {
		if err := c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster); err != nil {
			return errors.WrapIf(err, msg.read)
		}
		if err := write(); err != nil {
			return errors.WrapIf(err, msg.writeAgain)
		}
	} else if err != nil {
		return errors.WrapIf(err, msg.write)
	}
	cluster.TypeMeta = typeMeta
	return nil
}

const readForStatusFailed = "could not get config for updating status"

// BrokerChange is a change of the status of brokers. The Set functions build one.
type BrokerChange struct {
	// value is what the change sets, for the log.
	value any
	apply func(brokerID string, state *banzaicloudv1beta1.BrokerState)
}

func brokerChange[T any](value T, apply func(*banzaicloudv1beta1.BrokerState, T)) BrokerChange {
	return BrokerChange{value: value, apply: func(_ string, state *banzaicloudv1beta1.BrokerState) { apply(state, value) }}
}

// SetExternalListenerConfigNames records the external listener configs that are in use.
func SetExternalListenerConfigNames(names banzaicloudv1beta1.ExternalListenerConfigNames) BrokerChange {
	return brokerChange(names, func(state *banzaicloudv1beta1.BrokerState, v banzaicloudv1beta1.ExternalListenerConfigNames) {
		state.ExternalListenerConfigNames = v
	})
}

// SetRackAwarenessState records the rack.
func SetRackAwarenessState(rack banzaicloudv1beta1.RackAwarenessState) BrokerChange {
	return brokerChange(rack, func(state *banzaicloudv1beta1.BrokerState, v banzaicloudv1beta1.RackAwarenessState) {
		state.RackAwarenessState = v
	})
}

// SetGracefulActionState replaces the graceful action state. Without VolumeStates the recorded ones are kept.
func SetGracefulActionState(action banzaicloudv1beta1.GracefulActionState) BrokerChange {
	return brokerChange(action, func(state *banzaicloudv1beta1.BrokerState, v banzaicloudv1beta1.GracefulActionState) {
		updated := *v.DeepCopy()
		if updated.VolumeStates == nil {
			updated.VolumeStates = state.GracefulActionState.VolumeStates
		}
		state.GracefulActionState = updated
	})
}

// SetVolumeStates merges the volume states of each broker, by broker ID, into the recorded ones.
func SetVolumeStates(volumes map[string]map[string]banzaicloudv1beta1.VolumeState) BrokerChange {
	return BrokerChange{value: volumes, apply: func(brokerID string, state *banzaicloudv1beta1.BrokerState) {
		if state.GracefulActionState.VolumeStates == nil {
			state.GracefulActionState.VolumeStates = make(map[string]banzaicloudv1beta1.VolumeState)
		}
		maps.Copy(state.GracefulActionState.VolumeStates, volumes[brokerID])
	}}
}

// SetConfigurationState records whether the broker runs its configuration.
func SetConfigurationState(configuration banzaicloudv1beta1.ConfigurationState) BrokerChange {
	return brokerChange(configuration, func(state *banzaicloudv1beta1.BrokerState, v banzaicloudv1beta1.ConfigurationState) {
		state.ConfigurationState = v
	})
}

// SetPerBrokerConfigurationState records whether the broker runs its per-broker configuration.
func SetPerBrokerConfigurationState(configuration banzaicloudv1beta1.PerBrokerConfigurationState) BrokerChange {
	return brokerChange(configuration, func(state *banzaicloudv1beta1.BrokerState, v banzaicloudv1beta1.PerBrokerConfigurationState) {
		state.PerBrokerConfigurationState = v
	})
}

// SetKafkaVersion records the image and version of the broker.
func SetKafkaVersion(version banzaicloudv1beta1.KafkaVersion) BrokerChange {
	return brokerChange(version, func(state *banzaicloudv1beta1.BrokerState, v banzaicloudv1beta1.KafkaVersion) {
		state.Image, state.Version = v.Image, v.Version
	})
}

// UpdateBrokerStatus applies the change to the status of each of the brokers and writes it.
func UpdateBrokerStatus(c client.Client, brokerIDs []string, cluster *banzaicloudv1beta1.KafkaCluster, change BrokerChange, logger logr.Logger) error {
	ids := strings.Join(brokerIDs, ",")
	err := writeStatus(context.Background(), c, cluster, func(cluster *banzaicloudv1beta1.KafkaCluster) {
		generateBrokerState(brokerIDs, cluster, change)
	}, statusErrors{
		write:      fmt.Sprintf("could not update Kafka broker(s) %s state", ids),
		read:       readForStatusFailed,
		writeAgain: fmt.Sprintf("could not update Kafka clusters broker(s) %s state", ids),
	})
	if err != nil {
		return err
	}
	logger.V(1).Info("Broker status updated", "brokers", brokerIDs, "status", change.value)
	return nil
}

func generateBrokerState(brokerIDs []string, cluster *banzaicloudv1beta1.KafkaCluster, change BrokerChange) {
	brokersState := cluster.Status.BrokersState
	if brokersState == nil {
		brokersState = make(map[string]banzaicloudv1beta1.BrokerState, len(brokerIDs))
	}

	for _, brokerID := range brokerIDs {
		brokerState := brokersState[brokerID]
		change.apply(brokerID, &brokerState)
		brokersState[brokerID] = brokerState
	}
	cluster.Status.BrokersState = brokersState
}

// DeleteBrokerStatus deletes the given broker state from the CR
func DeleteBrokerStatus(c client.Client, brokerID string, cluster *banzaicloudv1beta1.KafkaCluster, logger logr.Logger) error {
	err := writeStatus(context.Background(), c, cluster, func(cluster *banzaicloudv1beta1.KafkaCluster) {
		delete(cluster.Status.BrokersState, brokerID)
	}, statusErrors{
		write:      fmt.Sprintf("could not delete Kafka cluster broker %s state ", brokerID),
		read:       readForStatusFailed,
		writeAgain: fmt.Sprintf("could not delete Kafka clusters broker %s state ", brokerID),
	})
	if err != nil {
		return err
	}
	logger.Info(fmt.Sprintf("Kafka broker %s state deleted", brokerID))
	return nil
}

// DeleteVolumeStatus deletes the given volume state for the given broker from the CR
func DeleteVolumeStatus(c client.Client, brokerID string, mountPath string, cluster *banzaicloudv1beta1.KafkaCluster, logger logr.Logger) error {
	err := writeStatus(context.Background(), c, cluster, func(cluster *banzaicloudv1beta1.KafkaCluster) {
		delete(cluster.Status.BrokersState[brokerID].GracefulActionState.VolumeStates, mountPath)
	}, statusErrors{
		write:      fmt.Sprintf("could not delete Kafka cluster broker %s volume %s state ", brokerID, mountPath),
		read:       readForStatusFailed,
		writeAgain: fmt.Sprintf("could not delete Kafka clusters broker %s volume %s state ", brokerID, mountPath),
	})
	if err != nil {
		return err
	}
	logger.Info(fmt.Sprintf("Kafka broker %s volume %s state deleted", brokerID, mountPath))
	return nil
}

// UpdateClusterState records the state of the cluster.
func UpdateClusterState(c client.Client, cluster *banzaicloudv1beta1.KafkaCluster, state banzaicloudv1beta1.ClusterState, logger logr.Logger) error {
	return updateCRStatus(c, cluster, func(cluster *banzaicloudv1beta1.KafkaCluster) {
		cluster.Status.State = state
	}, state, logger)
}

// UpdateCruiseControlTopicStatus records the status of the Cruise Control topic.
func UpdateCruiseControlTopicStatus(c client.Client, cluster *banzaicloudv1beta1.KafkaCluster, status banzaicloudv1beta1.CruiseControlTopicStatus, logger logr.Logger) error {
	return updateCRStatus(c, cluster, func(cluster *banzaicloudv1beta1.KafkaCluster) {
		cluster.Status.CruiseControlTopicStatus = status
	}, status, logger)
}

// updateCRStatus writes a change of the cluster-wide status. logged is what the change sets.
func updateCRStatus(c client.Client, cluster *banzaicloudv1beta1.KafkaCluster,
	change func(*banzaicloudv1beta1.KafkaCluster), logged any, logger logr.Logger) error {
	err := writeStatus(context.Background(), c, cluster, change, statusErrors{
		write:      "could not update CR state",
		read:       readForStatusFailed,
		writeAgain: "could not update CR state",
	})
	if err != nil {
		return err
	}
	logger.Info("CR status updated", "status", logged)
	return nil
}

// UpdateClusterStatus applies mutate to the status and writes it, if that changes anything. After a conflict it reads
// the cluster again and applies mutate to what it finds, so that mutate decides on the latest state.
func UpdateClusterStatus(ctx context.Context, c client.Client, cluster *banzaicloudv1beta1.KafkaCluster,
	mutate func(*banzaicloudv1beta1.KafkaCluster)) error {
	typeMeta := cluster.TypeMeta
	first := true
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if !first {
			if err := c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster); err != nil {
				return err
			}
		}
		first = false
		before := cluster.Status.DeepCopy()
		mutate(cluster)
		if equality.Semantic.DeepEqual(before, &cluster.Status) {
			return nil
		}
		return c.Status().Update(ctx, cluster)
	})
	cluster.TypeMeta = typeMeta
	return errors.WrapIf(err, "could not update CR state")
}

// UpdateRollingUpgradeState updates the state of the cluster with rolling upgrade info
func UpdateRollingUpgradeState(c client.Client, cluster *banzaicloudv1beta1.KafkaCluster, time time.Time, logger logr.Logger) error {
	timeStamp := time.Format("2006-01-02 15:04:05")
	err := writeStatus(context.Background(), c, cluster, func(cluster *banzaicloudv1beta1.KafkaCluster) {
		cluster.Status.RollingUpgrade.LastSuccess = timeStamp
	}, statusErrors{
		write:      "could not update rolling upgrade state",
		read:       readForStatusFailed,
		writeAgain: "could not update rolling upgrade state",
	})
	if err != nil {
		return err
	}
	logger.Info("Rolling upgrade status updated", "status", timeStamp)
	return nil
}

func UpdateListenerStatuses(ctx context.Context, c client.Client, cluster *banzaicloudv1beta1.KafkaCluster, intListenerStatuses, extListenerStatuses map[string]banzaicloudv1beta1.ListenerStatusList) error {
	err := writeStatus(ctx, c, cluster, func(cluster *banzaicloudv1beta1.KafkaCluster) {
		cluster.Status.ListenerStatuses = banzaicloudv1beta1.ListenerStatuses{
			InternalListeners: intListenerStatuses,
			ExternalListeners: extListenerStatuses,
		}
	}, statusErrors{
		write:      "could not update listener status",
		read:       "could not get config for updating listener status",
		writeAgain: "could not update listener statuses",
	})
	if err != nil {
		return err
	}
	logr.FromContextOrDiscard(ctx).Info("updated listener statuses")
	return nil
}

func CreateInternalListenerStatuses(kafkaCluster *banzaicloudv1beta1.KafkaCluster, externalListenerStatus map[string]banzaicloudv1beta1.ListenerStatusList) (map[string]banzaicloudv1beta1.ListenerStatusList, map[string]banzaicloudv1beta1.ListenerStatusList, error) {
	intListenerStatuses := make(map[string]banzaicloudv1beta1.ListenerStatusList, len(kafkaCluster.Spec.ListenersConfig.InternalListeners))
	controllerIntListenerStatuses := make(map[string]banzaicloudv1beta1.ListenerStatusList)

	internalAddress := clientutil.GenerateKafkaAddressWithoutPort(kafkaCluster)
	for _, iListener := range kafkaCluster.Spec.ListenersConfig.InternalListeners {
		listenerStatusList := banzaicloudv1beta1.ListenerStatusList{}

		// add headless or any broker address
		name := "any-broker"
		if kafkaCluster.Spec.HeadlessServiceEnabled {
			name = "headless"
		}

		address := fmt.Sprintf("%s:%d", internalAddress, iListener.ContainerPort)

		// used the controller headless address when KRaft is enabled and this listener is for controllers
		if iListener.UsedForControllerCommunication {
			address = fmt.Sprintf("%s:%d", clientutil.GenerateKafkaControllerAddressWithoutPort(kafkaCluster), iListener.ContainerPort)
		}

		listenerStatusList = append(listenerStatusList, banzaicloudv1beta1.ListenerStatus{
			Name:    name,
			Address: address,
		})

		// add addresses per broker
		for _, broker := range kafkaCluster.Spec.Brokers {
			if kafkaCluster.Spec.KRaftMode {
				// for KRaft mode, skip when listener is used for interbroker communication and is not a broker role
				if iListener.UsedForInnerBrokerCommunication {
					brokerConfig, err := broker.GetBrokerConfig(kafkaCluster.Spec)
					if err != nil {
						return nil, nil, err
					}
					if !brokerConfig.IsBrokerNode() {
						continue
					}
				}

				// for KRaft mode, skip when listener is used for controller communication and is not a controller role
				if iListener.UsedForControllerCommunication {
					brokerConfig, err := broker.GetBrokerConfig(kafkaCluster.Spec)
					if err != nil {
						return nil, nil, err
					}
					if !brokerConfig.IsControllerNode() {
						continue
					}
				}
			}

			var address = ""
			if iListener.ExternalListenerForHostname != "" && iListener.InternalStartingPort > 0 {
				if eListenerStatus, ok := externalListenerStatus[iListener.ExternalListenerForHostname]; ok {
					address = fmt.Sprintf("%s:%d", getHostnameForBrokerId(eListenerStatus, broker.Id),
						iListener.InternalStartingPort+broker.Id)
				}
			}

			if address == "" {
				if kafkaCluster.Spec.HeadlessServiceEnabled {
					headlessSvcNameFormat := "%s-%d." + kafka.HeadlessServiceTemplate + ".%s.svc.%s:%d"
					if kafkaCluster.Spec.KRaftMode && iListener.UsedForControllerCommunication {
						headlessSvcNameFormat = "%s-%d." + kafka.HeadlessControllerServiceTemplate + ".%s.svc.%s:%d"
					}
					address = fmt.Sprintf(headlessSvcNameFormat, kafkaCluster.Name, broker.Id, kafkaCluster.Name,
						kafkaCluster.Namespace, kafkaCluster.Spec.GetKubernetesClusterDomain(), iListener.ContainerPort)
				} else {
					address = fmt.Sprintf("%s-%d.%s.svc.%s:%d", kafkaCluster.Name, broker.Id, kafkaCluster.Namespace,
						kafkaCluster.Spec.GetKubernetesClusterDomain(), iListener.ContainerPort)
				}
			}

			listenerStatusList = append(listenerStatusList, banzaicloudv1beta1.ListenerStatus{
				Name:    fmt.Sprintf("broker-%d", broker.Id),
				Address: address,
			})
		}

		if iListener.UsedForControllerCommunication {
			controllerIntListenerStatuses[iListener.Name] = listenerStatusList
		} else {
			intListenerStatuses[iListener.Name] = listenerStatusList
		}
	}

	return intListenerStatuses, controllerIntListenerStatuses, nil
}

func getHostnameForBrokerId(eListenerStatusList banzaicloudv1beta1.ListenerStatusList, brokerId int32) string {
	for _, eListenerStatus := range eListenerStatusList {
		if eListenerStatus.Name == fmt.Sprintf("broker-%d", brokerId) {
			return strings.Split(eListenerStatus.Address, ":")[0]
		}
	}
	return ""
}
