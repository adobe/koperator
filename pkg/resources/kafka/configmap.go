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
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"

	"emperror.dev/errors"
	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/banzaicloud/koperator/pkg/k8sutil"
	zookeeperutils "github.com/banzaicloud/koperator/pkg/util/zookeeper"

	corev1 "k8s.io/api/core/v1"

	apiutil "github.com/banzaicloud/koperator/api/util"
	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/resources/templates"
	"github.com/banzaicloud/koperator/pkg/util"
	kafkautils "github.com/banzaicloud/koperator/pkg/util/kafka"
	properties "github.com/banzaicloud/koperator/properties/pkg"
)

func (r *Reconciler) getConfigProperties(bConfig *v1beta1.BrokerConfig, broker v1beta1.Broker, quorumVoters, quorumBootstrapServers []string,
	extListenerStatuses, intListenerStatuses, controllerIntListenerStatuses map[string]v1beta1.ListenerStatusList,
	serverPasses map[string]string, clientPass string, superUsers []string, log logr.Logger) (*properties.Properties, error) {
	config := properties.NewProperties()

	// bootstrapServers, err := kafkautils.GetBootstrapServersService(r.KafkaCluster)
	// if err != nil {
	// 	log.Error(err, "getting Kafka bootstrap servers for Cruise Control failed")
	// }

	// Add listener configuration
	generalConfig, brokerConfigs, _ := generateListenerSpecificConfig(&r.KafkaCluster.Spec, serverPasses, log)

	brokerConfig, exists := brokerConfigs[broker.Id]
	if !exists {
		log.Error(nil, fmt.Sprintf("No specific listener config found for broker %d, using default config", broker.Id))
		brokerConfig = properties.NewProperties()
	}

	config.Merge(brokerConfig)
	config.Merge(generalConfig)

	// Cruise Control metrics reporter configuration
	r.configCCMetricsReporter(broker, bConfig, config, clientPass, log)

	brokerReadOnlyConfig := getBrokerReadOnlyConfig(broker, r.KafkaCluster, log)

	// Kafka Broker configurations
	if r.KafkaCluster.Spec.KRaftMode {
		configureBrokerKRaftMode(bConfig, broker.Id, r.KafkaCluster, config, quorumVoters, quorumBootstrapServers, serverPasses, extListenerStatuses, intListenerStatuses, log, brokerReadOnlyConfig)
	} else {
		configureBrokerZKMode(broker.Id, r.KafkaCluster, config, extListenerStatuses, intListenerStatuses, controllerIntListenerStatuses, log)
	}

	// This logic prevents the removal of the mountPath from the broker configmap
	brokerConfigMapName := fmt.Sprintf(brokerConfigTemplate+"-"+"%d", r.KafkaCluster.Name, broker.Id)
	var brokerConfigMapOld corev1.ConfigMap
	err := r.Get(context.Background(), client.ObjectKey{Name: brokerConfigMapName, Namespace: r.KafkaCluster.GetNamespace()}, &brokerConfigMapOld)
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, errors.WrapIfWithDetails(err, "getting broker configmap from the Kubernetes API server failed", v1beta1.BrokerIdLabelKey, broker.Id)
	}

	var mountPathsOld []string
	if err == nil {
		mountPathsOld, err = getMountPathsFromBrokerConfigMap(&brokerConfigMapOld)
		if err != nil {
			log.Error(err, "could not get mountPaths from broker configmap", v1beta1.BrokerIdLabelKey, broker.Id)
		}
	}

	brokerIDStr := strconv.Itoa(int(broker.Id))
	mountPathsNew := generateStorageConfig(bConfig.StorageConfigs)
	if brokerMissingRetainedRemovedVolume(brokerIDStr, bConfig.StorageConfigs, mountPathsOld, r.KafkaCluster) {
		pvcMountPaths, err := r.getLogDirsMountPathsFromBrokerPVCs(context.Background(), broker.Id, bConfig.StorageConfigs)
		if err != nil {
			return nil, errors.WrapIfWithDetails(err, "rebuilding broker log.dirs from PVCs failed", v1beta1.BrokerIdLabelKey, broker.Id)
		}
		for _, path := range pvcMountPaths {
			if !slices.Contains(mountPathsOld, path) {
				mountPathsOld = append(mountPathsOld, path)
			}
		}
	}
	mountPathsMerged := getEffectiveLogDirsMountPaths(mountPathsOld, mountPathsNew, brokerIDStr, r.KafkaCluster)

	if len(mountPathsMerged) != 0 {
		if err := config.Set(kafkautils.KafkaConfigBrokerLogDirectory, strings.Join(mountPathsMerged, ",")); err != nil {
			log.Error(err, fmt.Sprintf(kafkautils.BrokerConfigErrorMsgTemplate, kafkautils.KafkaConfigBrokerLogDirectory))
		}
	}

	// Add superuser configuration
	su := strings.Join(generateSuperUsers(superUsers), ";")
	if su != "" {
		if err := config.Set(kafkautils.KafkaConfigSuperUsers, su); err != nil {
			log.Error(err, fmt.Sprintf(kafkautils.BrokerConfigErrorMsgTemplate, kafkautils.KafkaConfigSuperUsers))
		}
	}
	return config, nil
}

func (r *Reconciler) configCCMetricsReporter(broker v1beta1.Broker, bConfig *v1beta1.BrokerConfig, config *properties.Properties, clientPass string, log logr.Logger) {
	// Cruise Control Metrics Reporter configuration is only needed for brokers
	if bConfig.IsControllerOnlyNode() {
		return
	}

	// Add Cruise Control Metrics Reporter SSL configuration
	if util.IsSSLEnabledForInternalCommunication(r.KafkaCluster.Spec.ListenersConfig.InternalListeners) {
		if !r.KafkaCluster.Spec.IsClientSSLSecretPresent() {
			log.Error(errors.New("cruise control metrics reporter needs ssl but client certificate hasn't specified"), "")
		}

		keyStoreLoc := clientKeystorePath + "/" + v1alpha1.TLSJKSKeyStore
		trustStoreLoc := clientKeystorePath + "/" + v1alpha1.TLSJKSTrustStore

		sslConfig := map[string]string{
			kafkautils.KafkaConfigSecurityProtocol:      "SSL",
			kafkautils.KafkaConfigSSLTrustStoreLocation: trustStoreLoc,
			kafkautils.KafkaConfigSSLKeyStoreLocation:   keyStoreLoc,
			kafkautils.KafkaConfigSSLKeyStorePassword:   clientPass,
			kafkautils.KafkaConfigSSLTrustStorePassword: clientPass,
		}

		for k, v := range sslConfig {
			if err := config.Set(fmt.Sprintf("cruise.control.metrics.reporter.%s", k), v); err != nil {
				log.Error(err, fmt.Sprintf("setting cruise.control.metrics.reporter.%s parameter in broker configuration resulted in an error", k))
			}
		}
	}

	// Add Cruise Control Metrics Reporter configuration.
	// When "security.inter.broker.protocol" (e.g. inter broker communication is secure) is configured, the operator disables the reporter.
	_, isSecurityInterBrokerProtocolConfigured := getBrokerReadOnlyConfig(broker, r.KafkaCluster, log).Get(kafkautils.KafkaConfigSecurityInterBrokerProtocol)
	if !isSecurityInterBrokerProtocolConfigured {
		if err := config.Set(kafkautils.CruiseControlConfigMetricsReporters, kafkautils.CruiseControlConfigMetricsReportersVal); err != nil {
			log.Error(err, fmt.Sprintf(kafkautils.BrokerConfigErrorMsgTemplate, kafkautils.CruiseControlConfigMetricsReporters))
		}
	}
	bootstrapServers, err := kafkautils.GetBootstrapServersService(r.KafkaCluster)
	if err != nil {
		log.Error(err, "getting Kafka bootstrap servers for Cruise Control failed")
	}
	if err := config.Set(kafkautils.CruiseControlConfigMetricsReportersBootstrapServers, bootstrapServers); err != nil {
		log.Error(err, fmt.Sprintf(kafkautils.BrokerConfigErrorMsgTemplate, kafkautils.CruiseControlConfigMetricsReportersBootstrapServers))
	}
	if err := config.Set(kafkautils.CruiseControlConfigMetricsReporterK8sMode, true); err != nil {
		log.Error(err, fmt.Sprintf(kafkautils.BrokerConfigErrorMsgTemplate, kafkautils.CruiseControlConfigMetricsReporterK8sMode))
	}
}

func configureBrokerKRaftMode(bConfig *v1beta1.BrokerConfig, brokerID int32, kafkaCluster *v1beta1.KafkaCluster, config *properties.Properties,
	quorumVoters, quorumBootstrapServers []string, serverPasses map[string]string, extListenerStatuses, intListenerStatuses map[string]v1beta1.ListenerStatusList, log logr.Logger,
	brokerReadOnlyConfig *properties.Properties) {
	controllerListenerName := generateControlPlaneListener(kafkaCluster.Spec.ListenersConfig.InternalListeners)

	// Migration flags independently control node.id, process.roles, and zookeeper.connect
	// to support ZooKeeper-to-KRaft migration and rollback. node.id and process.roles
	// are enabled by default; disabling node.id restores broker.id.
	// Keep zookeeper.connect explicitly enabled until migration is finalized.
	if shouldSetNodeId(brokerReadOnlyConfig) {
		if err := config.Set(kafkautils.KafkaConfigNodeID, brokerID); err != nil {
			log.Error(err, fmt.Sprintf(kafkautils.BrokerConfigErrorMsgTemplate, kafkautils.KafkaConfigNodeID))
		}
	} else {
		if err := config.Set(kafkautils.KafkaConfigBrokerID, brokerID); err != nil {
			log.Error(err, fmt.Sprintf(kafkautils.BrokerConfigErrorMsgTemplate, kafkautils.KafkaConfigBrokerID))
		}
	}

	if shouldSetProcessRoles(brokerReadOnlyConfig) {
		if err := config.Set(kafkautils.KafkaConfigProcessRoles, bConfig.Roles); err != nil {
			log.Error(err, fmt.Sprintf(kafkautils.BrokerConfigErrorMsgTemplate, kafkautils.KafkaConfigProcessRoles))
		}
	}

	if shouldSetZkConnect(brokerReadOnlyConfig) {
		if err := config.Set(kafkautils.KafkaConfigZooKeeperConnect, zookeeperutils.PrepareConnectionAddress(
			kafkaCluster.Spec.ZKAddresses, kafkaCluster.Spec.GetZkPath())); err != nil {
			log.Error(err, fmt.Sprintf(kafkautils.BrokerConfigErrorMsgTemplate, kafkautils.KafkaConfigZooKeeperConnect))
		}
	}

	if shouldConfigureControllerQuorumForBroker(brokerReadOnlyConfig) {
		if shouldUseDynamicKRaftQuorum(brokerReadOnlyConfig) {
			if err := config.Set(kafkautils.KafkaConfigControllerQuorumBootstrapServers, quorumBootstrapServers); err != nil {
				log.Error(err, fmt.Sprintf(kafkautils.BrokerConfigErrorMsgTemplate, kafkautils.KafkaConfigControllerQuorumBootstrapServers))
			}
		} else {
			if err := config.Set(kafkautils.KafkaConfigControllerQuorumVoters, quorumVoters); err != nil {
				log.Error(err, fmt.Sprintf(kafkautils.BrokerConfigErrorMsgTemplate, kafkautils.KafkaConfigControllerQuorumVoters))
			}
		}

		if controllerListenerName != "" {
			if err := config.Set(kafkautils.KafkaConfigControllerListenerName, controllerListenerName); err != nil {
				log.Error(err, fmt.Sprintf(kafkautils.BrokerConfigErrorMsgTemplate, kafkautils.KafkaConfigControllerListenerName))
			}
		}
	}

	// Storage configuration!!!
	storageConf := generateStorageConfig(bConfig.StorageConfigs)
	if len(storageConf) > 0 {
		if err := config.Set(kafkautils.KafkaConfigBrokerLogDirectory, storageConf); err != nil {
			log.Error(err, "setting log.dirs in broker configuration resulted an error")
		}
	}

	// // Add listener configuration
	_, _, listenerConfig := generateListenerSpecificConfig(&kafkaCluster.Spec, serverPasses, log)

	var advertisedListenerConf []string
	// only expose "advertised.listeners" when the node serves as a regular broker or a combined node
	if bConfig.IsBrokerNode() {
		advertisedListenerConf = generateAdvertisedListenerConfig(brokerID, kafkaCluster.Spec.ListenersConfig,
			extListenerStatuses, intListenerStatuses, nil)
		if err := config.Set(kafkautils.KafkaConfigAdvertisedListeners, advertisedListenerConf); err != nil {
			log.Error(err, fmt.Sprintf(kafkautils.BrokerConfigErrorMsgTemplate, kafkautils.KafkaConfigAdvertisedListeners))
		}
	}

	if bConfig.IsControllerOnlyNode() {
		// "listeners" configuration can only contain controller configuration when the node is a controller-only node
		for _, listener := range listenerConfig {
			if isControllerListenerEntry(listener, controllerListenerName) {
				if err := config.Set(kafkautils.KafkaConfigListeners, listener); err != nil {
					log.Error(err, fmt.Sprintf(kafkautils.BrokerConfigErrorMsgTemplate, kafkautils.KafkaConfigListeners))
				}
				break
			}
		}
	} else if bConfig.IsBrokerOnlyNode() {
		// "listeners" configuration cannot contain broker configuration when the node is a broker-only node
		var nonControllerListener []string
		for _, listener := range listenerConfig {
			if !isControllerListenerEntry(listener, controllerListenerName) {
				nonControllerListener = append(nonControllerListener, listener)
			}
		}
		if err := config.Set(kafkautils.KafkaConfigListeners, nonControllerListener); err != nil {
			log.Error(err, fmt.Sprintf(kafkautils.BrokerConfigErrorMsgTemplate, kafkautils.KafkaConfigListeners))
		}
	}
}

func shouldSetZkConnect(brokerReadOnlyConfig *properties.Properties) bool {
	migrationBrokerZkConnectEnabled, found := brokerReadOnlyConfig.Get(kafkautils.MigrationBrokerZkConnectEnabled)
	return found && migrationBrokerZkConnectEnabled.Value() == configValueTrue
}

func shouldSetProcessRoles(brokerReadOnlyConfig *properties.Properties) bool {
	migrationBrokerProcessRoles, found := brokerReadOnlyConfig.Get(kafkautils.MigrationBrokerProcessRolesEnabled)
	return !found || migrationBrokerProcessRoles.Value() == configValueTrue
}

func shouldSetNodeId(brokerReadOnlyConfig *properties.Properties) bool {
	migrationBrokerNodeId, found := brokerReadOnlyConfig.Get(kafkautils.MigrationBrokerNodeIdEnabled)
	return !found || migrationBrokerNodeId.Value() == configValueTrue
}

// Returns true by default (not in migration) OR when MigrationBrokerControllerQuorumConfigEnabled is set and 'true'.
// this is to support the zk to kRaft migration
func shouldConfigureControllerQuorumForBroker(brokerReadOnlyConfig *properties.Properties) bool {
	migrationBrokerControllerQuorumConfigEnabled, found := brokerReadOnlyConfig.Get(kafkautils.MigrationBrokerControllerQuorumConfigEnabled)
	return !found || migrationBrokerControllerQuorumConfigEnabled.Value() == configValueTrue
}

// shouldUseDynamicKRaftQuorum returns true only when DynamicKRaftControllerQuorum is set
// to 'true'. It defaults to false (static quorum) when absent, so
// existing static-quorum clusters will continue to remain static.
func shouldUseDynamicKRaftQuorum(brokerReadOnlyConfig *properties.Properties) bool {
	dynamicKRaftControllerQuorum, found := brokerReadOnlyConfig.Get(kafkautils.DynamicKRaftControllerQuorum)
	return found && dynamicKRaftControllerQuorum.Value() == configValueTrue
}

func configureBrokerZKMode(brokerID int32, kafkaCluster *v1beta1.KafkaCluster, config *properties.Properties, extListenerStatuses, intListenerStatuses,
	controllerIntListenerStatuses map[string]v1beta1.ListenerStatusList, log logr.Logger) {
	if err := config.Set(kafkautils.KafkaConfigBrokerID, brokerID); err != nil {
		log.Error(err, fmt.Sprintf(kafkautils.BrokerConfigErrorMsgTemplate, kafkautils.KafkaConfigBrokerID))
	}

	// Add advertised listener configuration
	advertisedListenerConf := generateAdvertisedListenerConfig(brokerID, kafkaCluster.Spec.ListenersConfig,
		extListenerStatuses, intListenerStatuses, controllerIntListenerStatuses)
	if len(advertisedListenerConf) > 0 {
		if err := config.Set(kafkautils.KafkaConfigAdvertisedListeners, advertisedListenerConf); err != nil {
			log.Error(err, fmt.Sprintf(kafkautils.BrokerConfigErrorMsgTemplate, kafkautils.KafkaConfigAdvertisedListeners))
		}
	}

	// Add control plane listener
	cclConf := generateControlPlaneListener(kafkaCluster.Spec.ListenersConfig.InternalListeners)
	if cclConf != "" {
		if err := config.Set(kafkautils.KafkaConfigControlPlaneListener, cclConf); err != nil {
			log.Error(err, fmt.Sprintf(kafkautils.BrokerConfigErrorMsgTemplate, kafkautils.KafkaConfigControlPlaneListener))
		}
	}

	// Add Zookeeper configuration
	if err := config.Set(kafkautils.KafkaConfigZooKeeperConnect, zookeeperutils.PrepareConnectionAddress(
		kafkaCluster.Spec.ZKAddresses, kafkaCluster.Spec.GetZkPath())); err != nil {
		log.Error(err, fmt.Sprintf(kafkautils.BrokerConfigErrorMsgTemplate, kafkautils.KafkaConfigZooKeeperConnect))
	}
}

// getEffectiveLogDirsMountPaths merges the previously configured log.dirs mount paths with the
// currently desired ones, without reordering any path that already existed in mountPathsOld.
// Kafka itself doesn't care about log.dirs ordering for partition placement, but in KRaft mode an
// unset "metadata.log.dir" defaults to log.dirs[0], so gratuitously reshuffling the list (e.g. moving
// a to-be-removed path to the end) could silently change which directory holds the metadata log.
// To avoid that, existing paths keep their original relative order - including a path being kept
// while its disk removal/rebalance is still pending - and only genuinely new paths (not present
// before) are appended at the end.
func getEffectiveLogDirsMountPaths(mountPathsOld, mountPathsNew []string, brokerID string, kafkaCluster *v1beta1.KafkaCluster) []string {
	if len(mountPathsOld) == 0 {
		return append([]string{}, mountPathsNew...)
	}

	newMountPathsSet := make(map[string]struct{}, len(mountPathsNew))
	for _, path := range mountPathsNew {
		newMountPathsSet[path] = struct{}{}
	}

	oldMountPathsSet := make(map[string]struct{}, len(mountPathsOld))
	for _, path := range mountPathsOld {
		oldMountPathsSet[path] = struct{}{}
	}

	mountPathsEffective := make([]string, 0, len(mountPathsOld)+len(mountPathsNew))

	// Keep the existing order for paths already present in the old config, whether still
	// declared or kept temporarily during a pending disk removal/rebalance.
	for _, oldPath := range mountPathsOld {
		if _, stillDeclared := newMountPathsSet[oldPath]; stillDeclared {
			mountPathsEffective = append(mountPathsEffective, oldPath)
			continue
		}

		if shouldKeepRemovedLogDirInConfig(oldPath, brokerID, kafkaCluster) {
			mountPathsEffective = append(mountPathsEffective, oldPath)
		}
	}

	// Append newly added paths (absent from the old config) at the end, in spec order.
	for _, newPath := range mountPathsNew {
		if _, alreadyPresent := oldMountPathsSet[newPath]; alreadyPresent {
			continue
		}
		mountPathsEffective = append(mountPathsEffective, newPath)
	}

	return mountPathsEffective
}

func shouldKeepRemovedLogDirInConfig(logDirPath, brokerID string, kafkaCluster *v1beta1.KafkaCluster) bool {
	if kafkaCluster == nil {
		return false
	}

	brokerState, found := kafkaCluster.Status.BrokersState[brokerID]
	if !found || brokerState.GracefulActionState.VolumeStates == nil {
		return false
	}

	volumePath := strings.TrimSuffix(logDirPath, "/kafka")
	return kafkautils.KeepRemovedVolume(brokerState.GracefulActionState.VolumeStates, volumePath)
}

func desiredStorageMountPaths(storageConfigs []v1beta1.StorageConfig) map[string]struct{} {
	paths := make(map[string]struct{}, len(storageConfigs))
	for i := range storageConfigs {
		paths[storageConfigs[i].MountPath] = struct{}{}
	}
	return paths
}

func brokerMissingRetainedRemovedVolume(brokerID string, storageConfigs []v1beta1.StorageConfig, mountPathsOld []string, kafkaCluster *v1beta1.KafkaCluster) bool {
	if kafkaCluster == nil {
		return false
	}
	brokerState, found := kafkaCluster.Status.BrokersState[brokerID]
	if !found || len(brokerState.GracefulActionState.VolumeStates) == 0 {
		return false
	}
	desiredMountPaths := desiredStorageMountPaths(storageConfigs)
	for volumePath := range brokerState.GracefulActionState.VolumeStates {
		if _, desired := desiredMountPaths[volumePath]; desired {
			continue
		}
		if kafkautils.KeepRemovedVolume(brokerState.GracefulActionState.VolumeStates, volumePath) &&
			!slices.Contains(mountPathsOld, util.StorageConfigKafkaMountPath(volumePath)) {
			return true
		}
	}
	return false
}

// pvcStorageIndex returns the index from "<cluster>-<broker>-storage-<index>-<suffix>", or math.MaxInt.
func pvcStorageIndex(pvcName, clusterName string, brokerID int32) int {
	rest, ok := strings.CutPrefix(pvcName, fmt.Sprintf("%s-%d-storage-", clusterName, brokerID))
	if !ok {
		return math.MaxInt
	}
	index, _, _ := strings.Cut(rest, "-")
	if idx, err := strconv.Atoi(index); err == nil && idx >= 0 {
		return idx
	}
	return math.MaxInt
}

func (r *Reconciler) getLogDirsMountPathsFromBrokerPVCs(ctx context.Context, brokerID int32, storageConfigs []v1beta1.StorageConfig) ([]string, error) {
	brokerIDStr := strconv.Itoa(int(brokerID))
	pvcList := &corev1.PersistentVolumeClaimList{}
	matchingLabels := client.MatchingLabels(
		apiutil.MergeLabels(
			apiutil.LabelsForKafka(r.KafkaCluster.Name),
			map[string]string{v1beta1.BrokerIdLabelKey: brokerIDStr},
		),
	)
	if err := r.List(ctx, pvcList, client.InNamespace(r.KafkaCluster.Namespace), matchingLabels); err != nil {
		return nil, err
	}

	desiredMountPaths := desiredStorageMountPaths(storageConfigs)
	var volumeStates map[string]v1beta1.VolumeState
	if brokerState, ok := r.KafkaCluster.Status.BrokersState[brokerIDStr]; ok {
		volumeStates = brokerState.GracefulActionState.VolumeStates
	}

	pvcs := slices.DeleteFunc(kafkautils.FilterClusterDataPVCs(pvcList.Items, r.KafkaCluster), func(pvc corev1.PersistentVolumeClaim) bool {
		mountPath := pvc.GetAnnotations()[kafkautils.MountPathAnnotationKey]
		_, desired := desiredMountPaths[mountPath]
		return !desired && !kafkautils.KeepRemovedVolume(volumeStates, mountPath)
	})
	// Creation order reflects the order in which log.dirs grew (KRaft defaults metadata.log.dir to log.dirs[0]);
	// the storage index only breaks ties within one batch because indices are reused after disk removal.
	slices.SortFunc(pvcs, func(a, b corev1.PersistentVolumeClaim) int {
		return cmp.Or(
			a.CreationTimestamp.Compare(b.CreationTimestamp.Time),
			cmp.Compare(pvcStorageIndex(a.Name, r.KafkaCluster.Name, brokerID), pvcStorageIndex(b.Name, r.KafkaCluster.Name, brokerID)),
			cmp.Compare(a.Name, b.Name),
		)
	})

	mountPaths := make([]string, 0, len(pvcs))
	for i := range pvcs {
		mountPath := util.StorageConfigKafkaMountPath(pvcs[i].GetAnnotations()[kafkautils.MountPathAnnotationKey])
		if !slices.Contains(mountPaths, mountPath) {
			mountPaths = append(mountPaths, mountPath)
		}
	}
	return mountPaths, nil
}

func generateSuperUsers(users []string) (suStrings []string) {
	suStrings = make([]string, 0)
	for _, x := range users {
		suStrings = append(suStrings, fmt.Sprintf("User:%s", x))
	}
	return
}

func (r *Reconciler) configMap(broker v1beta1.Broker, brokerConfig *v1beta1.BrokerConfig, quorumVoters, quorumBootstrapServers []string,
	extListenerStatuses, intListenerStatuses, controllerIntListenerStatuses map[string]v1beta1.ListenerStatusList,
	serverPasses map[string]string, clientPass string, superUsers []string, log logr.Logger) (*corev1.ConfigMap, error) {
	brokerConfigData, err := r.generateBrokerConfig(broker, brokerConfig, quorumVoters, quorumBootstrapServers, extListenerStatuses,
		intListenerStatuses, controllerIntListenerStatuses, serverPasses, clientPass, superUsers, log)
	if err != nil {
		return nil, err
	}
	brokerConf := &corev1.ConfigMap{
		ObjectMeta: templates.ObjectMeta(
			fmt.Sprintf(brokerConfigTemplate+"-"+"%d", r.KafkaCluster.Name, broker.Id), //nolint:goconst
			apiutil.MergeLabels(
				apiutil.LabelsForKafka(r.KafkaCluster.Name),
				map[string]string{v1beta1.BrokerIdLabelKey: fmt.Sprintf("%d", broker.Id)},
			),
			r.KafkaCluster,
		),
		Data: map[string]string{kafkautils.ConfigPropertyName: brokerConfigData},
	}
	if brokerConfig.Log4jConfig != "" {
		brokerConf.Data["log4j.properties"] = brokerConfig.Log4jConfig
	}
	return brokerConf, nil
}

func generateAdvertisedListenerConfig(id int32, l v1beta1.ListenersConfig,
	extListenerStatuses, intListenerStatuses, controllerIntListenerStatuses map[string]v1beta1.ListenerStatusList) []string {
	externalListenerConfig := make([]string, 0, len(l.ExternalListeners))
	internalListenerConfig := make([]string, 0, len(l.InternalListeners))

	externalListenerConfig = appendListenerConfigs(externalListenerConfig, id, extListenerStatuses)
	internalListenerConfig = appendListenerConfigs(internalListenerConfig, id, intListenerStatuses)
	internalListenerConfig = appendListenerConfigs(internalListenerConfig, id, controllerIntListenerStatuses)

	return append(externalListenerConfig, internalListenerConfig...)
}

func appendListenerConfigs(advertisedListenerConfig []string, id int32,
	listenerStatusList map[string]v1beta1.ListenerStatusList) []string {
	for listenerName, statuses := range listenerStatusList {
		for _, status := range statuses {
			if status.Name == fmt.Sprintf("broker-"+"%d", id) {
				advertisedListenerConfig = append(advertisedListenerConfig,
					fmt.Sprintf("%s://%s", strings.ToUpper(listenerName), status.Address))
				break
			}
		}
	}
	//We have to sort this since we are using map to store listener statuses
	sort.Strings(advertisedListenerConfig)
	return advertisedListenerConfig
}

func parseBrokerConfigMap(configMap *corev1.ConfigMap) (*properties.Properties, error) {
	if configMap == nil {
		return nil, nil
	}
	return properties.NewFromString(configMap.Data[kafkautils.ConfigPropertyName])
}

func mountPathsFromBrokerConfig(brokerConfigProperties *properties.Properties) []string {
	if brokerConfigProperties == nil {
		return nil
	}
	brokerLogDirProperty, found := brokerConfigProperties.Get(kafkautils.KafkaConfigBrokerLogDirectory)
	if !found || brokerLogDirProperty.Value() == "" {
		return nil
	}
	return strings.Split(brokerLogDirProperty.Value(), ",")
}

func getMountPathsFromBrokerConfigMap(configMap *corev1.ConfigMap) ([]string, error) {
	brokerConfigProperties, err := parseBrokerConfigMap(configMap)
	if err != nil {
		return nil, err
	}
	return mountPathsFromBrokerConfig(brokerConfigProperties), nil
}

// headlessServiceEnabledFromBrokerConfig derives a leaving broker's addressing mode from its
// retained ConfigMap's advertised.listeners instead of the current cluster spec, because the
// ConfigMap is kept unchanged across downscale recovery and the restored Pod and Service must
// match the DNS name the broker still advertises even if spec.headlessServiceEnabled changed.
func headlessServiceEnabledFromBrokerConfig(cluster *v1beta1.KafkaCluster, brokerID int32, brokerConfigProperties *properties.Properties) bool {
	if brokerConfigProperties == nil {
		return cluster.Spec.HeadlessServiceEnabled
	}
	prop, found := brokerConfigProperties.Get(kafkautils.KafkaConfigAdvertisedListeners)
	if !found {
		return cluster.Spec.HeadlessServiceEnabled
	}

	brokerHost := brokerHostName(cluster.Name, brokerID)
	headlessPrefix := brokerHost + "." + fmt.Sprintf(kafkautils.HeadlessServiceTemplate, cluster.Name) + "."
	controllerHeadlessPrefix := brokerHost + "." + fmt.Sprintf(kafkautils.HeadlessControllerServiceTemplate, cluster.Name) + "."
	perBrokerServicePrefix := fmt.Sprintf("%s.%s.svc.", brokerHost, cluster.Namespace)

	for _, listener := range strings.Split(prop.Value(), ",") {
		_, hostPort, ok := strings.Cut(strings.TrimSpace(listener), "://")
		if !ok {
			continue
		}
		if strings.HasPrefix(hostPort, perBrokerServicePrefix) {
			return false
		}
		if strings.HasPrefix(hostPort, headlessPrefix) || strings.HasPrefix(hostPort, controllerHeadlessPrefix) {
			return true
		}
	}
	return cluster.Spec.HeadlessServiceEnabled
}

// dynamicKRaftQuorumFromBrokerConfig reports whether a retained broker ConfigMap was generated
// for a dynamic KRaft controller quorum. generateBrokerConfig strips the operator-only
// DynamicKRaftControllerQuorum flag and renders controller.quorum.bootstrap.servers instead of
// controller.quorum.voters.
func dynamicKRaftQuorumFromBrokerConfig(brokerConfigProperties *properties.Properties) bool {
	if brokerConfigProperties == nil {
		return false
	}
	if voters, found := brokerConfigProperties.Get(kafkautils.KafkaConfigControllerQuorumVoters); found && strings.TrimSpace(voters.Value()) != "" {
		return false
	}
	prop, found := brokerConfigProperties.Get(kafkautils.KafkaConfigControllerQuorumBootstrapServers)
	return found && strings.TrimSpace(prop.Value()) != ""
}

func generateStorageConfig(sConfig []v1beta1.StorageConfig) []string {
	mountPaths := make([]string, 0, len(sConfig))
	for _, storage := range sConfig {
		mountPaths = append(mountPaths, util.StorageConfigKafkaMountPath(storage.MountPath))
	}
	return mountPaths
}

func generateControlPlaneListener(iListeners []v1beta1.InternalListenerConfig) string {
	controlPlaneListener := ""

	for _, iListener := range iListeners {
		if iListener.UsedForControllerCommunication {
			controlPlaneListener = strings.ToUpper(iListener.Name)
		}
	}

	return controlPlaneListener
}

// isControllerListenerEntry reports whether a "listeners" entry (formatted as "NAME://:PORT")
// belongs to the controller listener identified by controllerListenerName.
// It compares the listener NAME segment exactly rather than by string prefix, avoiding both
// the panic risk of slicing a shorter listener string and false matches when one listener name
// is a prefix of another (e.g. "CONTROLLER" vs "CONTROLLER-EXTERNAL"). Returns false when
// controllerListenerName is empty so that an unset controller listener never matches.
func isControllerListenerEntry(listenerEntry, controllerListenerName string) bool {
	if controllerListenerName == "" {
		return false
	}
	name, _, _ := strings.Cut(listenerEntry, "://")
	return strings.EqualFold(name, controllerListenerName)
}

func generateListenerSpecificConfig(kcs *v1beta1.KafkaClusterSpec, serverPasses map[string]string, log logr.Logger) (*properties.Properties, map[int32]*properties.Properties, []string) {
	config := properties.NewProperties()
	brokerConfigs := make(map[int32]*properties.Properties)

	l := kcs.ListenersConfig
	//r := kcs.ReadOnlyConfig

	interBrokerListenerName, securityProtocolMapConfig, listenerConfig, internalListenerSSLConfig, externalListenerSSLConfig := getListenerSpecificConfig(&l, serverPasses, log)

	for k, v := range internalListenerSSLConfig {
		if err := config.Set(k, v); err != nil {
			log.Error(err, fmt.Sprintf("setting '%s' parameter in broker configuration resulted an error", k))
		}
	}

	for k, v := range externalListenerSSLConfig {
		if err := config.Set(k, v); err != nil {
			log.Error(err, fmt.Sprintf("setting '%s' parameter in broker configuration resulted an error", k))
		}
	}

	if err := config.Set(kafkautils.KafkaConfigListenerSecurityProtocolMap, securityProtocolMapConfig); err != nil {
		log.Error(err, fmt.Sprintf("setting '%s' parameter in broker configuration resulted an error", kafkautils.KafkaConfigListenerSecurityProtocolMap))
	}

	for _, broker := range kcs.Brokers {
		brokerConfig := properties.NewProperties()
		brokerID := broker.Id

		b := broker.ReadOnlyConfig
		krb := kcs.ReadOnlyConfig

		trimmedConfig := strings.TrimSpace(b) + strings.TrimSpace(krb)

		if !strings.Contains(trimmedConfig, kafkautils.KafkaConfigSecurityInterBrokerProtocol+"=") {
			if err := brokerConfig.Set(kafkautils.KafkaConfigInterBrokerListenerName, interBrokerListenerName); err != nil {
				log.Error(err, fmt.Sprintf("setting '%s' parameter in broker configuration resulted in an error",
					kafkautils.KafkaConfigInterBrokerListenerName))
			}
		}

		brokerConfigs[brokerID] = brokerConfig
	}

	if err := config.Set(kafkautils.KafkaConfigListeners, listenerConfig); err != nil {
		log.Error(err, fmt.Sprintf("setting '%s' parameter in broker configuration resulted an error", kafkautils.KafkaConfigListeners))
	}

	return config, brokerConfigs, listenerConfig
}

func getListenerSpecificConfig(l *v1beta1.ListenersConfig, serverPasses map[string]string, log logr.Logger) (string, []string, []string, map[string]string, map[string]string) {
	var (
		interBrokerListenerName   string
		securityProtocolMapConfig []string
		listenerConfig            []string
		internalListenerSSLConfig map[string]string
		externalListenerSSLConfig map[string]string
	)

	internalListenerSSLConfig = make(map[string]string)
	externalListenerSSLConfig = make(map[string]string)

	for _, eListener := range l.ExternalListeners {
		upperedListenerType := eListener.Type.ToUpperString()
		upperedListenerName := strings.ToUpper(eListener.Name)
		securityProtocolMapConfig = append(securityProtocolMapConfig, fmt.Sprintf("%s:%s", upperedListenerName, upperedListenerType))
		listenerConfig = append(listenerConfig, fmt.Sprintf("%s://:%d", upperedListenerName, eListener.ContainerPort))
		// Add external listeners SSL configuration
		if eListener.Type == v1beta1.SecurityProtocolSSL {
			maps.Copy(externalListenerSSLConfig, generateListenerSSLConfig(eListener.Name, eListener.SSLClientAuth, serverPasses[eListener.Name]))
		}
	}

	for _, iListener := range l.InternalListeners {
		if iListener.UsedForInnerBrokerCommunication {
			if interBrokerListenerName == "" {
				interBrokerListenerName = strings.ToUpper(iListener.Name)
			} else {
				log.Error(errors.New("inter broker listener name already set"), "config error")
			}
		}
		upperedListenerType := iListener.Type.ToUpperString()
		upperedListenerName := strings.ToUpper(iListener.Name)
		securityProtocolMapConfig = append(securityProtocolMapConfig, fmt.Sprintf("%s:%s", upperedListenerName, upperedListenerType))
		listenerConfig = append(listenerConfig, fmt.Sprintf("%s://:%d", upperedListenerName, iListener.ContainerPort))

		// Add internal listeners SSL configuration
		if iListener.Type == v1beta1.SecurityProtocolSSL {
			maps.Copy(internalListenerSSLConfig, generateListenerSSLConfig(iListener.Name, iListener.SSLClientAuth, serverPasses[iListener.Name]))
		}
	}

	return interBrokerListenerName, securityProtocolMapConfig, listenerConfig, internalListenerSSLConfig, externalListenerSSLConfig
}

func generateListenerSSLConfig(name string, sslClientAuth v1beta1.SSLClientAuthentication, password string) map[string]string {
	var listenerSSLConfig map[string]string
	namedKeystorePath := fmt.Sprintf(listenerServerKeyStorePathTemplate, serverKeystorePath, name)
	keyStoreType := "JKS"
	keyStoreLoc := namedKeystorePath + "/" + v1alpha1.TLSJKSKeyStore
	trustStoreType := "JKS"
	trustStoreLoc := namedKeystorePath + "/" + v1alpha1.TLSJKSTrustStore

	listenerSSLConfig = map[string]string{
		fmt.Sprintf("%s.%s.%s", kafkautils.KafkaConfigListenerName, name, kafkautils.KafkaConfigSSLKeyStoreLocation):   keyStoreLoc,
		fmt.Sprintf("%s.%s.%s", kafkautils.KafkaConfigListenerName, name, kafkautils.KafkaConfigSSLTrustStoreLocation): trustStoreLoc,
		fmt.Sprintf("%s.%s.%s", kafkautils.KafkaConfigListenerName, name, kafkautils.KafkaConfigSSLKeystoreType):       keyStoreType,
		fmt.Sprintf("%s.%s.%s", kafkautils.KafkaConfigListenerName, name, kafkautils.KafkaConfigSSLTrustStoreType):     trustStoreType,
		fmt.Sprintf("%s.%s.%s", kafkautils.KafkaConfigListenerName, name, kafkautils.KafkaConfigSSLTrustStorePassword): password,
		fmt.Sprintf("%s.%s.%s", kafkautils.KafkaConfigListenerName, name, kafkautils.KafkaConfigSSLKeyStorePassword):   password,
	}

	// enable 2-way SSL authentication if SSL is enabled but this field is not provided in the listener config
	if sslClientAuth == "" {
		listenerSSLConfig[fmt.Sprintf("%s.%s.%s", kafkautils.KafkaConfigListenerName, name, kafkautils.KafkaConfigSSLClientAuth)] = string(v1beta1.SSLClientAuthRequired)
	} else {
		listenerSSLConfig[fmt.Sprintf("%s.%s.%s", kafkautils.KafkaConfigListenerName, name, kafkautils.KafkaConfigSSLClientAuth)] = string(sslClientAuth)
	}

	return listenerSSLConfig
}

// mergeSuperUsersPropertyValue merges the target and source super.users property value, and returns it as string.
// It returns empty string when there were no updates or any of the super.users property value was empty.
func mergeSuperUsersPropertyValue(source *properties.Properties, target *properties.Properties) string {
	sourceVal, foundSource := source.Get(kafkautils.KafkaConfigSuperUsers)
	if !foundSource || sourceVal.IsEmpty() {
		return ""
	}
	targetVal, foundTarget := target.Get(kafkautils.KafkaConfigSuperUsers)
	if !foundTarget || targetVal.IsEmpty() {
		return ""
	}

	sourceSuperUsers := strings.Split(sourceVal.Value(), ";")
	targetSuperUsers := strings.Split(targetVal.Value(), ";")

	inserted := false
	for _, sourceSuperUser := range sourceSuperUsers {
		found := false
		for _, targetSuperUser := range targetSuperUsers {
			if sourceSuperUser == targetSuperUser {
				found = true
				break
			}
		}

		if !found {
			inserted = true
			targetSuperUsers = append(targetSuperUsers, sourceSuperUser)
		}
	}

	if inserted {
		return strings.Join(targetSuperUsers, ";")
	}

	return ""
}

func (r Reconciler) generateBrokerConfig(broker v1beta1.Broker, brokerConfig *v1beta1.BrokerConfig, quorumVoters, quorumBootstrapServers []string,
	extListenerStatuses, intListenerStatuses, controllerIntListenerStatuses map[string]v1beta1.ListenerStatusList,
	serverPasses map[string]string, clientPass string, superUsers []string, log logr.Logger) (string, error) {
	finalBrokerConfig := getBrokerReadOnlyConfig(broker, r.KafkaCluster, log)

	// Get operator generated configuration
	opGenConf, err := r.getConfigProperties(brokerConfig, broker, quorumVoters, quorumBootstrapServers, extListenerStatuses, intListenerStatuses,
		controllerIntListenerStatuses, serverPasses, clientPass, superUsers, log)
	if err != nil {
		return "", err
	}

	// Merge operator generated configuration to the final one
	if opGenConf != nil {
		// When there is custom super.users configuration we merge its value with the Koperator generated one
		// to avoid overwrite that happens when the finalBrokerConfig.Merge(opGenConf) is called.
		if suMerged := mergeSuperUsersPropertyValue(finalBrokerConfig, opGenConf); suMerged != "" {
			// Setting string value for a property is not going to run into error, also we don't return error in this function
			//nolint:errcheck
			opGenConf.Set(kafkautils.KafkaConfigSuperUsers, suMerged)
		}
		finalBrokerConfig.Merge(opGenConf)
	}

	// Remove the migration broker configuration since its only used as flags to derive other configs
	finalBrokerConfig.Delete(kafkautils.MigrationBrokerControllerQuorumConfigEnabled)
	finalBrokerConfig.Delete(kafkautils.MigrationBrokerProcessRolesEnabled)
	finalBrokerConfig.Delete(kafkautils.MigrationBrokerNodeIdEnabled)
	finalBrokerConfig.Delete(kafkautils.MigrationBrokerZkConnectEnabled)
	finalBrokerConfig.Delete(kafkautils.DynamicKRaftControllerQuorum)

	finalBrokerConfig.Sort()

	return finalBrokerConfig.String(), nil
}

// TODO move this into api in the future (adamantal)
func getBrokerReadOnlyConfig(broker v1beta1.Broker, kafkaCluster *v1beta1.KafkaCluster, log logr.Logger) *properties.Properties {
	// Parse cluster-wide readonly configuration
	finalBrokerConfig, err := properties.NewFromString(kafkaCluster.Spec.ReadOnlyConfig)
	if err != nil {
		log.Error(err, "failed to parse readonly cluster configuration")
	}

	// Parse readonly broker configuration
	parsedReadOnlyBrokerConfig, err := properties.NewFromString(broker.ReadOnlyConfig)
	if err != nil {
		log.Error(err, fmt.Sprintf("failed to parse readonly broker configuration for broker with id: %d", broker.Id))
	}

	// Merge cluster-wide configuration into broker-level configuration
	if parsedReadOnlyBrokerConfig != nil {
		finalBrokerConfig.Merge(parsedReadOnlyBrokerConfig)
	}

	// The order is: the broker's own config, the recorded rack, the cluster-wide config.
	ownRack := false
	if parsedReadOnlyBrokerConfig != nil {
		_, ownRack = parsedReadOnlyBrokerConfig.Get(k8sutil.BrokerRackProperty)
	}
	if !ownRack {
		if rack, recorded := rackFromStatus(kafkaCluster, broker.Id); recorded {
			// Setting a string value cannot fail.
			//nolint:errcheck
			finalBrokerConfig.Set(k8sutil.BrokerRackProperty, rack)
		}
	}

	return finalBrokerConfig
}

// rackFromStatus returns the rack that was recorded for the broker, if rack awareness is on.
func rackFromStatus(kafkaCluster *v1beta1.KafkaCluster, brokerID int32) (string, bool) {
	if kafkaCluster.Spec.RackAwareness == nil {
		return "", false
	}
	state := kafkaCluster.Status.BrokersState[strconv.Itoa(int(brokerID))].RackAwarenessState
	if !k8sutil.IsRackRecorded(state) {
		return "", false
	}
	recorded, err := properties.NewFromString(string(state))
	if err != nil {
		return "", false
	}
	rack, found := recorded.Get(k8sutil.BrokerRackProperty)
	if !found {
		return "", false
	}
	return rack.Value(), true
}
