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
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"emperror.dev/errors"
	ccTypes "github.com/banzaicloud/go-cruise-control/pkg/types"
	"github.com/go-logr/logr"
	"golang.org/x/exp/slices"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	properties "github.com/banzaicloud/koperator/properties/pkg"

	apiutil "github.com/banzaicloud/koperator/api/util"

	"github.com/banzaicloud/k8s-objectmatcher/patch"

	"github.com/banzaicloud/koperator/api/v1alpha1"
	banzaiv1beta1 "github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	"github.com/banzaicloud/koperator/pkg/jmxextractor"
	"github.com/banzaicloud/koperator/pkg/k8sutil"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	"github.com/banzaicloud/koperator/pkg/pki"
	"github.com/banzaicloud/koperator/pkg/resources"
	"github.com/banzaicloud/koperator/pkg/resources/templates"
	"github.com/banzaicloud/koperator/pkg/scale"
	"github.com/banzaicloud/koperator/pkg/util"
	certutil "github.com/banzaicloud/koperator/pkg/util/cert"
	contourutils "github.com/banzaicloud/koperator/pkg/util/contour"
	envoyutils "github.com/banzaicloud/koperator/pkg/util/envoy"
	kafkautils "github.com/banzaicloud/koperator/pkg/util/kafka"
	pkicommon "github.com/banzaicloud/koperator/pkg/util/pki"
)

// brokerReconcilePriority lower value represents higher priority for a broker to be reconciled
type brokerReconcilePriority int

const (
	componentName         = "kafka"
	brokerConfigTemplate  = "%s-config"
	brokerStorageTemplate = "%s-%d-storage-%d-"

	brokerConfigMapVolumeMount = "broker-config"
	kafkaDataVolumeMount       = "kafka-data"

	serverKeystorePath   = "/var/run/secrets/java.io/keystores/server"
	clientKeystoreVolume = "client-ks-files"
	clientKeystorePath   = "/var/run/secrets/java.io/keystores/client"

	listenerSSLCertVolumeNameTemplate  = "listener-%s-certs"
	listenerServerKeyStorePathTemplate = "%s/%s"

	jmxVolumePath      = "/opt/jmx-exporter/"
	jmxVolumeName      = "jmx-jar-data"
	MetricsHealthCheck = "/-/healthy"
	MetricsPort        = 9020

	metricsPortName                     = "metrics"
	clusterIDEnvVarName                 = "CLUSTER_ID"
	kraftStorageFormatFlagEnvVarName    = "KRAFT_STORAGE_FORMAT_FLAG"
	kraftEnforceDynamicQuorumEnvVarName = "KRAFT_ENFORCE_DYNAMIC_QUORUM"
	extensionsVolumeName                = "extensions"
	mountPathAnnotationKey              = "mountPath"
	configValueTrue                     = "true"

	// missingBrokerDownScaleRunningPriority the priority is used  for missing brokers where there is an incomplete downscale operation
	missingBrokerDownScaleRunningPriority brokerReconcilePriority = iota
	// newBrokerReconcilePriority the priority used  for brokers that were just added to the cluster used to define its priority in the reconciliation order
	newBrokerReconcilePriority
	// missingBrokerReconcilePriority the priority used for missing brokers used to define its priority in the reconciliation order
	missingBrokerReconcilePriority
	// nonControllerBrokerReconcilePriority the priority used for running non-controller brokers used to define its priority in the reconciliation order
	nonControllerBrokerReconcilePriority
	// controllerBrokerReconcilePriority the priority used for controller broker used to define its priority in the reconciliation order
	controllerBrokerReconcilePriority
)

// Reconciler implements the Component Reconciler
type Reconciler struct {
	resources.Reconciler
	kafkaClientProvider        kafkaclient.Provider
	CruiseControlScalerFactory func(ctx context.Context, kafkaCluster *banzaiv1beta1.KafkaCluster) (scale.CruiseControlScaler, error)
}

// New creates a new reconciler for Kafka
func New(client client.Client, directClient client.Reader, cluster *banzaiv1beta1.KafkaCluster, kafkaClientProvider kafkaclient.Provider) *Reconciler {
	return &Reconciler{
		Reconciler: resources.Reconciler{
			Client:       client,
			DirectClient: directClient,
			KafkaCluster: cluster,
		},
		kafkaClientProvider:        kafkaClientProvider,
		CruiseControlScalerFactory: scale.ScaleFactoryFn(),
	}
}

func getBrokerAzMap(cluster *banzaiv1beta1.KafkaCluster) map[int32]string {
	brokerAzMap := make(map[int32]string)
	for _, broker := range cluster.Spec.Brokers {
		readOnlyConfigs, err := properties.NewFromString(broker.ReadOnlyConfig)
		if err == nil {
			brokerRack, brokerRackConfigFound := readOnlyConfigs.Get("broker.rack")
			if brokerRackConfigFound {
				brokerAzMap[broker.Id] = brokerRack.Value()
			}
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

func getCreatedPvcForBroker(
	ctx context.Context,
	c client.Reader,
	volumeStates map[string]banzaiv1beta1.VolumeState,
	brokerID int32,
	storageConfigs []banzaiv1beta1.StorageConfig,
	namespace, crName string) ([]corev1.PersistentVolumeClaim, error) {
	foundPvcList := &corev1.PersistentVolumeClaimList{}
	matchingLabels := client.MatchingLabels(
		apiutil.MergeLabels(
			apiutil.LabelsForKafka(crName),
			map[string]string{banzaiv1beta1.BrokerIdLabelKey: fmt.Sprintf("%d", brokerID)},
		),
	)
	err := c.List(ctx, foundPvcList, client.ListOption(client.InNamespace(namespace)), client.ListOption(matchingLabels))
	if err != nil {
		return nil, err
	}

	var missing []string
	for i := range storageConfigs {
		if storageConfigs[i].PvcSpec == nil {
			continue
		}

		found := false
		for j := range foundPvcList.Items {
			if storageConfigs[i].MountPath == foundPvcList.Items[j].GetAnnotations()[mountPathAnnotationKey] {
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, storageConfigs[i].MountPath)
		}
	}
	if len(missing) > 0 {
		return nil, errors.NewWithDetails("broker mount paths missing persistent volume claim",
			banzaiv1beta1.BrokerIdLabelKey, brokerID, "mount paths", missing)
	}

	// Only mount the disks the broker currently wants. A PVC for a disk that was removed from the
	// broker's storage config is included only while its removal is still in progress (keepRemovedVolume),
	// so Cruise Control can finish draining it. Once removal is confirmed succeeded — or its volume state
	// has been cleared — that PVC is about to be (or already has been) deleted by the disk-removal
	// reconciler, so it MUST NOT be baked into a (re)created broker pod: doing so leaves the pod
	// referencing a PVC that then disappears, wedging it in Pending ("persistentvolumeclaim ... not found")
	// indefinitely. This keeps the pod's mounted PVCs consistent with the ConfigMap's log.dirs
	// (both go through the shared keepRemovedVolume predicate).
	desiredMountPaths := make(map[string]struct{}, len(storageConfigs))
	for i := range storageConfigs {
		desiredMountPaths[storageConfigs[i].MountPath] = struct{}{}
	}
	brokerPvcs := make([]corev1.PersistentVolumeClaim, 0, len(foundPvcList.Items))
	for i := range foundPvcList.Items {
		mountPath := foundPvcList.Items[i].GetAnnotations()[mountPathAnnotationKey]
		if _, desired := desiredMountPaths[mountPath]; desired || kafkautils.KeepRemovedVolume(volumeStates, mountPath) {
			brokerPvcs = append(brokerPvcs, foundPvcList.Items[i])
		}
	}

	sort.Slice(brokerPvcs, func(i, j int) bool {
		return brokerPvcs[i].Name < brokerPvcs[j].Name
	})
	return brokerPvcs, nil
}

func getLoadBalancerIP(foundLBService *corev1.Service) (string, error) {
	if len(foundLBService.Status.LoadBalancer.Ingress) == 0 {
		return "", errorfactory.New(errorfactory.ResourceNotReady{}, errors.New("loadbalancer ingress is not created waiting"), "trying")
	}

	if foundLBService.Status.LoadBalancer.Ingress[0].Hostname == "" && foundLBService.Status.LoadBalancer.Ingress[0].IP == "" {
		return "", errorfactory.New(errorfactory.LoadBalancerIPNotReady{}, errors.New("loadbalancer hostname and IP has not been created yet - waiting"), "trying")
	}
	var loadBalancerExternalAddress string
	if foundLBService.Status.LoadBalancer.Ingress[0].Hostname == "" {
		loadBalancerExternalAddress = foundLBService.Status.LoadBalancer.Ingress[0].IP
	} else {
		loadBalancerExternalAddress = foundLBService.Status.LoadBalancer.Ingress[0].Hostname
	}
	return loadBalancerExternalAddress, nil
}

// Reconcile implements the reconcile logic for Kafka
//
//gocyclo:ignore
//nolint:funlen
func (r *Reconciler) Reconcile(log logr.Logger) error {
	log = log.WithValues("component", componentName, "clusterName", r.KafkaCluster.Name, "clusterNamespace", r.KafkaCluster.Namespace)

	log.V(1).Info("Reconciling")

	log.V(1).Info("broker rack map", "kafkaBrokerAvailabilityZoneMap", getBrokerAzMap(r.KafkaCluster))

	ctx := context.Background()
	if err := k8sutil.UpdateBrokerConfigurationBackup(r.Client, r.KafkaCluster); err != nil {
		log.Error(err, "failed to update broker configuration backup")
	}

	if r.KafkaCluster.Spec.HeadlessServiceEnabled {
		// reconcile headless service
		headless_obj := r.headlessService()
		err := k8sutil.Reconcile(log, r.Client, headless_obj, r.KafkaCluster)
		if err != nil {
			return errors.WrapIfWithDetails(err, "failed to reconcile resource", "resource", headless_obj.GetObjectKind().GroupVersionKind())
		}

		// reconcile controller headless service
		if r.KafkaCluster.Spec.KRaftMode {
			headless_controller_obj := r.headlessControllerService()
			err = k8sutil.Reconcile(log, r.Client, headless_controller_obj, r.KafkaCluster)
			if err != nil {
				return errors.WrapIfWithDetails(err, "failed to reconcile resource", "resource", headless_controller_obj.GetObjectKind().GroupVersionKind())
			}
		}
	} else {
		// reconcile all-broker service
		o := r.allBrokerService()
		err := k8sutil.Reconcile(log, r.Client, o, r.KafkaCluster)
		if err != nil {
			return errors.WrapIfWithDetails(err, "failed to reconcile resource", "resource", o.GetObjectKind().GroupVersionKind())
		}
	}

	// Handle PDB for brokers
	if r.KafkaCluster.Spec.DisruptionBudget.Create {
		o, err := r.podDisruptionBudgetBrokers(log)
		if err != nil {
			return errors.WrapIfWithDetails(err, "failed to compute podDisruptionBudget for brokers")
		}
		err = k8sutil.Reconcile(log, r.Client, o, r.KafkaCluster)
		if err != nil {
			return errors.WrapIfWithDetails(err, "failed to reconcile resource", "resource", o.GetObjectKind().GroupVersionKind())
		}
		// Handle PDB for controllers (KRaft only)
		if r.KafkaCluster.Spec.KRaftMode {
			o, err := r.podDisruptionBudgetControllers(log)
			if err != nil {
				return errors.WrapIfWithDetails(err, "failed to compute podDisruptionBudget for controllers")
			}
			err = k8sutil.Reconcile(log, r.Client, o, r.KafkaCluster)
			if err != nil {
				return errors.WrapIfWithDetails(err, "failed to reconcile resource", "resource", o.GetObjectKind().GroupVersionKind())
			}
		}
	}

	// Handle Pod delete
	err := r.reconcileKafkaPodDelete(ctx, log)
	if err != nil {
		return errors.WrapIf(err, "failed to reconcile resource")
	}

	extListenerStatuses, err := r.createExternalListenerStatuses(log)
	if err != nil {
		return errors.WrapIf(err, "could not update status for external listeners")
	}
	intListenerStatuses, controllerIntListenerStatuses, err := k8sutil.CreateInternalListenerStatuses(r.KafkaCluster, extListenerStatuses)
	if err != nil {
		return errors.WrapIf(err, "failed to get listener statuses")
	}
	err = k8sutil.UpdateListenerStatuses(ctx, r.Client, r.KafkaCluster, intListenerStatuses, extListenerStatuses)
	if err != nil {
		return errors.WrapIf(err, "failed to update listener statuses")
	}

	// Setup the PKI if using SSL
	if r.KafkaCluster.Spec.ListenersConfig.SSLSecrets != nil {
		// reconcile the PKI
		if err := pki.GetPKIManager(r.Client, r.KafkaCluster, banzaiv1beta1.PKIBackendProvided).ReconcilePKI(ctx, extListenerStatuses); err != nil {
			return err
		}
	}

	// We need to grab names for servers and client in case user is enabling ACLs
	// That way we can continue to manage topics and users
	clientPass, serverPasses, superUsers, err := r.getPasswordKeysAndSuperUsers()
	if err != nil {
		return err
	}

	brokersVolumes := make(map[string][]*corev1.PersistentVolumeClaim, len(r.KafkaCluster.Spec.Brokers))
	hasControllerNodes := false
	for _, broker := range r.KafkaCluster.Spec.Brokers {
		brokerConfig, err := broker.GetBrokerConfig(r.KafkaCluster.Spec)
		if err != nil {
			return errors.WrapIf(err, "failed to reconcile resource")
		}
		hasControllerNodes = hasControllerNodes || brokerConfig.IsControllerNode()

		var brokerVolumes []*corev1.PersistentVolumeClaim
		for index, storage := range brokerConfig.StorageConfigs {
			if storage.PvcSpec == nil && storage.EmptyDir == nil {
				return errors.WrapIfWithDetails(err,
					"invalid storage config, either 'pvcSpec' or 'emptyDir` has to be set",
					banzaiv1beta1.BrokerIdLabelKey, broker.Id, mountPathAnnotationKey, storage.MountPath)
			}
			if storage.PvcSpec == nil {
				continue
			}
			o, err := r.pvc(broker.Id, index, storage, brokerConfig, r.KafkaCluster.Spec.KRaftMode)
			if err != nil {
				return errors.WrapIfWithDetails(err, "failed to generate resource", "resources", "PersistentVolumeClaim")
			}
			brokerVolumes = append(brokerVolumes, o)
		}
		if len(brokerVolumes) > 0 {
			brokersVolumes[strconv.Itoa(int(broker.Id))] = brokerVolumes
		}
	}
	var brokerPods corev1.PodList
	matchingLabels := client.MatchingLabels(apiutil.LabelsForKafka(r.KafkaCluster.Name))
	err = r.List(ctx, &brokerPods, client.ListOption(client.InNamespace(r.KafkaCluster.Namespace)), client.ListOption(matchingLabels))
	if err != nil {
		return errors.WrapIf(err, "failed to list broker pods that belong to Kafka cluster")
	}

	runningBrokers := make(map[string]struct{})
	for _, b := range brokerPods.Items {
		brokerID := b.GetLabels()[banzaiv1beta1.BrokerIdLabelKey]
		runningBrokers[brokerID] = struct{}{}
	}

	if len(brokersVolumes) > 0 {
		err := r.reconcileKafkaPvc(ctx, log, brokersVolumes, runningBrokers)
		if err != nil {
			return errors.WrapIfWithDetails(err, "failed to reconcile resource", "resources", "PersistentVolumeClaim")
		}
	}

	var pvcList corev1.PersistentVolumeClaimList
	err = r.List(ctx, &pvcList, client.ListOption(client.InNamespace(r.KafkaCluster.Namespace)), client.ListOption(matchingLabels))
	if err != nil {
		return errors.WrapIf(err, "failed to list broker pvcs that belong to Kafka cluster")
	}

	boundPersistentVolumeClaims := make(map[string]struct{})
	for _, pvc := range pvcList.Items {
		brokerID := pvc.GetLabels()[banzaiv1beta1.BrokerIdLabelKey]
		if pvc.Status.Phase == corev1.ClaimBound {
			boundPersistentVolumeClaims[brokerID] = struct{}{}
		}
	}

	controllerID, err := r.determineControllerId()
	if err != nil {
		log.Error(err, "could not find controller broker")
	}

	var quorumVoters, quorumBootstrapServers []string
	// standaloneBootstrapControllerID is the controller that formats a brand-new dynamic KRaft quorum
	// with --standalone; -1 means the quorum is not dynamic, (or it has already been
	// bootstrapped), in which case a disk-loss controller rejoins as an observer instead of forming a
	// divergent single-voter quorum.
	standaloneBootstrapControllerID := int32(-1)
	dynamicQuorum := false
	if (!r.KafkaCluster.Spec.KRaftMode || !hasControllerNodes) && r.KafkaCluster.Status.KRaftDynamicQuorumBootstrapped {
		r.KafkaCluster.Status.KRaftDynamicQuorumBootstrapped = false
		if updateErr := r.Client.Status().Update(ctx, r.KafkaCluster); updateErr != nil {
			if apierrors.IsNotFound(updateErr) {
				updateErr = r.Update(ctx, r.KafkaCluster)
			}
			if updateErr != nil {
				return errors.WrapIfWithDetails(updateErr, "could not update KRaftDynamicQuorumBootstrapped status",
					"component", componentName,
					"clusterName", r.KafkaCluster.Name,
					"clusterNamespace", r.KafkaCluster.Namespace)
			}
		}
	}

	if r.KafkaCluster.Spec.KRaftMode {
		// all broker nodes under the same Kafka cluster must use the same cluster UUID
		if r.KafkaCluster.Status.ClusterID == "" {
			// CLUSTER_ID can be overridden with ENV (e.g for migration from ZK to KRaft so it matches the value for ZK cluster)
			for _, env := range r.KafkaCluster.Spec.Envs {
				if env.Name == clusterIDEnvVarName {
					r.KafkaCluster.Status.ClusterID = env.Value
					break
				}
			}

			if r.KafkaCluster.Status.ClusterID == "" {
				r.KafkaCluster.Status.ClusterID = generateRandomClusterID()
			}

			err = r.Client.Status().Update(ctx, r.KafkaCluster)
			if apierrors.IsNotFound(err) {
				err = r.Update(ctx, r.KafkaCluster)
			}
			if err != nil {
				return errors.NewWithDetails("could not update ClusterID status",
					"component", componentName,
					"clusterName", r.KafkaCluster.Name,
					"clusterNamespace", r.KafkaCluster.Namespace)
			}
		}

		quorumVoters, err = generateQuorumVoters(r.KafkaCluster, controllerIntListenerStatuses)
		if err != nil {
			return errors.WrapIfWithDetails(err,
				"failed to generate quorum voters configuration",
				"component", componentName,
				"clusterName", r.KafkaCluster.GetName(),
				"clusterNamespace", r.KafkaCluster.GetNamespace())
		}

		quorumBootstrapServers, err = generateQuorumBootstrapServers(r.KafkaCluster, controllerIntListenerStatuses)
		if err != nil {
			return errors.WrapIfWithDetails(err,
				"failed to generate quorum bootstrap servers configuration",
				"component", componentName,
				"clusterName", r.KafkaCluster.GetName(),
				"clusterNamespace", r.KafkaCluster.GetNamespace())
		}

		// Only the lowest-ID controller bootstraps a brand-new dynamic quorum with --standalone, and only
		// until the quorum has formed (see the KRaftDynamicQuorumBootstrapped status set after the loop).
		dynamicQuorum = isDynamicKRaftControllerQuorum(r.KafkaCluster, log)
		if dynamicQuorum && !r.KafkaCluster.Status.KRaftDynamicQuorumBootstrapped {
			if minID, ok := minControllerNodeBrokerID(r.KafkaCluster.Spec); ok {
				standaloneBootstrapControllerID = minID
			}
		}

		// In KRaft mode:
		// 1. there is no way for admin client to know which node is the active controller, controllerID obtained above is just a broker ID of a random active broker (this is intentional by Kafka)
		// 2. the follower controllers replicate the data that is written to the active controller and serves as hot standbys if the active controller fails.
		//    Because the controllers now all track the latest state, controller fail-over will not require a lengthy reloading time to have all the state to transfer to the new controller
		// Therefore, by setting the controllerID to be -1 to not take the controller identity into consideration when reordering the brokers
		controllerID = -1
	}

	reorderedBrokers := reorderBrokers(runningBrokers, boundPersistentVolumeClaims, r.KafkaCluster.Spec.Brokers, r.KafkaCluster.Status.BrokersState, controllerID, log)

	var brokerConfigErr error
	brokerStatus := make(map[int32]*banzaiv1beta1.BrokerConfig)
	for _, broker := range reorderedBrokers {
		brokerConfig, err := broker.GetBrokerConfig(r.KafkaCluster.Spec)
		if err != nil {
			return errors.WrapIf(err, "failed to reconcile resource")
		}

		var configMap *corev1.ConfigMap
		if r.KafkaCluster.Spec.RackAwareness == nil {
			configMap = r.configMap(broker, brokerConfig, quorumVoters, quorumBootstrapServers, extListenerStatuses, intListenerStatuses, controllerIntListenerStatuses, serverPasses, clientPass, superUsers, log)
			err := k8sutil.Reconcile(log, r.Client, configMap, r.KafkaCluster)
			if err != nil {
				return errors.WrapIfWithDetails(err, "failed to reconcile resource", "resource", configMap.GetObjectKind().GroupVersionKind())
			}
		} else if brokerState, ok := r.KafkaCluster.Status.BrokersState[strconv.Itoa(int(broker.Id))]; ok {
			if brokerState.RackAwarenessState != "" {
				configMap = r.configMap(broker, brokerConfig, quorumVoters, quorumBootstrapServers, extListenerStatuses, intListenerStatuses, controllerIntListenerStatuses, serverPasses, clientPass, superUsers, log)
				err := k8sutil.Reconcile(log, r.Client, configMap, r.KafkaCluster)
				if err != nil {
					return errors.WrapIfWithDetails(err, "failed to reconcile resource", "resource", configMap.GetObjectKind().GroupVersionKind())
				}
			}
		}

		var brokerVolumeStates map[string]banzaiv1beta1.VolumeState
		if brokerState, ok := r.KafkaCluster.Status.BrokersState[fmt.Sprintf("%d", broker.Id)]; ok {
			brokerVolumeStates = brokerState.GracefulActionState.VolumeStates
		}
		pvcs, err := getCreatedPvcForBroker(ctx, r.Client, brokerVolumeStates, broker.Id, brokerConfig.StorageConfigs, r.KafkaCluster.Namespace, r.KafkaCluster.Name)
		if err != nil {
			return errors.WrapIfWithDetails(err, "failed to list PVC's")
		}

		if !r.KafkaCluster.Spec.HeadlessServiceEnabled {
			o := r.service(broker.Id, brokerConfig)
			err := k8sutil.Reconcile(log, r.Client, o, r.KafkaCluster)
			if err != nil {
				return errors.WrapIfWithDetails(err, "failed to reconcile resource", "resource", o.GetObjectKind().GroupVersionKind())
			}
		}
		o := r.pod(broker.Id, brokerConfig, pvcs, standaloneBootstrapControllerID, log)
		err = r.reconcileKafkaPod(log, o.(*corev1.Pod), brokerConfig)
		if err != nil {
			return err
		}
		if r.brokerNeedsVersionUpdate(broker.Id, brokerConfig) {
			brokerStatus[broker.Id] = brokerConfig
		}

		// If dynamic configs can not be set then let the loop continue to the next broker,
		// after the loop we return error. This solves that case when other brokers could get healthy,
		// but the loop exits too soon because dynamic configs can not be set.
		err = r.reconcilePerBrokerDynamicConfig(broker.Id, brokerConfig, configMap, log)
		if err != nil {
			log.Error(err, "setting dynamic configs has failed", banzaiv1beta1.BrokerIdLabelKey, broker.Id)
			brokerConfigErr = errors.Append(brokerConfigErr, err)
		}
	}

	if brokerConfigErr != nil {
		// Preserve broker readiness errors so the controller can retry at its startup interval.
		return errors.WrapIfWithDetails(brokerConfigErr, "setting dynamic configs for some brokers has failed",
			"component", componentName,
			"clusterName", r.KafkaCluster.Name,
			"clusterNamespace", r.KafkaCluster.Namespace)
	}

	// Once the dynamic KRaft quorum has formed (any controller pod reports Ready, i.e. a leader/follower
	// raft state), koperator stops emitting --standalone. After this, a controller that loses
	// its disk rejoins the existing quorum as an observer instead of bootstrapping a divergent single-voter
	// quorum (split-brain).
	if dynamicQuorum && !r.KafkaCluster.Status.KRaftDynamicQuorumBootstrapped && anyControllerPodReady(brokerPods.Items) {
		r.KafkaCluster.Status.KRaftDynamicQuorumBootstrapped = true
		if updateErr := r.Client.Status().Update(ctx, r.KafkaCluster); updateErr != nil {
			if apierrors.IsNotFound(updateErr) {
				updateErr = r.Update(ctx, r.KafkaCluster)
			}
			if updateErr != nil {
				return errors.WrapIfWithDetails(updateErr, "could not update KRaftDynamicQuorumBootstrapped status",
					"component", componentName,
					"clusterName", r.KafkaCluster.Name,
					"clusterNamespace", r.KafkaCluster.Namespace)
			}
		}
	}

	if err = r.reconcileClusterWideDynamicConfig(); err != nil {
		return err
	}

	if err := r.updateStatusWithDockerImageAndVersion(brokerStatus, log); err != nil {
		return err
	}

	// in case HeadlessServiceEnabled is changed, delete the service that was created by the previous
	// reconcile flow. The services must be deleted at the end of the reconcile flow after the new services
	// were created and broker configurations reflecting the new services otherwise the Kafka brokers
	// won't be reachable by koperator.
	//
	// A broker pod can still be running outside spec.Brokers while its removal is pending. Deletion is gated
	// on Cruise Control finishing the data migration off it.
	// That pod is not touched by the per-broker loop above, so it never gets a replacement address on the
	// other addressing scheme; its only reachable address is whichever Service this reconcile is about to
	// delete. Deleting it out from under a broker that is still alive and still needed would orphan that
	// broker from the network entirely, stalling the very Cruise Control operation the removal is waiting on.
	// Rather than reasoning about whether this particular deletion happens to be safe this time,
	// skip both service-topology transitions while any such pod exists, log it clearly, and let a later
	// reconcile retry once the pod is gone.
	if pendingBrokerID, stillPending := firstRunningBrokerOutsideSpec(runningBrokers, r.KafkaCluster.Spec.Brokers); stillPending {
		log.Info("deferring headless/non-headless service reconciliation: a broker outside spec.Brokers still has a running pod",
			"component", componentName,
			"clusterName", r.KafkaCluster.Name,
			"clusterNamespace", r.KafkaCluster.Namespace,
			"pendingBrokerId", pendingBrokerID)
	} else if r.KafkaCluster.Spec.HeadlessServiceEnabled {
		log.V(1).Info("deleting non-headless services for all of the brokers")

		if err := r.deleteNonHeadlessServices(ctx); err != nil {
			return errors.WrapIfWithDetails(err, "failed to delete non-headless services for all of the brokers",
				"component", componentName,
				"clusterName", r.KafkaCluster.Name,
				"clusterNamespace", r.KafkaCluster.Namespace)
		}
	} else {
		// delete headless service
		log.V(1).Info("deleting headless service")
		if err := r.deleteHeadlessService(); err != nil {
			return errors.WrapIfWithDetails(err, "failed to delete headless service",
				"component", componentName,
				"clusterName", r.KafkaCluster.Name,
				"clusterNamespace", r.KafkaCluster.Namespace)
		}
	}

	log.V(1).Info("Reconciled")

	return nil
}

func (r *Reconciler) reconcileKafkaPodDelete(ctx context.Context, log logr.Logger) error {
	podList := &corev1.PodList{}
	err := r.List(ctx, podList,
		client.InNamespace(r.KafkaCluster.Namespace),
		client.MatchingLabels(apiutil.LabelsForKafka(r.KafkaCluster.Name)),
	)
	if err != nil {
		return errors.WrapIf(err, "failed to reconcile resource")
	}

	brokerIDsFromSpec := make(map[string]bool, len(r.KafkaCluster.Spec.Brokers))
	for _, broker := range r.KafkaCluster.Spec.Brokers {
		brokerIDsFromSpec[strconv.Itoa(int(broker.Id))] = true
	}

	podsDeletedFromSpec := make([]corev1.Pod, 0, len(podList.Items))
	brokerIDsDeletedFromSpec := make(map[string]bool)
	for _, pod := range podList.Items {
		id, ok := pod.Labels[banzaiv1beta1.BrokerIdLabelKey]
		if !ok {
			continue
		}
		if _, ok = brokerIDsFromSpec[id]; !ok {
			brokerIDsDeletedFromSpec[id] = true
			podsDeletedFromSpec = append(podsDeletedFromSpec, pod)
		}
	}

	if len(podsDeletedFromSpec) > 0 {
		if !arePodsAlreadyDeleted(podsDeletedFromSpec, log) {
			cc, err := r.CruiseControlScalerFactory(ctx, r.KafkaCluster)
			if err != nil {
				return errorfactory.New(errorfactory.CruiseControlNotReady{}, err,
					"failed to initialize Cruise Control Scaler", "cruise control url", scale.CruiseControlURLFromKafkaCluster(r.KafkaCluster))
			}

			brokerStates := []scale.KafkaBrokerState{
				scale.KafkaBrokerNew,
				scale.KafkaBrokerAlive,
				scale.KafkaBrokerDemoted,
				scale.KafkaBrokerBadDisks,
			}

			// Note: CC will not be able to query the controller-only nodes in KRaft mode
			// therefore, there will be no GracefulDownscale for deleting a controller-only node in the Kafka cluster
			availableBrokers, err := cc.BrokersWithState(ctx, brokerStates...)
			if err != nil {
				log.Error(err, "failed to get the list of available brokers from Cruise Control")
				return errorfactory.New(errorfactory.CruiseControlNotReady{}, err,
					"failed to get the list of available brokers from Cruise Control")
			}

			brokersToUpdateInStatus := make([]string, 0, len(availableBrokers))
			for _, brokerID := range availableBrokers {
				if _, ok := brokerIDsDeletedFromSpec[brokerID]; ok {
					brokersToUpdateInStatus = append(brokersToUpdateInStatus, brokerID)
				}
			}

			if len(brokersToUpdateInStatus) == 0 {
				log.Info("no brokers found in Cruise Control which marked for deletion. No action is needed")
			} else {
				var brokersPendingGracefulDownscale []string

				for _, brokerID := range brokersToUpdateInStatus {
					if brokerState, ok := r.KafkaCluster.Status.BrokersState[brokerID]; ok {
						ccState := brokerState.GracefulActionState.CruiseControlState
						if ccState == banzaiv1beta1.GracefulUpscaleSucceeded || ccState == banzaiv1beta1.GracefulUpscaleRequired {
							brokersPendingGracefulDownscale = append(brokersPendingGracefulDownscale, brokerID)
						}
					}
				}

				if len(brokersPendingGracefulDownscale) > 0 {
					err = k8sutil.UpdateBrokerStatus(r.Client, brokersPendingGracefulDownscale, r.KafkaCluster,
						banzaiv1beta1.GracefulActionState{
							CruiseControlState: banzaiv1beta1.GracefulDownscaleRequired,
						}, log)
					if err != nil {
						return errors.WrapIfWithDetails(err, "could not update status for broker(s)", "id(s)",
							strings.Join(brokersPendingGracefulDownscale, ","))
					}
				}
			}
		}

		for _, broker := range podsDeletedFromSpec {
			broker := broker
			if broker.DeletionTimestamp != nil {
				log.Info(fmt.Sprintf("Broker %s is already on terminating state", broker.Labels[banzaiv1beta1.BrokerIdLabelKey]))
				continue
			}

			processRoles, found := broker.GetLabels()[banzaiv1beta1.ProcessRolesKey]
			// Only applicable in KRaft: a controller-only node has no corresponding Cruise Control broker,
			// so it has no graceful-downscale state to honor and can be deleted directly (this branch is skipped).
			// For every other node (broker-only, combined, or non-KRaft) we wait for the graceful downscale
			// to finish before deleting the pod.
			if !found || processRoles != banzaiv1beta1.ControllerNodeProcessRole {
				if brokerState, ok := r.KafkaCluster.Status.BrokersState[broker.Labels[banzaiv1beta1.BrokerIdLabelKey]]; ok &&
					brokerState.GracefulActionState.CruiseControlState != banzaiv1beta1.GracefulDownscaleSucceeded &&
					brokerState.GracefulActionState.CruiseControlState != banzaiv1beta1.GracefulUpscaleRequired {
					if brokerState.GracefulActionState.CruiseControlState == banzaiv1beta1.GracefulDownscaleRunning {
						log.Info("cc task is still running for broker", banzaiv1beta1.BrokerIdLabelKey, broker.Labels[banzaiv1beta1.BrokerIdLabelKey], "CruiseControlOperationReference", brokerState.GracefulActionState.CruiseControlOperationReference)
					}
					continue
				}
			}

			err = r.Delete(context.TODO(), &broker)
			if err != nil {
				return errors.WrapIfWithDetails(err, "could not delete broker", "id", broker.Labels[banzaiv1beta1.BrokerIdLabelKey])
			}
			log.Info("broker pod deleted", banzaiv1beta1.BrokerIdLabelKey, broker.Labels[banzaiv1beta1.BrokerIdLabelKey], "pod", broker.GetName())
			configMapName := fmt.Sprintf(brokerConfigTemplate+"-%s", r.KafkaCluster.Name, broker.Labels[banzaiv1beta1.BrokerIdLabelKey])
			err = r.Delete(context.TODO(), &corev1.ConfigMap{ObjectMeta: templates.ObjectMeta(configMapName, apiutil.LabelsForKafka(r.KafkaCluster.Name), r.KafkaCluster)})
			if err != nil {
				if apierrors.IsNotFound(err) {
					// can happen when broker was not fully initialized and now is deleted
					log.Info(fmt.Sprintf("ConfigMap for Broker %s not found. Continue", broker.Labels[banzaiv1beta1.BrokerIdLabelKey]))
				} else {
					return errors.WrapIfWithDetails(err, "could not delete configmap for broker", "id", broker.Labels[banzaiv1beta1.BrokerIdLabelKey])
				}
			} else {
				log.V(1).Info("configMap for broker deleted", "configMap name", configMapName, banzaiv1beta1.BrokerIdLabelKey, broker.Labels[banzaiv1beta1.BrokerIdLabelKey])
			}
			if !r.KafkaCluster.Spec.HeadlessServiceEnabled {
				serviceName := fmt.Sprintf("%s-%s", r.KafkaCluster.Name, broker.Labels[banzaiv1beta1.BrokerIdLabelKey])
				err = r.Delete(context.TODO(), &corev1.Service{ObjectMeta: templates.ObjectMeta(serviceName, apiutil.LabelsForKafka(r.KafkaCluster.Name), r.KafkaCluster)})
				if err != nil {
					if apierrors.IsNotFound(err) {
						// can happen when broker was not fully initialized and now is deleted
						log.Info(fmt.Sprintf("Service for Broker %s not found. Continue", broker.Labels[banzaiv1beta1.BrokerIdLabelKey]))
					}
					return errors.WrapIfWithDetails(err, "could not delete service for broker", "id", broker.Labels[banzaiv1beta1.BrokerIdLabelKey])
				}
				log.V(1).Info("service for broker deleted", "service name", serviceName, banzaiv1beta1.BrokerIdLabelKey, broker.Labels[banzaiv1beta1.BrokerIdLabelKey])
			}
			for _, volume := range broker.Spec.Volumes {
				if strings.HasPrefix(volume.Name, kafkaDataVolumeMount) {
					err = r.Delete(context.TODO(), &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
						Name:      volume.PersistentVolumeClaim.ClaimName,
						Namespace: r.KafkaCluster.Namespace,
					}})
					if err != nil {
						if apierrors.IsNotFound(err) {
							// can happen when broker was not fully initialized and now is deleted
							log.Info(fmt.Sprintf("PVC for Broker %s not found. Continue", broker.Labels[banzaiv1beta1.BrokerIdLabelKey]))
						}
						return errors.WrapIfWithDetails(err, "could not delete pvc for broker", "id", broker.Labels[banzaiv1beta1.BrokerIdLabelKey])
					}
					log.V(1).Info("pvc for broker deleted", "pvc name", volume.PersistentVolumeClaim.ClaimName, banzaiv1beta1.BrokerIdLabelKey, broker.Labels[banzaiv1beta1.BrokerIdLabelKey])
				}
			}
			err = k8sutil.DeleteBrokerStatus(r.Client, broker.Labels[banzaiv1beta1.BrokerIdLabelKey], r.KafkaCluster, log)
			if err != nil {
				return errors.WrapIfWithDetails(err, "could not delete status for broker", "id", broker.Labels[banzaiv1beta1.BrokerIdLabelKey])
			}
		}
	}
	return nil
}

func arePodsAlreadyDeleted(pods []corev1.Pod, log logr.Logger) bool {
	for _, broker := range pods {
		if broker.DeletionTimestamp == nil {
			return false
		}
		log.Info(fmt.Sprintf("Broker %s is already on terminating state", broker.Labels[banzaiv1beta1.BrokerIdLabelKey]))
	}
	return true
}

func (r *Reconciler) getClientPasswordKeyAndUser() (string, string, error) {
	var clientPass, CN string
	if r.KafkaCluster.Spec.IsClientSSLSecretPresent() {
		// Use that secret as default which has autogenerated for clients by us
		clientNamespacedName := types.NamespacedName{Name: fmt.Sprintf(pkicommon.BrokerControllerTemplate, r.KafkaCluster.Name), Namespace: r.KafkaCluster.Namespace}
		if r.KafkaCluster.Spec.GetClientSSLCertSecretName() != "" {
			clientNamespacedName = types.NamespacedName{Name: r.KafkaCluster.Spec.GetClientSSLCertSecretName(), Namespace: r.KafkaCluster.Namespace}
		}
		clientSecret := &corev1.Secret{}
		if err := r.Get(context.TODO(), clientNamespacedName, clientSecret); err != nil {
			if apierrors.IsNotFound(err) && r.KafkaCluster.Spec.GetClientSSLCertSecretName() == "" {
				return "", "", errorfactory.New(errorfactory.ResourceNotReady{}, err, "client secret not ready")
			}
			return "", "", errors.WrapIf(err, "failed to get client secret")
		}
		if err := certutil.CheckSSLCertSecret(clientSecret); err != nil {
			if r.KafkaCluster.Spec.GetClientSSLCertSecretName() != "" {
				return "", "", err
			}
			return "", "", errorfactory.New(errorfactory.ResourceNotReady{}, errors.Errorf("SSL JKS certificate has not generated properly yet into secret: %s", clientSecret.Name), "checking secret data fields")
		}

		tlsCert, err := certutil.ParseKeyStoreToTLSCertificate(clientSecret.Data[v1alpha1.TLSJKSKeyStore], clientSecret.Data[v1alpha1.PasswordKey])
		if err != nil {
			return "", "", errors.WrapIfWithDetails(err, "failed to decode certificate", "secretName", clientSecret.Name)
		}
		CN = tlsCert.Leaf.Subject.String()
		clientPass = string(clientSecret.Data[v1alpha1.PasswordKey])
	}
	return clientPass, CN, nil
}

func getListenerSSLCertSecret(client client.Reader, commonSpec banzaiv1beta1.CommonListenerSpec, clusterName string, clusterNamespace string) (*corev1.Secret, error) {
	// Use default SSL cert secret
	secretNamespacedName := types.NamespacedName{Name: fmt.Sprintf(pkicommon.BrokerServerCertTemplate, clusterName), Namespace: clusterNamespace}
	if commonSpec.GetServerSSLCertSecretName() != "" {
		secretNamespacedName = types.NamespacedName{Name: commonSpec.GetServerSSLCertSecretName(), Namespace: clusterNamespace}
	}
	serverSecret := &corev1.Secret{}
	if err := client.Get(context.TODO(), secretNamespacedName, serverSecret); err != nil {
		if apierrors.IsNotFound(err) && commonSpec.GetServerSSLCertSecretName() == "" {
			return nil, errorfactory.New(errorfactory.ResourceNotReady{}, err, "server secret not ready")
		}
		return nil, errors.WrapIfWithDetails(err, "failed to get server secret")
	}
	// Check secret data fields
	if err := certutil.CheckSSLCertSecret(serverSecret); err != nil {
		if commonSpec.GetServerSSLCertSecretName() != "" {
			return nil, err
		}
		return nil, errorfactory.New(errorfactory.ResourceNotReady{}, errors.Errorf("SSL JKS certificate has not generated properly yet into secret: %s", serverSecret.Name), "checking secret data fields")
	}

	return serverSecret, nil
}

func (r *Reconciler) getServerPasswordKeysAndUsers() (map[string]string, []string, error) {
	// pair contains the listenerName and the corresponding  JKS cert password
	pair := make(map[string]string)

	var CNList []string
	// globKeyPass contains the generated ssl keystore password.
	var globKeyPass string
	var err error
	serverSecret := &corev1.Secret{}
	for _, iListener := range r.KafkaCluster.Spec.ListenersConfig.InternalListeners {
		if iListener.Type == banzaiv1beta1.SecurityProtocolSSL {
			// This implementation logic gets the generated ssl secret only once even
			// if multiple listener use the generated one, because they share the same.
			if globKeyPass == "" || iListener.GetServerSSLCertSecretName() != "" {
				// get the appropriate secret: the generated as default or the custom if its specified
				serverSecret, err = getListenerSSLCertSecret(r.Client, iListener.CommonListenerSpec, r.KafkaCluster.Name, r.KafkaCluster.Namespace)
				if err != nil {
					return nil, nil, err
				}

				pair[iListener.Name] = string(serverSecret.Data[v1alpha1.PasswordKey])
			}

			// Set the globKeyPass if there is no custom server cert present
			if r.KafkaCluster.Spec.ListenersConfig.SSLSecrets != nil && iListener.GetServerSSLCertSecretName() == "" {
				if globKeyPass == "" {
					globKeyPass = string(serverSecret.Data[v1alpha1.PasswordKey])
				}
				pair[iListener.Name] = globKeyPass
			}
			// We need to grab names for servers and client in case user is enabling ACLs
			// That way we can continue to manage topics and users
			// We put these Common Names from certificates into the superusers kafka broker config
			if iListener.UsedForControllerCommunication || iListener.UsedForInnerBrokerCommunication {
				tlsCert, err := certutil.ParseKeyStoreToTLSCertificate(serverSecret.Data[v1alpha1.TLSJKSKeyStore], serverSecret.Data[v1alpha1.PasswordKey])
				if err != nil {
					return nil, nil, errors.WrapIfWithDetails(err, fmt.Sprintf("failed to decode certificate, secretName: %s", serverSecret.Name))
				}
				CNList = append(CNList, tlsCert.Leaf.Subject.String())
			}
		}
	}
	// Same as at the internalListeners except we dont need to collect Common Names from certificates.
	for _, eListener := range r.KafkaCluster.Spec.ListenersConfig.ExternalListeners {
		if eListener.Type == banzaiv1beta1.SecurityProtocolSSL {
			if globKeyPass == "" || eListener.GetServerSSLCertSecretName() != "" {
				serverSecret, err = getListenerSSLCertSecret(r.Client, eListener.CommonListenerSpec, r.KafkaCluster.Name, r.KafkaCluster.Namespace)
				if err != nil {
					return nil, nil, err
				}
				pair[eListener.Name] = string(serverSecret.Data[v1alpha1.PasswordKey])
			}

			if r.KafkaCluster.Spec.ListenersConfig.SSLSecrets != nil && eListener.GetServerSSLCertSecretName() == "" {
				if globKeyPass == "" {
					globKeyPass = string(serverSecret.Data[v1alpha1.PasswordKey])
				}
				pair[eListener.Name] = globKeyPass
			}
		}
	}
	return pair, CNList, nil
}
func (r *Reconciler) getPasswordKeysAndSuperUsers() (clientPass string, serverPasses map[string]string, superUsers []string, err error) {
	serverPasses, superUsers, err = r.getServerPasswordKeysAndUsers()
	if err != nil {
		return "", nil, nil, err
	}
	clientPass, superUser, err := r.getClientPasswordKeyAndUser()
	if err != nil {
		return "", nil, nil, err
	}
	if superUser != "" {
		superUsers = append(superUsers, superUser)
	}
	return clientPass, serverPasses, superUsers, nil
}

func (r *Reconciler) reconcileKafkaPod(log logr.Logger, desiredPod *corev1.Pod, bConfig *banzaiv1beta1.BrokerConfig) error {
	currentPod := desiredPod.DeepCopy()
	desiredType := reflect.TypeOf(desiredPod)

	log = log.WithValues("kind", desiredType)
	log.V(1).Info("searching with label because name is empty", banzaiv1beta1.BrokerIdLabelKey, desiredPod.Labels[banzaiv1beta1.BrokerIdLabelKey])

	podList := &corev1.PodList{}

	matchingLabels := client.MatchingLabels(
		apiutil.MergeLabels(
			apiutil.LabelsForKafka(r.KafkaCluster.Name),
			map[string]string{banzaiv1beta1.BrokerIdLabelKey: desiredPod.Labels[banzaiv1beta1.BrokerIdLabelKey]},
		),
	)
	err := r.List(context.TODO(), podList, client.InNamespace(currentPod.Namespace), matchingLabels)
	if err != nil && len(podList.Items) == 0 {
		return errorfactory.New(errorfactory.APIFailure{}, err, "getting resource failed", "kind", desiredType)
	}
	switch {
	case len(podList.Items) == 0:
		if err := patch.DefaultAnnotator.SetLastAppliedAnnotation(desiredPod); err != nil {
			return errors.WrapIf(err, "could not apply last state to annotation")
		}

		if err := r.Create(context.TODO(), desiredPod); err != nil {
			return errorfactory.New(errorfactory.APIFailure{}, err, "creating resource failed", "kind", desiredType)
		}
		// Update status what externalListener configs are in use
		var externalConfigNames banzaiv1beta1.ExternalListenerConfigNames
		if len(bConfig.BrokerIngressMapping) > 0 {
			externalConfigNames = bConfig.BrokerIngressMapping
		} else {
			for _, eListener := range r.KafkaCluster.Spec.ListenersConfig.ExternalListeners {
				if eListener.Config != nil {
					externalConfigNames = append(externalConfigNames, eListener.Config.DefaultIngressConfig)
				}
			}
		}
		statusErr := k8sutil.UpdateBrokerStatus(r.Client, []string{desiredPod.Labels[banzaiv1beta1.BrokerIdLabelKey]},
			r.KafkaCluster, externalConfigNames, log)
		if statusErr != nil {
			return errorfactory.New(errorfactory.StatusUpdateError{}, statusErr, "updating status for resource failed", "kind", desiredType)
		}
		// Update status to Config InSync because broker is configured to go
		statusErr = k8sutil.UpdateBrokerStatus(r.Client, []string{desiredPod.Labels[banzaiv1beta1.BrokerIdLabelKey]}, r.KafkaCluster, banzaiv1beta1.ConfigInSync, log)
		if statusErr != nil {
			return errorfactory.New(errorfactory.StatusUpdateError{}, statusErr, "updating status for resource failed", "kind", desiredType)
		}
		// Update status to per-broker Config InSync because broker is configured to go
		log.V(1).Info("setting per broker config status to in sync")
		statusErr = k8sutil.UpdateBrokerStatus(r.Client, []string{desiredPod.Labels[banzaiv1beta1.BrokerIdLabelKey]}, r.KafkaCluster, banzaiv1beta1.PerBrokerConfigInSync, log)
		if statusErr != nil {
			return errorfactory.New(errorfactory.StatusUpdateError{}, statusErr, "updating per broker config status for resource failed", "kind", desiredType)
		}

		if val, hasBrokerState := r.KafkaCluster.Status.BrokersState[desiredPod.Labels[banzaiv1beta1.BrokerIdLabelKey]]; hasBrokerState {
			ccState := val.GracefulActionState.CruiseControlState
			if ccState != banzaiv1beta1.GracefulUpscaleSucceeded && !ccState.IsDownscale() {
				gracefulActionState := banzaiv1beta1.GracefulActionState{CruiseControlState: banzaiv1beta1.GracefulUpscaleSucceeded}

				// TODO: remove this part when we have a better state management strategy for all the controller-only nodes
				controllerOnlyNode := false
				if r.KafkaCluster.Spec.KRaftMode {
					if processRoles, found := desiredPod.Labels[banzaiv1beta1.ProcessRolesKey]; found && processRoles == banzaiv1beta1.ControllerNodeProcessRole {
						controllerOnlyNode = true
					}
				}
				if !controllerOnlyNode && r.KafkaCluster.Status.CruiseControlTopicStatus == banzaiv1beta1.CruiseControlTopicReady {
					gracefulActionState = banzaiv1beta1.GracefulActionState{CruiseControlState: banzaiv1beta1.GracefulUpscaleRequired}
				}
				statusErr = k8sutil.UpdateBrokerStatus(r.Client, []string{desiredPod.Labels[banzaiv1beta1.BrokerIdLabelKey]}, r.KafkaCluster, gracefulActionState, log)
				if statusErr != nil {
					return errorfactory.New(errorfactory.StatusUpdateError{}, statusErr, "could not update broker graceful action state")
				}
			}
		}

		log.Info("resource created")
		return nil
	case len(podList.Items) == 1:
		currentPod = podList.Items[0].DeepCopy()
		brokerId := currentPod.Labels[banzaiv1beta1.BrokerIdLabelKey]
		if _, ok := r.KafkaCluster.Status.BrokersState[brokerId]; ok {
			if currentPod.Spec.NodeName == "" {
				log.V(1).Info(fmt.Sprintf("pod for brokerId %s not scheduled to node yet", brokerId))
			} else if r.KafkaCluster.Spec.RackAwareness != nil {
				rackAwarenessState, err := k8sutil.UpdateCrWithRackAwarenessConfig(currentPod, r.KafkaCluster, r.Client, r.DirectClient)
				if err != nil {
					return err
				}
				statusErr := k8sutil.UpdateBrokerStatus(r.Client, []string{brokerId}, r.KafkaCluster, rackAwarenessState, log)
				if statusErr != nil {
					return errorfactory.New(errorfactory.StatusUpdateError{}, statusErr, "updating status for resource failed", "kind", desiredType)
				}
			}
		} else {
			return errorfactory.New(errorfactory.InternalError{}, errors.New("reconcile failed"), fmt.Sprintf("could not find status for the given broker id, %s", brokerId))
		}
	default:
		return errorfactory.New(errorfactory.TooManyResources{}, errors.New("reconcile failed"), "more then one matching pod found", "labels", matchingLabels)
	}
	err = r.handleRollingUpgrade(log, desiredPod, currentPod, desiredType)
	if err != nil {
		return errors.Wrap(err, "could not handle rolling upgrade")
	}
	return nil
}

// brokerNeedsVersionUpdate returns true when the broker's image/version status is absent,
// incomplete, or stale relative to the desired image — i.e. a JMX fetch is warranted.
func (r *Reconciler) brokerNeedsVersionUpdate(brokerID int32, brokerConfig *banzaiv1beta1.BrokerConfig) bool {
	desiredImage := util.GetBrokerImage(brokerConfig, r.KafkaCluster.Spec.GetClusterImage())
	state, ok := r.KafkaCluster.Status.BrokersState[strconv.Itoa(int(brokerID))]
	return !ok || state.Version == "" || state.Image != desiredImage
}

type brokerVersionResult struct {
	brokerID     int32
	kafkaVersion *banzaiv1beta1.KafkaVersion
	err          error
}

func (r *Reconciler) updateStatusWithDockerImageAndVersion(brokers map[int32]*banzaiv1beta1.BrokerConfig, log logr.Logger) error {
	ch := make(chan brokerVersionResult, len(brokers))
	for brokerID, brokerConfig := range brokers {
		go func(id int32, cfg *banzaiv1beta1.BrokerConfig) {
			jmxExp := jmxextractor.NewJMXExtractor(r.KafkaCluster.GetNamespace(), r.KafkaCluster.Spec.GetKubernetesClusterDomain(), r.KafkaCluster.GetName(), log)
			kv, err := jmxExp.ExtractDockerImageAndVersion(id, cfg, r.KafkaCluster.Spec.GetClusterImage(), r.KafkaCluster.Spec.HeadlessServiceEnabled)
			if err != nil {
				ch <- brokerVersionResult{brokerID: id, err: err}
				return
			}
			ch <- brokerVersionResult{brokerID: id, kafkaVersion: kv}
		}(brokerID, brokerConfig)
	}

	for range brokers {
		result := <-ch
		if result.err != nil {
			return result.err
		}
		if err := k8sutil.UpdateBrokerStatus(r.Client, []string{strconv.Itoa(int(result.brokerID))}, r.KafkaCluster, *result.kafkaVersion, log); err != nil {
			return err
		}
	}

	return nil
}

//gocyclo:ignore
func (r *Reconciler) handleRollingUpgrade(log logr.Logger, desiredPod, currentPod *corev1.Pod, desiredType reflect.Type) error {
	// Decide whether a rolling upgrade is needed by comparing koperator's own
	// desired spec against what it last applied (the last-applied annotation on
	// the current pod) — NOT against the live pod. This keeps mutations made by
	// admission controllers (autoscalers, webhooks) from triggering restarts,
	// while intentional CR changes always do. Also check TaintedBrokersSelector.
	intentChanged, patchBytes, err := podSpecIntentChanged(currentPod, desiredPod)

	log = log.WithValues("pod", currentPod.Name)

	switch {
	case err != nil:
		log.Error(err, "could not compare desired pod against last-applied configuration", "kind", desiredType)
	case r.isPodTainted(log, currentPod):
		log.Info("pod has tainted labels, deleting it")
	case r.isLabelsOnlyPatch(patchBytes):
		return r.updateBrokerPodLabels(log, desiredPod, currentPod, patchBytes)
	case !intentChanged:
		if !k8sutil.IsPodContainsTerminatedContainer(currentPod) &&
			r.KafkaCluster.Status.BrokersState[currentPod.Labels[banzaiv1beta1.BrokerIdLabelKey]].ConfigurationState == banzaiv1beta1.ConfigInSync &&
			!k8sutil.IsPodContainsEvictedContainer(currentPod) &&
			!k8sutil.IsPodContainsShutdownContainer(currentPod) {
			log.V(1).Info("desired pod spec is in sync with last-applied configuration")
			return nil
		}
	default:
		log.Info("kafka pod spec changed", "patch", string(patchBytes))
	}

	if err := patch.DefaultAnnotator.SetLastAppliedAnnotation(desiredPod); err != nil {
		return errors.WrapIf(err, "could not apply last state to annotation")
	}

	if podUnschedulableReferencingRemovedPVC(currentPod, desiredPod) {
		// Self-heal: a broker pod stuck Pending because it references a PVC for a disk that was
		// removed while the pod was being (re)created can never schedule ("persistentvolumeclaim ...
		// not found"), and a never-started broker keeps the rolling-upgrade health check below
		// perpetually unsatisfied — a deadlock that no timeout resolves. Since the pod was never
		// scheduled it holds no data and serves no traffic, so we delete it (bypassing the gates) to
		// let it be recreated from the corrected desired spec.
		log.Info("broker pod is unschedulable because it still references a removed disk's PVC; "+
			"recreating it to pick up the corrected spec",
			"pod", currentPod.GetName(), banzaiv1beta1.BrokerIdLabelKey, currentPod.Labels[banzaiv1beta1.BrokerIdLabelKey])
	} else if !k8sutil.IsPodContainsTerminatedContainer(currentPod) {
		if r.KafkaCluster.Status.State != banzaiv1beta1.KafkaClusterRollingUpgrading {
			if err := k8sutil.UpdateCRStatus(r.Client, r.KafkaCluster, banzaiv1beta1.KafkaClusterRollingUpgrading, log); err != nil {
				return errorfactory.New(errorfactory.StatusUpdateError{}, err, "setting state to rolling upgrade failed")
			}
		}

		if r.KafkaCluster.Status.State == banzaiv1beta1.KafkaClusterRollingUpgrading {
			// Check if any kafka pod is in terminating or pending state
			podList := &corev1.PodList{}
			matchingLabels := client.MatchingLabels(apiutil.LabelsForKafka(r.KafkaCluster.Name))
			err := r.List(context.TODO(), podList, client.ListOption(client.InNamespace(r.KafkaCluster.Namespace)), client.ListOption(matchingLabels))
			if err != nil {
				return errors.WrapIf(err, "failed to reconcile resource")
			}
			// Check that all pods are present as in spec, before checking for terminating or pending pods, as we can have absent pods
			if len(podList.Items) < len(r.KafkaCluster.Spec.Brokers) {
				return errorfactory.New(errorfactory.ReconcileRollingUpgrade{}, errors.New("pod count differs from brokers spec"), "rolling upgrade in progress")
			}

			// In KRaft mode, do not delete a controller pod while any other controller is still catching up
			// in the metadata quorum. A controller pod's readiness reflects quorum membership (see its
			// readiness probe), so waiting for all other controllers to be Ready keeps the operator from
			// restarting the next controller before the previously restarted one has rejoined the quorum -
			// which could otherwise cost the quorum its majority. The pod being reconciled is excluded so an
			// unhealthy controller can still be replaced. Broker-only restarts cannot affect quorum majority
			// and are gated by the data-plane health check below, so they are not blocked here.
			if notReadyControllers := controllersBlockingRollingUpgrade(r.KafkaCluster.Spec.KRaftMode, podList.Items, currentPod); len(notReadyControllers) > 0 {
				return errorfactory.New(errorfactory.ReconcileRollingUpgrade{},
					errors.New("KRaft controller quorum is not stable yet"),
					"waiting for KRaft controllers to rejoin the quorum before continuing rolling upgrade",
					"notReadyControllerBrokerIDs", strings.Join(notReadyControllers, ","))
			}

			// Check if we support multiple broker restarts and restart only in same AZ, otherwise restart only 1 broker at once
			terminatingOrPendingPods := getPodsInTerminatingOrPendingState(podList.Items)
			if len(terminatingOrPendingPods) >= r.KafkaCluster.Spec.RollingUpgradeConfig.ConcurrentBrokerRestartCountPerRack {
				return errorfactory.New(errorfactory.ReconcileRollingUpgrade{}, errors.New(strconv.Itoa(r.KafkaCluster.Spec.RollingUpgradeConfig.ConcurrentBrokerRestartCountPerRack)+" pod(s) is still terminating or creating"), "rolling upgrade in progress")
			}
			if r.KafkaCluster.Spec.RollingUpgradeConfig.ConcurrentBrokerRestartCountPerRack > 1 && len(terminatingOrPendingPods) > 0 {
				err = r.checkCCRackAwareDistributionGoal()
				if err != nil {
					return err
				}
			}
			kafkaBrokerAvailabilityZoneMap := getBrokerAzMap(r.KafkaCluster)
			currentPodAz, _ := r.getBrokerAz(currentPod, kafkaBrokerAvailabilityZoneMap)
			if r.KafkaCluster.Spec.RollingUpgradeConfig.ConcurrentBrokerRestartCountPerRack > 1 && r.existsTerminatingPodFromAnotherAz(currentPodAz, terminatingOrPendingPods, kafkaBrokerAvailabilityZoneMap) {
				return errorfactory.New(errorfactory.ReconcileRollingUpgrade{}, errors.New("pod is still terminating or creating from another AZ"), "rolling upgrade in progress")
			}

			// Check broker count with out-of-sync and offline replicas against the rolling upgrade failure threshold
			errorCount := r.KafkaCluster.Status.RollingUpgrade.ErrorCount
			kClient, close, err := r.kafkaClientProvider.NewFromCluster(r.Client, r.KafkaCluster)
			if err != nil {
				return errorfactory.New(errorfactory.BrokersUnreachable{}, err, "could not connect to kafka brokers")
			}
			defer close()
			allOfflineReplicas, outOfSyncReplicas, err := kClient.ReplicaHealth()
			if err != nil {
				return errors.WrapIf(err, "health check failed")
			}
			if len(allOfflineReplicas) > 0 {
				log.V(1).Info("offline replicas", "IDs", allOfflineReplicas)
			}
			if len(outOfSyncReplicas) > 0 {
				log.V(1).Info("out-of-sync replicas", "IDs", outOfSyncReplicas)
			}
			impactedReplicas := make(map[int32]struct{})
			for _, brokerID := range allOfflineReplicas {
				impactedReplicas[brokerID] = struct{}{}
			}
			for _, brokerID := range outOfSyncReplicas {
				impactedReplicas[brokerID] = struct{}{}
			}
			errorCount += len(impactedReplicas)
			if errorCount >= r.KafkaCluster.Spec.RollingUpgradeConfig.FailureThreshold {
				return errorfactory.New(errorfactory.ReconcileRollingUpgrade{}, errors.New("cluster is not healthy"), "rolling upgrade in progress")
			}

			// If multiple concurrent restarts and broker failures allowed, restart only brokers from the same AZ
			if r.KafkaCluster.Spec.RollingUpgradeConfig.ConcurrentBrokerRestartCountPerRack > 1 && r.KafkaCluster.Spec.RollingUpgradeConfig.FailureThreshold > 1 {
				if r.existsFailedBrokerFromAnotherRack(currentPodAz, impactedReplicas, kafkaBrokerAvailabilityZoneMap) {
					return errorfactory.New(errorfactory.ReconcileRollingUpgrade{}, errors.New("broker is not healthy from another AZ"), "rolling upgrade in progress")
				}
			}
		}
	}

	err = r.Delete(context.TODO(), currentPod)
	if err != nil {
		return errorfactory.New(errorfactory.APIFailure{}, err, "deleting resource failed", "kind", desiredType)
	}

	// Print terminated container's statuses
	if k8sutil.IsPodContainsTerminatedContainer(currentPod) {
		for _, containerState := range currentPod.Status.ContainerStatuses {
			if containerState.State.Terminated != nil {
				log.Info("terminated container for broker pod", banzaiv1beta1.BrokerIdLabelKey, currentPod.Labels[banzaiv1beta1.BrokerIdLabelKey],
					"containerName", containerState.Name, "exitCode", containerState.State.Terminated.ExitCode, "reason", containerState.State.Terminated.Reason)
			}
		}
	}
	log.Info("broker pod deleted", banzaiv1beta1.BrokerIdLabelKey, currentPod.Labels[banzaiv1beta1.BrokerIdLabelKey])
	return nil
}

func (r *Reconciler) updateBrokerPodLabels(log logr.Logger, desiredPod, currentPod *corev1.Pod, patchBytes []byte) error {
	log.Info("pod labels changed, updating pod metadata in place")
	log.V(1).Info("pod label diff", "patch", string(patchBytes))

	var labelDiff struct {
		Metadata struct {
			Labels map[string]*string `json:"labels"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(patchBytes, &labelDiff); err != nil {
		return errors.WrapIfWithDetails(err, "could not unmarshal pod label diff", "pod", currentPod.Name)
	}

	if err := patch.DefaultAnnotator.SetLastAppliedAnnotation(desiredPod); err != nil {
		return errors.WrapIf(err, "could not apply last state to annotation")
	}

	ctx := context.TODO()
	livePod := &unstructured.Unstructured{}
	livePod.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Pod"))
	if err := r.DirectClient.Get(ctx, client.ObjectKeyFromObject(currentPod), livePod); err != nil {
		if apierrors.IsNotFound(err) {
			return errorfactory.New(errorfactory.ResourceNotReady{}, err, "broker pod disappeared before label update", "pod", currentPod.Name)
		}
		return errors.WrapIfWithDetails(err, "could not get live pod for label update", "pod", currentPod.Name)
	}

	if livePod.GetUID() != currentPod.UID || livePod.GetResourceVersion() != currentPod.ResourceVersion {
		conflictErr := apierrors.NewConflict(corev1.Resource("pods"), currentPod.Name, errors.New("broker pod changed before label update"))
		return errorfactory.New(errorfactory.ResourceNotReady{}, conflictErr, "broker pod changed before label update", "pod", currentPod.Name)
	}

	podLabels := livePod.GetLabels()
	if podLabels == nil {
		podLabels = make(map[string]string, len(labelDiff.Metadata.Labels))
	}
	for k, v := range labelDiff.Metadata.Labels {
		if v == nil {
			delete(podLabels, k)
		} else {
			podLabels[k] = *v
		}
	}
	livePod.SetLabels(podLabels)

	annotations := livePod.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string, 1)
	}
	annotations[patch.LastAppliedConfig] = desiredPod.Annotations[patch.LastAppliedConfig]
	livePod.SetAnnotations(annotations)

	if err := r.Update(ctx, livePod); err != nil {
		if apierrors.IsConflict(err) {
			return errorfactory.New(errorfactory.ResourceNotReady{}, err, "broker pod changed before label update", "pod", currentPod.Name)
		}
		return errors.WrapIfWithDetails(err, "could not update pod metadata", "pod", currentPod.Name)
	}
	return nil
}

func (r *Reconciler) isLabelsOnlyPatch(patchBytes []byte) bool {
	var patchMap map[string]interface{}
	if err := json.Unmarshal(patchBytes, &patchMap); err != nil {
		return false
	}
	// Check if the only change is in the metadata.labels field
	if len(patchMap) == 1 {
		if metadata, ok := patchMap["metadata"].(map[string]interface{}); ok {
			if len(metadata) == 1 {
				if _, ok := metadata["labels"]; ok {
					return true
				}
			}
		}
	}
	return false
}

func (r *Reconciler) checkCCRackAwareDistributionGoal() error {
	cruiseControlURL := scale.CruiseControlURLFromKafkaCluster(r.KafkaCluster)
	cc, err := r.CruiseControlScalerFactory(context.TODO(), r.KafkaCluster)
	if err != nil {
		return errorfactory.New(errorfactory.CruiseControlNotReady{}, err, "failed to initialize Cruise Control", "cruise control url", cruiseControlURL)
	}
	status, err := cc.Status(context.Background())
	if err != nil {
		return errorfactory.New(errorfactory.CruiseControlNotReady{}, errors.New("failed to get status from Cruise Control"), "rolling upgrade in progress")
	}
	if !slices.Contains(status.State.AnalyzerState.ReadyGoals, ccTypes.RackAwareDistributionGoal) {
		return errorfactory.New(errorfactory.ReconcileRollingUpgrade{}, errors.New("RackAwareDistributionGoal is not ready"), "rolling upgrade in progress")
	}
	for _, anomaly := range status.State.AnomalyDetectorState.RecentGoalViolations {
		if slices.Contains(anomaly.FixableViolatedGoals, ccTypes.RackAwareDistributionGoal) || slices.Contains(anomaly.UnfixableViolatedGoals, ccTypes.RackAwareDistributionGoal) {
			return errorfactory.New(errorfactory.ReconcileRollingUpgrade{}, errors.New("RackAwareDistributionGoal is violated"), "rolling upgrade in progress")
		}
	}
	return nil
}

func (r *Reconciler) existsFailedBrokerFromAnotherRack(currentPodAz string, impactedReplicas map[int32]struct{}, kafkaBrokerAvailabilityZoneMap map[int32]string) bool {
	if currentPodAz == "" && len(impactedReplicas) > 0 {
		return true
	}
	for brokerWithFailure := range impactedReplicas {
		if currentPodAz != kafkaBrokerAvailabilityZoneMap[brokerWithFailure] {
			return true
		}
	}
	return false
}

func (r *Reconciler) existsTerminatingPodFromAnotherAz(currentPodAz string, terminatingOrPendingPods []corev1.Pod, kafkaBrokerAvailabilityZoneMap map[int32]string) bool {
	if currentPodAz == "" && len(terminatingOrPendingPods) > 0 {
		return true
	}
	for _, terminatingOrPendingPod := range terminatingOrPendingPods {
		terminatingOrPendingPodAz, err := r.getBrokerAz(&terminatingOrPendingPod, kafkaBrokerAvailabilityZoneMap)
		if err != nil || currentPodAz != terminatingOrPendingPodAz {
			return true
		}
	}
	return false
}

// Checks for match between pod labels and TaintedBrokersSelector
func (r *Reconciler) isPodTainted(log logr.Logger, pod *corev1.Pod) bool {
	selector, err := metav1.LabelSelectorAsSelector(r.KafkaCluster.Spec.TaintedBrokersSelector)

	if err != nil {
		log.Error(err, "Invalid tainted brokers label selector")
		return false
	}

	if selector.Empty() {
		return false
	}
	return selector.Matches(labels.Set(pod.Labels))
}

//nolint:funlen
func (r *Reconciler) reconcileKafkaPvc(ctx context.Context, log logr.Logger, brokersDesiredPvcs map[string][]*corev1.PersistentVolumeClaim, runningBrokers map[string]struct{}) error {
	brokersVolumesState := make(map[string]map[string]banzaiv1beta1.VolumeState)
	var brokerIds []string
	waitForDiskRemovalToFinish := false
	desiredType := reflect.TypeOf(&corev1.PersistentVolumeClaim{})
	log = log.WithValues("kind", desiredType)

	for brokerId, desiredPvcs := range brokersDesiredPvcs {
		brokerVolumesState := make(map[string]banzaiv1beta1.VolumeState)

		pvcList := &corev1.PersistentVolumeClaimList{}

		matchingLabels := client.MatchingLabels(
			apiutil.MergeLabels(
				apiutil.LabelsForKafka(r.KafkaCluster.Name),
				map[string]string{banzaiv1beta1.BrokerIdLabelKey: brokerId},
			),
		)

		err := r.List(ctx, pvcList,
			client.InNamespace(r.KafkaCluster.GetNamespace()), matchingLabels)
		if err != nil {
			return errorfactory.New(errorfactory.APIFailure{}, err, "getting resource failed", "kind", desiredType)
		}

		isController, err := r.isController(util.ConvertStringToInt32(brokerId))
		if err != nil {
			return errors.WrapIfWithDetails(err, "could not determine if broker is controller", "brokerId", brokerId)
		}

		if isController {
			if len(desiredPvcs) != 1 {
				return errors.New("controller broker can have only one volume")
			}
			// changing the controller's mount path leads to a new disk being added and the controller in an unrecoverable state
			// due to the new disk not being initialized for kafka.  we want to avoid this situation.
			if len(pvcList.Items) == 1 && pvcList.Items[0].Annotations[mountPathAnnotationKey] != desiredPvcs[0].Annotations[mountPathAnnotationKey] {
				return errors.New("controller broker volume mount path cannot be changed")
			}
		}

		// Handle disk removal
		if len(pvcList.Items) > len(desiredPvcs) {
			waitForDiskRemovalToFinish, err = handleDiskRemoval(ctx, pvcList, desiredPvcs, r, brokerId, log, desiredType, brokerVolumesState)
			if err != nil {
				return err
			}
		}

		for _, desiredPvc := range desiredPvcs {
			currentPvc := desiredPvc.DeepCopy()
			log.V(1).Info("searching with label because name is empty")

			err := r.List(ctx, pvcList,
				client.InNamespace(r.KafkaCluster.GetNamespace()), matchingLabels)
			if err != nil {
				return errorfactory.New(errorfactory.APIFailure{}, err, "getting resource failed", "kind", desiredType)
			}

			mountPath := currentPvc.Annotations[mountPathAnnotationKey]
			// Creating the first PersistentVolume For Pod
			if len(pvcList.Items) == 0 {
				if err := patch.DefaultAnnotator.SetLastAppliedAnnotation(desiredPvc); err != nil {
					return errors.WrapIf(err, "could not apply last state to annotation")
				}
				if err := r.Create(ctx, desiredPvc); err != nil {
					return errorfactory.New(errorfactory.APIFailure{}, err, "creating resource failed", "kind", desiredType)
				}
				log.Info("resource created")
				continue
			}

			alreadyCreated := false
			for _, pvc := range pvcList.Items {
				if mountPath == pvc.Annotations[mountPathAnnotationKey] {
					currentPvc = pvc.DeepCopy()
					alreadyCreated = true
					// Checking pvc state, if bounded, so the broker has already restarted and the CC GracefulDiskRebalance has not happened yet,
					// then we make it happening with status update.
					// If disk removal was set, and the disk was added back, we also need to mark the volume for rebalance
					volumeState, found := r.KafkaCluster.Status.BrokersState[brokerId].GracefulActionState.VolumeStates[mountPath]
					if currentPvc.Status.Phase == corev1.ClaimBound &&
						(!found || volumeState.CruiseControlVolumeState.IsDiskRemoval()) {
						brokerVolumesState[mountPath] = banzaiv1beta1.VolumeState{CruiseControlVolumeState: banzaiv1beta1.GracefulDiskRebalanceRequired}
					}
					break
				}
			}

			if !alreadyCreated {
				// Creating the 2+ PersistentVolumes for Pod
				if err := patch.DefaultAnnotator.SetLastAppliedAnnotation(desiredPvc); err != nil {
					return errors.WrapIf(err, "could not apply last state to annotation")
				}
				if err := r.Create(ctx, desiredPvc); err != nil {
					return errorfactory.New(errorfactory.APIFailure{}, err, "creating resource failed", "kind", desiredType)
				}
				continue
			}
			if err == nil {
				// Compute desire state (only patchable fields) before checking if the object needs to be updated.
				resReq := desiredPvc.Spec.Resources.Requests
				labels := desiredPvc.Labels
				desiredPvc = currentPvc.DeepCopy()
				desiredPvc.Spec.Resources.Requests = resReq
				desiredPvc.Labels = labels

				if k8sutil.CheckIfObjectUpdated(log, desiredType, currentPvc, desiredPvc) {
					if err := patch.DefaultAnnotator.SetLastAppliedAnnotation(desiredPvc); err != nil {
						return errors.WrapIf(err, "could not apply last state to annotation")
					}

					if isDesiredStorageValueInvalid(desiredPvc, currentPvc) {
						return errorfactory.New(errorfactory.InternalError{}, errors.New("could not modify pvc size"),
							"one can not reduce the size of a PVC", "kind", desiredType)
					}

					if err := r.Update(ctx, desiredPvc); err != nil {
						return errorfactory.New(errorfactory.APIFailure{}, err, "updating resource failed", "kind", desiredType)
					}
					log.Info("resource updated", "name", desiredPvc.Name)
				}
			}
		}

		if len(brokerVolumesState) > 0 {
			brokerIds = append(brokerIds, brokerId)
			brokersVolumesState[brokerId] = brokerVolumesState
		}
	}

	if len(brokersVolumesState) > 0 {
		err := k8sutil.UpdateBrokerStatus(r.Client, brokerIds, r.KafkaCluster, brokersVolumesState, log)
		if err != nil {
			return err
		}
	}

	if waitForDiskRemovalToFinish {
		// Don't block if any broker with pending disk removal/rebalance has a missing pod.
		// Blocking prevents pod recreation, creating a deadlock where CC can't
		// complete the disk removal or rebalance because the broker isn't running.
		for brokerId := range brokersDesiredPvcs {
			if _, podExists := runningBrokers[brokerId]; !podExists {
				if brokerState, ok := r.KafkaCluster.Status.BrokersState[brokerId]; ok {
					for mountPath, volumeState := range brokerState.GracefulActionState.VolumeStates {
						if volumeState.CruiseControlVolumeState.IsDiskRemoval() || volumeState.CruiseControlVolumeState.IsDiskRebalance() {
							log.Info("Disk removal pending but broker pod is missing, "+
								"allowing reconcile to proceed for pod recreation",
								"brokerId", brokerId, "mountPath", mountPath)
							return nil
						}
					}
				}
			}
		}
		return errorfactory.New(errorfactory.CruiseControlTaskRunning{}, errors.New("Disk removal pending"), "Disk removal pending")
	}

	return nil
}

func handleDiskRemoval(ctx context.Context, pvcList *corev1.PersistentVolumeClaimList, desiredPvcs []*corev1.PersistentVolumeClaim,
	r *Reconciler, brokerId string, log logr.Logger, desiredType reflect.Type, brokerVolumesState map[string]banzaiv1beta1.VolumeState) (bool, error) {
	waitForDiskRemovalToFinish := false
	for _, pvc := range pvcList.Items {
		foundInDesired := false
		existingMountPath := pvc.Annotations[mountPathAnnotationKey]

		for _, desiredPvc := range desiredPvcs {
			desiredMountPath := desiredPvc.Annotations[mountPathAnnotationKey]

			if existingMountPath == desiredMountPath {
				foundInDesired = true
				break
			}
		}

		if foundInDesired {
			continue
		}

		mountPathToRemove := existingMountPath
		if brokerState, ok := r.KafkaCluster.Status.BrokersState[brokerId]; ok {
			volumeStateStatus, found := brokerState.GracefulActionState.VolumeStates[mountPathToRemove]
			if !found {
				// If the state is not found, it means that the disk removal was done according to the disk removal succeeded branch
				log.Info("Disk removal was completed, waiting for Rolling Upgrade to remove PVC", "brokerId", brokerId, mountPathAnnotationKey, mountPathToRemove)
				continue
			}

			// Check the volume state
			ccVolumeState := volumeStateStatus.CruiseControlVolumeState
			switch {
			case ccVolumeState.IsDiskRemovalSucceeded():
				if err := r.Delete(ctx, &pvc); err != nil {
					return false, errorfactory.New(errorfactory.APIFailure{}, err, "deleting resource failed", "kind", desiredType)
				}
				log.Info("resource deleted")
				err := k8sutil.DeleteVolumeStatus(r.Client, brokerId, mountPathToRemove, r.KafkaCluster, log)
				if err != nil {
					return false, errors.WrapIfWithDetails(err, "could not delete volume status for broker volume", "brokerId", brokerId, mountPathAnnotationKey, mountPathToRemove)
				}
			case ccVolumeState.IsDiskRemoval():
				// Only block the reconcile while the CC task is actively progressing. When it has
				// stalled (CompletedWithError/Paused) there is no in-flight work a broker restart
				// could disrupt, and the removed disk stays in log.dirs and mounted until removal
				// is confirmed succeeded (shouldKeepRemovedLogDirInConfig), so proceeding is
				// data-safe. Blocking on a stalled task would freeze rolling upgrades indefinitely.
				if ccVolumeState.IsDiskOperationStalled() {
					log.Info("Graceful disk removal is not progressing (error/paused); not blocking reconcile",
						"brokerId", brokerId, mountPathAnnotationKey, mountPathToRemove, "volumeState", ccVolumeState)
				} else {
					log.Info("Graceful disk removal is in progress", "brokerId", brokerId, mountPathAnnotationKey, mountPathToRemove)
					waitForDiskRemovalToFinish = true
				}
			case ccVolumeState.IsDiskRebalance():
				if ccVolumeState.IsDiskOperationStalled() {
					log.Info("Graceful disk rebalance is not progressing (error/paused); not blocking reconcile",
						"brokerId", brokerId, mountPathAnnotationKey, mountPathToRemove, "volumeState", ccVolumeState)
				} else {
					log.Info("Graceful disk rebalance is in progress, waiting for it to finish before marking disk for removal", "brokerId", brokerId, mountPathAnnotationKey, mountPathToRemove)
					waitForDiskRemovalToFinish = true
				}
			default:
				brokerVolumesState[mountPathToRemove] = banzaiv1beta1.VolumeState{CruiseControlVolumeState: banzaiv1beta1.GracefulDiskRemovalRequired}
				log.Info("Marked the volume for removal", "brokerId", brokerId, mountPathAnnotationKey, mountPathToRemove)
				waitForDiskRemovalToFinish = true
			}
		}
	}
	return waitForDiskRemovalToFinish, nil
}

// GetBrokersWithPendingOrRunningCCTask returns list of brokers that are either waiting for CC
// to start executing a broker task (add broker, remove broker, etc) or CC already running a task for it.
func GetBrokersWithPendingOrRunningCCTask(kafkaCluster *banzaiv1beta1.KafkaCluster) []int32 {
	var brokerIDs []int32
	for i := range kafkaCluster.Spec.Brokers {
		if state, ok := kafkaCluster.Status.BrokersState[strconv.Itoa(int(kafkaCluster.Spec.Brokers[i].Id))]; ok {
			if state.GracefulActionState.CruiseControlState.IsRequiredState() ||
				(state.GracefulActionState.CruiseControlOperationReference != nil && state.GracefulActionState.CruiseControlState.IsRunningState()) {
				brokerIDs = append(brokerIDs, kafkaCluster.Spec.Brokers[i].Id)
			} else {
				// Check if the volumes are rebalancing or removing
				for _, volumeState := range state.GracefulActionState.VolumeStates {
					ccVolumeState := volumeState.CruiseControlVolumeState
					if ccVolumeState.IsDiskRemoval() || ccVolumeState.IsDiskRebalance() {
						brokerIDs = append(brokerIDs, kafkaCluster.Spec.Brokers[i].Id)
					}
				}
			}
		}
	}
	return brokerIDs
}

func isDesiredStorageValueInvalid(desired, current *corev1.PersistentVolumeClaim) bool {
	return desired.Spec.Resources.Requests.Storage().Value() < current.Spec.Resources.Requests.Storage().Value()
}

func (r *Reconciler) getBrokerHost(log logr.Logger, defaultHost string, broker banzaiv1beta1.Broker, eListener banzaiv1beta1.ExternalListenerConfig, iConfig banzaiv1beta1.IngressConfig) (string, error) {
	brokerHost := defaultHost
	portNumber := eListener.GetBrokerPort(broker.Id)

	switch eListener.GetAccessMethod() {
	case corev1.ServiceTypeNodePort:
		bConfig, err := broker.GetBrokerConfig(r.KafkaCluster.Spec)
		if err != nil {
			return "", err
		}
		if eListener.ExternalStartingPort == 0 {
			portNumber, err = r.getK8sAssignedNodeport(log, eListener.Name, broker.Id)
			if err != nil {
				return "", err
			}
		}

		if externalIP, ok := bConfig.NodePortExternalIP[eListener.Name]; ok && externalIP != "" {
			// https://kubernetes.io/docs/concepts/services-networking/service/#external-ips
			// if specific external IP is set for the NodePort service incoming traffic will be received on Service port
			// and not nodeport
			portNumber = eListener.ContainerPort
		}
		if brokerHost == "" {
			if bConfig.NodePortExternalIP[eListener.Name] == "" {
				brokerHost, err = r.getK8sAssignedNodeAddress(broker.Id, string(bConfig.NodePortNodeAddressType))
				if err != nil {
					log.Error(err, fmt.Sprintf("could not get the (%s) address of the broker's (ID: %d) node for external listener (%s) configuration",
						bConfig.NodePortNodeAddressType, broker.Id, eListener.Name))
				}
			} else {
				brokerHost = bConfig.NodePortExternalIP[eListener.Name]
			}
		} else {
			brokerHost = fmt.Sprintf("%s-%d-%s.%s%s", r.KafkaCluster.Name, broker.Id, eListener.Name, r.KafkaCluster.Namespace, brokerHost)
		}
	case corev1.ServiceTypeClusterIP:
		brokerHost = iConfig.ContourIngressConfig.GetBrokerFqdn(broker.Id)
		if brokerHost == "" {
			return "", errors.New("brokerHostnameTemplate is not set in the ingress service settings")
		}
		// TODO understand why this is not needed. Tests are failing when this is added
		// portNumber = eListener.ContainerPort
	case corev1.ServiceTypeLoadBalancer:
		if eListener.TLSEnabled() {
			brokerHost = iConfig.EnvoyConfig.GetBrokerHostname(broker.Id)
			if brokerHost == "" {
				return "", errors.New("brokerHostnameTemplate is not set in the ingress service settings")
			}
		}
	case corev1.ServiceTypeExternalName:
		return ":", errors.New("unsupported external listener access method")
	}
	return fmt.Sprintf("%s:%d", brokerHost, portNumber), nil
}

func (r *Reconciler) createExternalListenerStatuses(log logr.Logger) (map[string]banzaiv1beta1.ListenerStatusList, error) {
	extListenerStatuses := make(map[string]banzaiv1beta1.ListenerStatusList, len(r.KafkaCluster.Spec.ListenersConfig.ExternalListeners))
	for _, eListener := range r.KafkaCluster.Spec.ListenersConfig.ExternalListeners {
		var host string
		var foundLBService *corev1.Service
		var err error
		ingressConfigs, defaultControllerName, err := util.GetIngressConfigs(r.KafkaCluster.Spec, eListener)
		if err != nil {
			return nil, err
		}
		listenerStatusList := make(banzaiv1beta1.ListenerStatusList, 0, len(r.KafkaCluster.Spec.Brokers)+1)
		for iConfigName, iConfig := range ingressConfigs {
			if !util.IsIngressConfigInUse(iConfigName, defaultControllerName, r.KafkaCluster, log) {
				continue
			}
			if iConfig.HostnameOverride != "" {
				host = iConfig.HostnameOverride
			} else if eListener.GetAccessMethod() == corev1.ServiceTypeLoadBalancer {
				foundLBService, err = getServiceFromExternalListener(r.Client, r.KafkaCluster, eListener.Name, iConfigName)
				if err != nil {
					return nil, errors.WrapIfWithDetails(err, "could not get service corresponding to the external listener", "externalListenerName", eListener.Name)
				}
				lbIP, err := getLoadBalancerIP(foundLBService)
				if err != nil {
					return nil, errors.WrapIfWithDetails(err, "could not extract IP from LoadBalancer service", "externalListenerName", eListener.Name)
				}
				host = lbIP
			}

			// optionally add all brokers service to the top of the list
			if eListener.GetAccessMethod() != corev1.ServiceTypeNodePort {
				if foundLBService == nil {
					foundLBService, err = getServiceFromExternalListener(r.Client, r.KafkaCluster, eListener.Name, iConfigName)
					if err != nil {
						return nil, errors.WrapIfWithDetails(err, "could not get service corresponding to the external listener", "externalListenerName", eListener.Name)
					}
				}
				var allBrokerPort int32 = 0
				for _, port := range foundLBService.Spec.Ports {
					if port.Name == "tcp-all-broker" {
						allBrokerPort = port.Port
						break
					}
				}
				if allBrokerPort == 0 {
					return nil, errors.NewWithDetails("could not find port with name tcp-all-broker", "externalListenerName", eListener.Name)
				}
				var anyBrokerStatusName string
				if iConfigName == util.IngressConfigGlobalName {
					anyBrokerStatusName = "any-broker"
				} else {
					anyBrokerStatusName = fmt.Sprintf("any-broker-%s", iConfigName)
				}
				listenerStatus := banzaiv1beta1.ListenerStatus{
					Name:    anyBrokerStatusName,
					Address: fmt.Sprintf("%s:%d", host, allBrokerPort),
				}
				listenerStatusList = append(listenerStatusList, listenerStatus)
			}

			for _, broker := range r.KafkaCluster.Spec.Brokers {
				brokerHostPort, err := r.getBrokerHost(log, host, broker, eListener, iConfig)
				if err != nil {
					return nil, errors.WrapIfWithDetails(err, "could not get brokerHost for external listener status", "brokerID", broker.Id)
				}

				brokerConfig, err := broker.GetBrokerConfig(r.KafkaCluster.Spec)
				if err != nil {
					return nil, err
				}
				if util.ShouldIncludeBroker(brokerConfig, r.KafkaCluster.Status, int(broker.Id), defaultControllerName, iConfigName) {
					listenerStatus := banzaiv1beta1.ListenerStatus{
						Name:    fmt.Sprintf("broker-%d", broker.Id),
						Address: brokerHostPort,
					}
					listenerStatusList = append(listenerStatusList, listenerStatus)
				}
			}
		}
		// We have to sort the listener status list since the ingress config is a
		// map and we are using that for the generation
		sort.Sort(listenerStatusList)

		extListenerStatuses[eListener.Name] = listenerStatusList
	}
	return extListenerStatuses, nil
}

func (r *Reconciler) getK8sAssignedNodeport(log logr.Logger, eListenerName string, brokerId int32) (int32, error) {
	log.Info("determining automatically assigned nodeport",
		banzaiv1beta1.BrokerIdLabelKey, brokerId, "listenerName", eListenerName)
	nodePortSvc := &corev1.Service{}
	err := r.Get(context.Background(),
		types.NamespacedName{Name: fmt.Sprintf(kafkautils.NodePortServiceTemplate,
			r.KafkaCluster.GetName(), brokerId, eListenerName),
			Namespace: r.KafkaCluster.GetNamespace()}, nodePortSvc)
	if err != nil {
		return 0, errors.WrapWithDetails(err, "could not get nodeport service",
			banzaiv1beta1.BrokerIdLabelKey, brokerId, "listenerName", eListenerName)
	}
	log.V(1).Info("nodeport service successfully found",
		banzaiv1beta1.BrokerIdLabelKey, brokerId, "listenerName", eListenerName)

	var nodePort int32
	for _, port := range nodePortSvc.Spec.Ports {
		if port.Name == fmt.Sprintf("broker-%d", brokerId) {
			nodePort = port.NodePort
			break
		}
	}
	if nodePort == 0 {
		return nodePort, errorfactory.New(errorfactory.ResourceNotReady{},
			errors.New("nodeport port number is not allocated"), "nodeport number is still 0")
	}
	return nodePort, nil
}

func (r *Reconciler) getK8sAssignedNodeAddress(brokerId int32, nodeAddressType string) (string, error) {
	podList := &corev1.PodList{}
	if err := r.List(context.TODO(), podList,
		client.InNamespace(r.KafkaCluster.Namespace),
		client.MatchingLabels(apiutil.MergeLabels(apiutil.LabelsForKafka(r.KafkaCluster.Name), map[string]string{banzaiv1beta1.BrokerIdLabelKey: strconv.Itoa(int(brokerId))})),
	); err != nil {
		return "", err
	}

	switch {
	case len(podList.Items) == 0:
		return "", fmt.Errorf("could not find pod with matching brokerId: %d in namespace '%s'", brokerId, r.KafkaCluster.Namespace)
	case len(podList.Items) > 1:
		return "", fmt.Errorf("multiple pods found with brokerId: %d in namespace '%s'", brokerId, r.KafkaCluster.Namespace)
	default:
		return r.getK8sNodeIP(podList.Items[0].Spec.NodeName, nodeAddressType)
	}
}

func (r *Reconciler) getK8sNodeIP(nodeName string, nodeAddressType string) (string, error) {
	node := &corev1.Node{}
	clientNamespacedName := types.NamespacedName{Name: nodeName, Namespace: r.KafkaCluster.Namespace}
	if err := r.Get(context.TODO(), clientNamespacedName, node); err != nil {
		return "", err
	}

	addressMap := make(map[string]string)
	for _, address := range node.Status.Addresses {
		addressMap[string(address.Type)] = address.Address
	}

	if val, ok := addressMap[nodeAddressType]; ok && val != "" {
		return val, nil
	}

	return "", fmt.Errorf("could not find the node (%s)'s (%s) address", nodeName, nodeAddressType)
}

// determineControllerId returns the ID of the controller broker of the current cluster
// In KRaft mode, controller accesses are isolated from admin client (see KIP-590 for mode details),
// therefore, the KRaft metadata caches intentionally choose a random broker node to report as the controller
func (r *Reconciler) determineControllerId() (int32, error) {
	// kClient, close, err := r.kafkaClientProvider.NewFromCluster(r.Client, r.KafkaCluster)
	// if err != nil {
	return -1, errors.WrapIf(nil, "could not create Kafka client, thus could not determine controller")
	// }
	// defer close()

	// _, controllerID, err := kClient.DescribeCluster()
	// if err != nil {
	// 	return -1, errors.WrapIf(err, "could not find controller broker")
	// }

	// return controllerID, nil
}

func getPodsInTerminatingOrPendingState(items []corev1.Pod) []corev1.Pod {
	var pods []corev1.Pod
	for _, pod := range items {
		if k8sutil.IsMarkedForDeletion(pod.ObjectMeta) {
			pods = append(pods, pod)
		}
		if k8sutil.IsPodContainsPendingContainer(&pod) {
			pods = append(pods, pod)
		}
	}
	return pods
}

// pvcClaimNames returns the set of PersistentVolumeClaim names referenced by the pod's volumes.
func pvcClaimNames(pod *corev1.Pod) map[string]struct{} {
	claims := make(map[string]struct{})
	for _, v := range pod.Spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			claims[v.PersistentVolumeClaim.ClaimName] = struct{}{}
		}
	}
	return claims
}

// podUnschedulableReferencingRemovedPVC reports whether currentPod is wedged unscheduled because it
// still references a PVC that the desired pod no longer mounts — i.e. a disk that was removed from
// the broker's storage config while this pod was being (re)created, whose PVC has since been deleted
// (the pod's FailedScheduling event reads "persistentvolumeclaim ... not found"). Such a pod was
// never scheduled to a node: it holds no data and serves no traffic, so it can be deleted and
// recreated from the corrected desired spec without any availability impact — and doing so is the
// only way to break the resulting deadlock, because a never-started broker keeps the rolling-upgrade
// health gate perpetually unsatisfied, which otherwise blocks the very restart that would heal it.
// A running pod (even one with a now-stale mount) is deliberately excluded: it must go through the
// normal, health-gated rolling restart instead.
func podUnschedulableReferencingRemovedPVC(currentPod, desiredPod *corev1.Pod) bool {
	if currentPod == nil || desiredPod == nil {
		return false
	}
	// Act only on a pod that was never scheduled to a node (still Pending, no NodeName). A pod that
	// already runs — or is merely initializing on its assigned node — is not stuck on a missing PVC.
	if currentPod.Status.Phase != corev1.PodPending || currentPod.Spec.NodeName != "" {
		return false
	}
	desiredClaims := pvcClaimNames(desiredPod)
	for claim := range pvcClaimNames(currentPod) {
		if _, ok := desiredClaims[claim]; !ok {
			return true
		}
	}
	return false
}

// controllersBlockingRollingUpgrade returns the not-Ready controller broker IDs that must block the
// rolling upgrade before currentPod is deleted, or nil when the upgrade may proceed. The quorum-readiness
// gate applies only when the cluster is in KRaft mode AND currentPod is itself a controller node:
// restarting a broker-only node cannot cost the metadata quorum its majority (brokers are not voters),
// so broker restarts are gated by the data-plane health check instead, not by controller readiness.
func controllersBlockingRollingUpgrade(kRaftMode bool, pods []corev1.Pod, currentPod *corev1.Pod) []string {
	if !kRaftMode || currentPod.Labels[banzaiv1beta1.IsControllerNodeKey] != configValueTrue {
		return nil
	}
	return notReadyControllerBrokerIDs(pods, currentPod)
}

// notReadyControllerBrokerIDs returns the broker IDs of KRaft controller pods (broker id label of pods
// labeled isControllerNode=true) that are not Ready, excluding the pod currently being reconciled.
// A controller pod's readiness reflects its metadata-quorum membership, so a non-empty result means the
// quorum is still stabilizing and the rolling upgrade should pause before deleting another pod.
func notReadyControllerBrokerIDs(pods []corev1.Pod, currentPod *corev1.Pod) []string {
	var notReady []string
	currentBrokerID := currentPod.Labels[banzaiv1beta1.BrokerIdLabelKey]
	for i := range pods {
		pod := &pods[i]
		if pod.Labels[banzaiv1beta1.BrokerIdLabelKey] == currentBrokerID {
			continue
		}
		if pod.Labels[banzaiv1beta1.IsControllerNodeKey] != configValueTrue {
			continue
		}
		if !isPodReady(pod) {
			notReady = append(notReady, pod.Labels[banzaiv1beta1.BrokerIdLabelKey])
		}
	}
	return notReady
}

// isPodReady reports whether the pod's Ready condition is true.
func isPodReady(pod *corev1.Pod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

// isDynamicKRaftControllerQuorum reports whether any controller-role broker has opted into a dynamic
// KRaft controller quorum (kraft.dynamicControllerQuorum.enabled). Evaluated once per reconcile.
func isDynamicKRaftControllerQuorum(kafkaCluster *banzaiv1beta1.KafkaCluster, log logr.Logger) bool {
	for _, b := range kafkaCluster.Spec.Brokers {
		brokerConfig, err := b.GetBrokerConfig(kafkaCluster.Spec)
		if err != nil {
			continue
		}
		if brokerConfig.IsControllerNode() && shouldUseDynamicKRaftQuorum(getBrokerReadOnlyConfig(b, kafkaCluster, log)) {
			return true
		}
	}
	return false
}

// anyControllerPodReady reports whether at least one KRaft controller pod is Ready (reporting a
// leader/follower raft state), which indicates the dynamic controller quorum has formed.
func anyControllerPodReady(pods []corev1.Pod) bool {
	for i := range pods {
		pod := &pods[i]
		if pod.Labels[banzaiv1beta1.IsControllerNodeKey] == configValueTrue && isPodReady(pod) {
			return true
		}
	}
	return false
}

func (r *Reconciler) getBrokerAz(pod *corev1.Pod, kafkaBrokerAvailabilityZoneMap map[int32]string) (string, error) {
	brokerId, err := strconv.ParseInt(pod.Labels[banzaiv1beta1.BrokerIdLabelKey], 10, 32)
	if err != nil {
		return "", err
	}
	return kafkaBrokerAvailabilityZoneMap[int32(brokerId)], nil
}

func getServiceFromExternalListener(client client.Client, cluster *banzaiv1beta1.KafkaCluster,
	eListenerName string, ingressConfigName string) (*corev1.Service, error) {
	foundLBService := &corev1.Service{}
	var iControllerServiceName string
	switch cluster.Spec.GetIngressController() {
	case envoyutils.IngressControllerName:
		if ingressConfigName == util.IngressConfigGlobalName {
			iControllerServiceName = fmt.Sprintf(envoyutils.EnvoyServiceName, eListenerName, cluster.GetName())
			iControllerServiceName = strings.ReplaceAll(iControllerServiceName, "_", "-")
		} else {
			iControllerServiceName = fmt.Sprintf(envoyutils.EnvoyServiceNameWithScope, eListenerName, ingressConfigName, cluster.GetName())
			iControllerServiceName = strings.ReplaceAll(iControllerServiceName, "_", "-")
		}
	case contourutils.IngressControllerName:
		if ingressConfigName == util.IngressConfigGlobalName {
			iControllerServiceName = fmt.Sprintf(contourutils.ContourServiceName, eListenerName, cluster.GetName())
			iControllerServiceName = strings.ReplaceAll(iControllerServiceName, "_", "-")
		} else {
			iControllerServiceName = fmt.Sprintf(contourutils.ContourServiceNameWithScope, eListenerName, ingressConfigName, cluster.GetName())
			iControllerServiceName = strings.ReplaceAll(iControllerServiceName, "_", "-")
		}
	}

	err := client.Get(context.TODO(), types.NamespacedName{Name: iControllerServiceName, Namespace: cluster.GetNamespace()}, foundLBService)
	if err != nil {
		return nil, errors.WrapIfWithDetails(err, "could not get LoadBalancer service", "serviceName", iControllerServiceName)
	}
	return foundLBService, nil
}

// firstRunningBrokerOutsideSpec reports whether any broker with a running pod (runningBrokers, keyed by
// BrokerIdLabelKey value) is absent from desiredBrokers, returning its ID for logging. Such a broker is
// outside the per-broker reconcile loop entirely (see reorderBrokers) - e.g. one dropped from spec.Brokers
// while its removal is still pending Cruise Control's data migration - so it never receives a replacement
// address on the other Service-addressing scheme. Iteration order over the map is nondeterministic, but
// finding any single one is enough for callers that only need to know whether it is safe to proceed.
func firstRunningBrokerOutsideSpec(runningBrokers map[string]struct{}, desiredBrokers []banzaiv1beta1.Broker) (string, bool) {
	inSpec := make(map[string]struct{}, len(desiredBrokers))
	for _, b := range desiredBrokers {
		inSpec[strconv.Itoa(int(b.Id))] = struct{}{}
	}
	for id := range runningBrokers {
		if _, ok := inSpec[id]; !ok {
			return id, true
		}
	}
	return "", false
}

// reorderBrokers returns the KafkaCluster brokers list reordered for reconciliation such that:
//   - the controller broker is reconciled last
//   - prioritize missing broker pods where downscale operation has not been finished yet to give bigger chance to be scheduled and downscale operation to be continued
//   - prioritize upscale in order to allow upscaling the cluster even when there is a stuck RU
//   - prioritize missing broker pods to be able for escaping from offline partitions, not all replicas in sync which
//     could stall RU flow
func reorderBrokers(runningBrokers, boundPersistentVolumeClaims map[string]struct{}, desiredBrokers []banzaiv1beta1.Broker, brokersState map[string]banzaiv1beta1.BrokerState, controllerBrokerID int32, log logr.Logger) []banzaiv1beta1.Broker {
	brokersReconcilePriority := make(map[string]brokerReconcilePriority, len(desiredBrokers))
	missingBrokerDownScaleRunning := make(map[string]struct{})
	// logic for handling that case when a broker pod is removed before downscale operation completed
	for id, brokerState := range brokersState {
		_, running := runningBrokers[id]
		_, pvcPresent := boundPersistentVolumeClaims[id]
		ccState := brokerState.GracefulActionState.CruiseControlState
		if !running && (ccState == banzaiv1beta1.GracefulDownscaleRequired || ccState == banzaiv1beta1.GracefulDownscaleRunning) {
			log.Info("missing broker found with incomplete downscale operation", banzaiv1beta1.BrokerIdLabelKey, id)
			if pvcPresent {
				unfinishedBroker, err := util.GetBrokerFromBrokerConfigurationBackup(brokerState.ConfigurationBackup)
				if err != nil {
					log.Error(err, "unable to restore broker configuration from configuration backup", banzaiv1beta1.BrokerIdLabelKey, id)
					continue
				}
				log.Info("re-creating broker pod to continue downscale operation", banzaiv1beta1.BrokerIdLabelKey, id)
				missingBrokerDownScaleRunning[id] = struct{}{}
				desiredBrokers = append(desiredBrokers, unfinishedBroker)
			} else {
				log.Info("pvc is missing, unable to reconstruct missing broker pod", banzaiv1beta1.BrokerIdLabelKey, id)
			}
		}
	}

	for _, b := range desiredBrokers {
		brokerID := fmt.Sprintf("%d", b.Id)
		brokersReconcilePriority[brokerID] = nonControllerBrokerReconcilePriority

		if _, ok := missingBrokerDownScaleRunning[brokerID]; ok {
			brokersReconcilePriority[brokerID] = missingBrokerDownScaleRunningPriority
		} else if _, ok := brokersState[brokerID]; !ok {
			brokersReconcilePriority[brokerID] = newBrokerReconcilePriority
		} else if _, ok := runningBrokers[brokerID]; !ok {
			brokersReconcilePriority[brokerID] = missingBrokerReconcilePriority
		} else if b.Id == controllerBrokerID {
			brokersReconcilePriority[brokerID] = controllerBrokerReconcilePriority
		}
	}

	reorderedBrokers := make([]banzaiv1beta1.Broker, 0, len(desiredBrokers))
	// copy desiredBrokers from KafkaCluster CR for ordering
	reorderedBrokers = append(reorderedBrokers, desiredBrokers...)

	// sort brokers by weight
	sort.SliceStable(reorderedBrokers, func(i, j int) bool {
		brokerID1 := fmt.Sprintf("%d", reorderedBrokers[i].Id)
		brokerID2 := fmt.Sprintf("%d", reorderedBrokers[j].Id)

		return brokersReconcilePriority[brokerID1] < brokersReconcilePriority[brokerID2]
	})

	return reorderedBrokers
}

func generateServicePortForIListeners(listeners []banzaiv1beta1.InternalListenerConfig) []corev1.ServicePort {
	var usedPorts []corev1.ServicePort
	for _, iListener := range listeners {
		usedPorts = append(usedPorts, corev1.ServicePort{
			Name:       strings.ReplaceAll(iListener.GetListenerServiceName(), "_", "-"),
			Port:       iListener.ContainerPort,
			TargetPort: intstr.FromInt(int(iListener.ContainerPort)),
			Protocol:   corev1.ProtocolTCP,
		})
	}
	return usedPorts
}

func generateServicePortForEListeners(listeners []banzaiv1beta1.ExternalListenerConfig) []corev1.ServicePort {
	var usedPorts []corev1.ServicePort
	for _, eListener := range listeners {
		usedPorts = append(usedPorts, corev1.ServicePort{
			Name:       strings.ReplaceAll(eListener.GetListenerServiceName(), "_", "-"),
			Protocol:   corev1.ProtocolTCP,
			Port:       eListener.ContainerPort,
			TargetPort: intstr.FromInt(int(eListener.ContainerPort)),
		})
	}
	return usedPorts
}

func generateServicePortForAdditionalPorts(containerPorts []corev1.ContainerPort) []corev1.ServicePort {
	var usedPorts []corev1.ServicePort
	for _, containerPort := range containerPorts {
		usedPorts = append(usedPorts, corev1.ServicePort{
			Name:       containerPort.Name,
			Protocol:   containerPort.Protocol,
			Port:       containerPort.ContainerPort,
			TargetPort: intstr.FromInt(int(containerPort.ContainerPort)),
		})
	}
	return usedPorts
}

func (r *Reconciler) isController(brokerId int32) (bool, error) {
	for _, broker := range r.KafkaCluster.Spec.Brokers {
		if broker.Id == brokerId {
			brokerConfig, err := broker.GetBrokerConfig(r.KafkaCluster.Spec)
			if err != nil {
				return false, errors.WrapIf(err, "failed to reconcile resource")
			}
			return brokerConfig.IsControllerNode(), nil
		}
	}
	return false, errors.NewWithDetails("could not find broker in the spec", "brokerId", brokerId)
}
