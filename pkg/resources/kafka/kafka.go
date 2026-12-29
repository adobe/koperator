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
	"maps"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"emperror.dev/errors"
	ccTypes "github.com/banzaicloud/go-cruise-control/pkg/types"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/util/flowcontrol"
	"sigs.k8s.io/controller-runtime/pkg/client"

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
	jmxExporterJar     = jmxVolumePath + "jmx_prometheus.jar"
	jmxConfigPath      = "/etc/jmx-exporter/"
	jmxVolumeName      = "jmx-jar-data"
	MetricsHealthCheck = "/-/healthy"
	MetricsPort        = 9020

	metricsPortName                     = "metrics"
	clusterIDEnvVarName                 = "CLUSTER_ID"
	kraftStorageFormatFlagEnvVarName    = "KRAFT_STORAGE_FORMAT_FLAG"
	kraftEnforceDynamicQuorumEnvVarName = "KRAFT_ENFORCE_DYNAMIC_QUORUM"
	extensionsVolumeName                = "extensions"
	configValueTrue                     = "true"

	// missingBrokerDownScaleRunningPriority the priority is used  for missing brokers where there is an incomplete downscale operation
	missingBrokerDownScaleRunningPriority brokerReconcilePriority = iota
	// newBrokerReconcilePriority the priority used  for brokers that were just added to the cluster used to define its priority in the reconciliation order
	newBrokerReconcilePriority
	// missingBrokerReconcilePriority the priority used for missing brokers used to define its priority in the reconciliation order
	missingBrokerReconcilePriority
	// recoveryBrokerPodReconcilePriority prioritizes failed or never-started Pending pods ahead of healthy brokers so recovery runs before rolling-upgrade checks
	recoveryBrokerPodReconcilePriority
	// stoppedHelperBrokerPodReconcilePriority prioritizes in-spec brokers with a stopped helper container behind failed/Pending recovery and ahead of healthy brokers
	stoppedHelperBrokerPodReconcilePriority
	// nonControllerBrokerReconcilePriority the priority used for running non-controller brokers used to define its priority in the reconciliation order
	nonControllerBrokerReconcilePriority
	// controllerBrokerReconcilePriority the priority used for controller broker used to define its priority in the reconciliation order
	controllerBrokerReconcilePriority
	// brokerOnlyReconcilePriority the priority used for running KRaft nodes that cannot become the controller
	brokerOnlyReconcilePriority
)

// Reconciler implements the Component Reconciler
type Reconciler struct {
	resources.Reconciler
	kafkaClientProvider        kafkaclient.Provider
	CruiseControlScalerFactory func(ctx context.Context, kafkaCluster *banzaiv1beta1.KafkaCluster) (scale.CruiseControlScaler, error)
	podRecoveryBackoff         *PodRecoveryBackoff
	diskDrainBackoff           *flowcontrol.Backoff
	now                        func() time.Time
	pass                       passState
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
		podRecoveryBackoff:         NewPodRecoveryBackoff(),
		diskDrainBackoff:           NewDiskDrainBackoff(),
		now:                        time.Now,
	}
}

// WithPodRecoveryBackoff configures per-broker backoff for repeated failed pod replacements.
func (r *Reconciler) WithPodRecoveryBackoff(backoff *PodRecoveryBackoff) *Reconciler {
	r.podRecoveryBackoff = backoff
	return r
}

// WithDiskDrainBackoff configures the backoff for repeated drains of a disk.
func (r *Reconciler) WithDiskDrainBackoff(backoff *flowcontrol.Backoff) *Reconciler {
	r.diskDrainBackoff = backoff
	return r
}

type brokerUnrestorableError struct {
	err error
}

func (e *brokerUnrestorableError) Error() string { return e.err.Error() }
func (e *brokerUnrestorableError) Unwrap() error { return e.err }

func getCreatedPvcForBroker(
	ctx context.Context,
	c client.Reader,
	volumeStates map[string]banzaiv1beta1.VolumeState,
	leavingLogDirs map[string]struct{},
	brokerID int32,
	storageConfigs []banzaiv1beta1.StorageConfig,
	cluster *banzaiv1beta1.KafkaCluster) ([]corev1.PersistentVolumeClaim, error) {
	foundPvcList := &corev1.PersistentVolumeClaimList{}
	matchingLabels := client.MatchingLabels(
		apiutil.MergeLabels(
			apiutil.LabelsForKafka(cluster.Name),
			map[string]string{banzaiv1beta1.BrokerIdLabelKey: fmt.Sprintf("%d", brokerID)},
		),
	)
	err := c.List(ctx, foundPvcList, client.ListOption(client.InNamespace(cluster.Namespace)), client.ListOption(matchingLabels))
	if err != nil {
		return nil, err
	}
	pvcs := kafkautils.FilterClusterDataPVCs(foundPvcList.Items, cluster)

	if leavingLogDirs != nil {
		storageConfigs = slices.DeleteFunc(slices.Clone(storageConfigs), func(sc banzaiv1beta1.StorageConfig) bool {
			_, inLogDirs := leavingLogDirs[util.StorageConfigKafkaMountPath(sc.MountPath)]
			return !inLogDirs
		})
		pvcs = slices.DeleteFunc(pvcs, func(pvc corev1.PersistentVolumeClaim) bool {
			if pvc.DeletionTimestamp != nil {
				return true
			}
			_, inLogDirs := leavingLogDirs[util.StorageConfigKafkaMountPath(pvc.GetAnnotations()[kafkautils.MountPathAnnotationKey])]
			return !inLogDirs
		})
	}

	var missing []string
	for i := range storageConfigs {
		if storageConfigs[i].PvcSpec == nil {
			continue
		}

		found := false
		for j := range pvcs {
			if storageConfigs[i].MountPath == pvcs[j].GetAnnotations()[kafkautils.MountPathAnnotationKey] {
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, storageConfigs[i].MountPath)
		}
	}
	if len(missing) > 0 {
		return nil, &brokerUnrestorableError{
			err: errors.NewWithDetails("broker mount paths missing persistent volume claim",
				banzaiv1beta1.BrokerIdLabelKey, brokerID, "mount paths", missing),
		}
	}

	// Only mount the disks the broker currently wants. For an in-spec broker, a PVC for a disk
	// removed from storageConfigs is included only while its removal is still in progress
	// (keepRemovedVolume), so Cruise Control can finish draining it without baking a disappearing
	// PVC into a recreated pod. For a leaving broker, pvcs is already filtered to non-terminating
	// PVCs present in its existing ConfigMap's log.dirs.
	desiredMountPaths := desiredStorageMountPaths(storageConfigs)
	brokerPvcs := make([]corev1.PersistentVolumeClaim, 0, len(pvcs))
	for i := range pvcs {
		pvc := &pvcs[i]
		mountPath := pvc.GetAnnotations()[kafkautils.MountPathAnnotationKey]
		if _, desired := desiredMountPaths[mountPath]; leavingLogDirs != nil || desired || kafkautils.KeepRemovedVolume(volumeStates, mountPath) {
			brokerPvcs = append(brokerPvcs, *pvc)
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
	r.pass = passState{}
	defer r.closeKafkaClient()

	log.V(1).Info("broker rack map", "kafkaBrokerAvailabilityZoneMap", getBrokerAzMap(r.KafkaCluster))

	ctx := context.Background()
	if err := k8sutil.UpdateBrokerConfigurationBackup(r.Client, r.KafkaCluster); err != nil {
		log.Error(err, "failed to update broker configuration backup")
	}

	if err := r.reconcileClusterServicesAndPDBs(log); err != nil {
		return err
	}

	if err := r.cancelRemovalOfReturnedBrokers(ctx, log); err != nil {
		return errors.WrapIf(err, "failed to reconcile resource")
	}

	if err := r.cancelDiskOperationsOfRemovedBrokers(ctx, log); err != nil {
		return errors.WrapIf(err, "failed to reconcile resource")
	}

	// Handle Pod delete
	var result passResult
	err := r.reconcileKafkaPodDelete(ctx, log)
	if err != nil {
		if errors.As(err, &errorfactory.CruiseControlNotReady{}) {
			result.deferredDeleteErr = errors.WrapIf(err, "failed to reconcile resource")
		} else {
			return errors.WrapIf(err, "failed to reconcile resource")
		}
	}

	extListenerStatuses, intListenerStatuses, controllerIntListenerStatuses, err := r.reconcileListenersAndPKI(ctx, log)
	if err != nil {
		return err
	}

	// We need to grab names for servers and client in case user is enabling ACLs
	// That way we can continue to manage topics and users
	clientPass, serverPasses, superUsers, err := r.getPasswordKeysAndSuperUsers()
	if err != nil {
		return err
	}

	brokersVolumes, hasControllerNodes, err := r.desiredBrokerPVCs()
	if err != nil {
		return err
	}
	var brokerPods corev1.PodList
	matchingLabels := client.MatchingLabels(apiutil.LabelsForKafka(r.KafkaCluster.Name))
	err = r.DirectClient.List(ctx, &brokerPods, client.ListOption(client.InNamespace(r.KafkaCluster.Namespace)), client.ListOption(matchingLabels))
	if err != nil {
		return errors.WrapIf(err, "failed to list broker pods that belong to Kafka cluster")
	}

	podStates := r.collectBrokerPodStates(brokerPods.Items)

	if len(brokersVolumes) > 0 {
		var err error
		result.diskRemovalPending, err = r.reconcileKafkaPvc(ctx, log, brokersVolumes)
		if err != nil {
			return errors.WrapIfWithDetails(err, "failed to reconcile resource", "resources", "PersistentVolumeClaim")
		}
	}

	// Every check that can keep data has run by now.
	if err := r.recordRetainedData(ctx, result.deferredDeleteErr != nil); err != nil {
		return err
	}

	var pvcList corev1.PersistentVolumeClaimList
	err = r.List(ctx, &pvcList, client.ListOption(client.InNamespace(r.KafkaCluster.Namespace)), client.ListOption(matchingLabels))
	if err != nil {
		return errors.WrapIf(err, "failed to list broker pvcs that belong to Kafka cluster")
	}

	boundPersistentVolumeClaims := make(map[string]struct{})
	for _, pvc := range kafkautils.FilterClusterDataPVCs(pvcList.Items, r.KafkaCluster) {
		brokerID := pvc.GetLabels()[banzaiv1beta1.BrokerIdLabelKey]
		if pvc.Status.Phase == corev1.ClaimBound {
			boundPersistentVolumeClaims[brokerID] = struct{}{}
		}
	}

	// A pass that restarts no broker does not need to know the controller.
	controllerID := int32(-1)
	if !result.recoveryOnly() {
		controllerID = r.activeController(brokerPods.Items, log)
	}

	quorumVoters, quorumBootstrapServers, standaloneBootstrapControllerID, err := r.reconcileKRaftQuorum(ctx, log,
		controllerIntListenerStatuses, hasControllerNodes, brokerPods.Items)
	if err != nil {
		return err
	}

	pendingBrokersForRecovery := r.findPendingBrokersForRecovery(ctx, log, podStates.neverStartedPending, standaloneBootstrapControllerID)
	brokerPodsForRecoveryCheck := make(map[string]struct{}, len(podStates.failed)+len(pendingBrokersForRecovery))
	for id := range podStates.failed {
		brokerPodsForRecoveryCheck[id] = struct{}{}
	}
	for id := range pendingBrokersForRecovery {
		brokerPodsForRecoveryCheck[id] = struct{}{}
	}

	reorderedBrokers := reorderBrokers(podStates.existing, brokerPodsForRecoveryCheck, podStates.stoppedHelper, boundPersistentVolumeClaims, r.KafkaCluster.Spec.Brokers, r.KafkaCluster.Status.BrokersState, controllerID, r.brokerOnlyNodes(), log)

	if err := r.publishNotReadyBrokers(ctx, result.recoveryOnly()); err != nil {
		return err
	}

	brokerStatus, err := r.reconcileBrokers(ctx, log, reorderedBrokers, podStates, pendingBrokersForRecovery, brokerInputs{
		quorumVoters:                    quorumVoters,
		quorumBootstrapServers:          quorumBootstrapServers,
		standaloneBootstrapControllerID: standaloneBootstrapControllerID,
		extListenerStatuses:             extListenerStatuses,
		intListenerStatuses:             intListenerStatuses,
		controllerIntListenerStatuses:   controllerIntListenerStatuses,
		serverPasses:                    serverPasses,
		clientPass:                      clientPass,
		superUsers:                      superUsers,
	}, &result)
	if err != nil {
		return err
	}

	if err := result.stop(r.KafkaCluster); err != nil {
		return err
	}

	if err = r.reconcileClusterWideDynamicConfig(); err != nil {
		return err
	}

	if err := r.updateStatusWithDockerImageAndVersion(brokerStatus, log); err != nil {
		return err
	}

	if err := r.cleanupServiceTopology(ctx, log, podStates.existing, reorderedBrokers); err != nil {
		return err
	}

	if err := result.end(len(r.pass.retained) > 0 || r.pass.unregisterErr != nil); err != nil {
		return err
	}

	log.V(1).Info("Reconciled")

	return nil
}

// reconcileClusterServicesAndPDBs reconciles the Services and PodDisruptionBudgets that cover more than one broker.
func (r *Reconciler) reconcileClusterServicesAndPDBs(log logr.Logger) error {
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

	return nil
}

// reconcileListenersAndPKI writes the listener statuses and sets up the PKI. It returns the statuses of the external
// listeners, of the internal listeners and of the controller listeners.
func (r *Reconciler) reconcileListenersAndPKI(ctx context.Context, log logr.Logger) (external, internal, controller map[string]banzaiv1beta1.ListenerStatusList, err error) {
	extListenerStatuses, err := r.createExternalListenerStatuses(log)
	if err != nil {
		return nil, nil, nil, errors.WrapIf(err, "could not update status for external listeners")
	}
	intListenerStatuses, controllerIntListenerStatuses, err := k8sutil.CreateInternalListenerStatuses(r.KafkaCluster, extListenerStatuses)
	if err != nil {
		return nil, nil, nil, errors.WrapIf(err, "failed to get listener statuses")
	}
	err = k8sutil.UpdateListenerStatuses(ctx, r.Client, r.KafkaCluster, intListenerStatuses, extListenerStatuses)
	if err != nil {
		return nil, nil, nil, errors.WrapIf(err, "failed to update listener statuses")
	}

	// Setup the PKI if using SSL
	if r.KafkaCluster.Spec.ListenersConfig.SSLSecrets != nil {
		// reconcile the PKI
		if err := pki.GetPKIManager(r.Client, r.KafkaCluster, banzaiv1beta1.PKIBackendProvided).ReconcilePKI(ctx, extListenerStatuses); err != nil {
			return nil, nil, nil, err
		}
	}

	return extListenerStatuses, intListenerStatuses, controllerIntListenerStatuses, nil
}

// desiredBrokerPVCs returns the PVCs that the spec asks for, by broker ID, and whether any broker is a controller.
func (r *Reconciler) desiredBrokerPVCs() (map[string][]*corev1.PersistentVolumeClaim, bool, error) {
	brokersVolumes := make(map[string][]*corev1.PersistentVolumeClaim, len(r.KafkaCluster.Spec.Brokers))
	hasControllerNodes := false
	for _, broker := range r.KafkaCluster.Spec.Brokers {
		brokerConfig, err := broker.GetBrokerConfig(r.KafkaCluster.Spec)
		if err != nil {
			return nil, false, errors.WrapIf(err, "failed to reconcile resource")
		}
		hasControllerNodes = hasControllerNodes || brokerConfig.IsControllerNode()

		var brokerVolumes []*corev1.PersistentVolumeClaim
		for index, storage := range brokerConfig.StorageConfigs {
			if storage.PvcSpec == nil && storage.EmptyDir == nil {
				return nil, false, errors.NewWithDetails("invalid storage config, either 'pvcSpec' or 'emptyDir' has to be set",
					banzaiv1beta1.BrokerIdLabelKey, broker.Id, kafkautils.MountPathAnnotationKey, storage.MountPath)
			}
			if storage.PvcSpec == nil {
				continue
			}
			o, err := r.pvc(broker.Id, index, storage, brokerConfig, r.KafkaCluster.Spec.KRaftMode)
			if err != nil {
				return nil, false, errors.WrapIfWithDetails(err, "failed to generate resource", "resources", "PersistentVolumeClaim")
			}
			brokerVolumes = append(brokerVolumes, o)
		}
		if len(brokerVolumes) > 0 {
			brokersVolumes[strconv.Itoa(int(broker.Id))] = brokerVolumes
		}
	}

	return brokersVolumes, hasControllerNodes, nil
}

// activeController returns the ID of the active controller, or -1 if it is not known. That only affects the order of the
// restarts, so an error does not stop the reconcile.
func (r *Reconciler) activeController(brokerPods []corev1.Pod, log logr.Logger) int32 {
	// Do not wait for Kafka while the cluster is created.
	if !slices.ContainsFunc(brokerPods, func(pod corev1.Pod) bool { return isPodServing(&pod) }) {
		return -1
	}
	kClient, err := r.kafkaClient()
	if err != nil {
		return -1
	}
	controllerID, err := kClient.ActiveController(r.KafkaCluster.Spec.KRaftMode)
	if err != nil {
		log.Info("could not determine the active controller, so it may not be restarted last", "error", err.Error())
		return -1
	}
	return controllerID
}

// brokerOnlyNodes returns the IDs of the KRaft nodes that cannot become the active controller.
func (r *Reconciler) brokerOnlyNodes() map[string]bool {
	ids := map[string]bool{}
	for _, broker := range r.KafkaCluster.Spec.Brokers {
		if config, err := broker.GetBrokerConfig(r.KafkaCluster.Spec); err == nil && r.KafkaCluster.Spec.KRaftMode && config.IsBrokerOnlyNode() {
			ids[strconv.Itoa(int(broker.Id))] = true
		}
	}
	return ids
}

// reconcileKRaftQuorum keeps the cluster ID and the bootstrap state of the quorum in the status, and returns the
// quorum voters, the bootstrap servers and the ID of the controller that formats a new dynamic quorum, or -1.
func (r *Reconciler) reconcileKRaftQuorum(ctx context.Context, log logr.Logger,
	controllerIntListenerStatuses map[string]banzaiv1beta1.ListenerStatusList, hasControllerNodes bool,
	brokerPods []corev1.Pod) ([]string, []string, int32, error) {
	var quorumVoters, quorumBootstrapServers []string
	var err error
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
				return nil, nil, -1, errors.WrapIfWithDetails(updateErr, "could not update KRaftDynamicQuorumBootstrapped status",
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
				return nil, nil, -1, errors.WrapIfWithDetails(err, "could not update ClusterID status",
					"component", componentName,
					"clusterName", r.KafkaCluster.Name,
					"clusterNamespace", r.KafkaCluster.Namespace)
			}
		}

		quorumVoters, err = generateQuorumVoters(r.KafkaCluster, controllerIntListenerStatuses)
		if err != nil {
			return nil, nil, -1, errors.WrapIfWithDetails(err,
				"failed to generate quorum voters configuration",
				"component", componentName,
				"clusterName", r.KafkaCluster.GetName(),
				"clusterNamespace", r.KafkaCluster.GetNamespace())
		}

		quorumBootstrapServers, err = generateQuorumBootstrapServers(r.KafkaCluster, controllerIntListenerStatuses)
		if err != nil {
			return nil, nil, -1, errors.WrapIfWithDetails(err,
				"failed to generate quorum bootstrap servers configuration",
				"component", componentName,
				"clusterName", r.KafkaCluster.GetName(),
				"clusterNamespace", r.KafkaCluster.GetNamespace())
		}

		// Once the dynamic KRaft quorum has formed (any controller pod reports Ready, i.e. a leader/follower
		// raft state), persist KRaftDynamicQuorumBootstrapped before building pods or running the broker loop
		// so early returns (e.g. recovery backoff) cannot leave --standalone enabled and cause split-brain.
		dynamicQuorum = isDynamicKRaftControllerQuorum(r.KafkaCluster, log)
		if dynamicQuorum && !r.KafkaCluster.Status.KRaftDynamicQuorumBootstrapped && anyControllerPodReady(r.KafkaCluster, brokerPods) {
			r.KafkaCluster.Status.KRaftDynamicQuorumBootstrapped = true
			if updateErr := r.Client.Status().Update(ctx, r.KafkaCluster); updateErr != nil {
				if apierrors.IsNotFound(updateErr) {
					updateErr = r.Update(ctx, r.KafkaCluster)
				}
				if updateErr != nil {
					return nil, nil, -1, errors.WrapIfWithDetails(updateErr, "could not update KRaftDynamicQuorumBootstrapped status",
						"component", componentName,
						"clusterName", r.KafkaCluster.Name,
						"clusterNamespace", r.KafkaCluster.Namespace)
				}
			}
		}

		// Only the lowest-ID controller bootstraps a brand-new dynamic quorum with --standalone, and only
		// until the quorum has formed.
		if dynamicQuorum && !r.KafkaCluster.Status.KRaftDynamicQuorumBootstrapped {
			if minID, ok := minControllerNodeBrokerID(r.KafkaCluster.Spec); ok {
				standaloneBootstrapControllerID = minID
			}
		}
	}

	return quorumVoters, quorumBootstrapServers, standaloneBootstrapControllerID, nil
}

// brokerInputs is what the ConfigMap and pod of every broker are built from.
type brokerInputs struct {
	quorumVoters, quorumBootstrapServers []string
	standaloneBootstrapControllerID      int32
	extListenerStatuses                  map[string]banzaiv1beta1.ListenerStatusList
	intListenerStatuses                  map[string]banzaiv1beta1.ListenerStatusList
	controllerIntListenerStatuses        map[string]banzaiv1beta1.ListenerStatusList
	serverPasses                         map[string]string
	clientPass                           string
	superUsers                           []string
}

// reconcileBrokers reconciles the brokers in the given order. It records in result why the pass cannot finish, and
// returns the brokers whose version status has to be updated.
func (r *Reconciler) reconcileBrokers(ctx context.Context, log logr.Logger, brokers []banzaiv1beta1.Broker,
	podStates brokerPodStates, pendingBrokersForRecovery map[string]struct{}, in brokerInputs,
	result *passResult) (map[int32]*banzaiv1beta1.BrokerConfig, error) {
	var err error
	recoveryOnly := result.recoveryOnly()

	brokerStatus := make(map[int32]*banzaiv1beta1.BrokerConfig)
	for _, broker := range brokers {
		brokerIDStr := strconv.Itoa(int(broker.Id))
		leaving := util.GetBrokerFromKafkaClusterSpec(brokerIDStr, r.KafkaCluster.Spec) == nil

		var (
			brokerConfig *banzaiv1beta1.BrokerConfig
			configMap    *corev1.ConfigMap
			desiredPod   *corev1.Pod
		)
		if leaving {
			prepared, err := r.prepareLeavingBrokerPod(ctx, broker, log)
			if err != nil {
				var skipErr *brokerUnrestorableError
				if errors.As(err, &skipErr) {
					log.Error(skipErr, "skipping leaving broker recovery",
						banzaiv1beta1.BrokerIdLabelKey, broker.Id,
						"brokerConfigGroup", broker.BrokerConfigGroup)
					continue
				}
				return nil, err
			}
			desiredPod = prepared.pod
			brokerConfig = prepared.brokerConfig
			if !prepared.headlessServiceEnabled {
				svc := r.service(broker.Id, brokerConfig)
				if err := k8sutil.EnsureMissingObject(ctx, r.Client, client.ObjectKeyFromObject(svc), &corev1.Service{}, func() runtime.Object {
					return svc
				}, log); err != nil {
					return nil, err
				}
			}
		} else {
			keepExistingConfigMap := false
			if recoveryOnly {
				_, podExists := podStates.existing[brokerIDStr]
				_, podFailed := podStates.failed[brokerIDStr]
				if podExists && !podFailed {
					if _, podNeverStarted := podStates.neverStartedPending[brokerIDStr]; !podNeverStarted {
						continue
					}
					existingConfigMap, err := r.getBrokerConfigMap(ctx, broker.Id)
					if err != nil {
						return nil, errors.WrapIfWithDetails(err, "failed to get broker configmap", banzaiv1beta1.BrokerIdLabelKey, broker.Id)
					}
					keepExistingConfigMap = existingConfigMap != nil
					_, podRecoverablePending := pendingBrokersForRecovery[brokerIDStr]
					if !podRecoverablePending && keepExistingConfigMap {
						continue
					}
				}
			}

			brokerConfig, err = broker.GetBrokerConfig(r.KafkaCluster.Spec)
			if err != nil {
				return nil, errors.WrapIf(err, "failed to reconcile resource")
			}

			brokerState := r.KafkaCluster.Status.BrokersState[brokerIDStr]
			if !keepExistingConfigMap && (r.KafkaCluster.Spec.RackAwareness == nil || isRackRecorded(brokerState.RackAwarenessState)) {
				configMap, err = r.configMap(broker, brokerConfig, in.quorumVoters, in.quorumBootstrapServers, in.extListenerStatuses, in.intListenerStatuses, in.controllerIntListenerStatuses, in.serverPasses, in.clientPass, in.superUsers, log)
				if err != nil {
					return nil, errors.WrapIfWithDetails(err, "failed to generate broker configmap", banzaiv1beta1.BrokerIdLabelKey, broker.Id)
				}
				if err := k8sutil.Reconcile(log, r.Client, configMap, r.KafkaCluster); err != nil {
					return nil, errors.WrapIfWithDetails(err, "failed to reconcile resource", "resource", configMap.GetObjectKind().GroupVersionKind())
				}
			}

			if !keepExistingConfigMap && !r.KafkaCluster.Spec.HeadlessServiceEnabled {
				o := r.service(broker.Id, brokerConfig)
				err := k8sutil.Reconcile(log, r.Client, o, r.KafkaCluster)
				if err != nil {
					return nil, errors.WrapIfWithDetails(err, "failed to reconcile resource", "resource", o.GetObjectKind().GroupVersionKind())
				}
			}
			desiredPod, err = r.desiredPodForBroker(ctx, broker, brokerConfig, nil, in.standaloneBootstrapControllerID, r.KafkaCluster.Spec.HeadlessServiceEnabled, false, log)
			if err != nil {
				return nil, errors.WrapIfWithDetails(err, "failed to list PVC's")
			}
		}
		// Once a rolling upgrade has to wait, no other broker may be restarted in this pass.
		err = r.reconcileKafkaPod(log, desiredPod, brokerConfig, recoveryOnly || leaving || result.rollGateErr != nil)
		if err != nil {
			// Keep going: the upgrade can be waiting for a broker that comes later and still needs its ConfigMap or pod.
			if errors.As(err, &errorfactory.ReconcileRollingUpgrade{}) {
				result.rollGateErr = err
				continue
			}
			var backoffErr errorfactory.BrokerRecoveryBackoff
			if errors.As(err, &backoffErr) {
				result.addBackoff(backoffErr.RequeueAfter)
				continue
			}
			return nil, err
		}
		if recoveryOnly || leaving {
			continue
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
			result.brokerConfigErr = errors.Append(result.brokerConfigErr, err)
		}
	}

	return brokerStatus, nil
}

// cleanupServiceTopology deletes the Services of the other addressing scheme, after HeadlessServiceEnabled changed.
func (r *Reconciler) cleanupServiceTopology(ctx context.Context, log logr.Logger, existingPods map[string]struct{},
	reorderedBrokers []banzaiv1beta1.Broker) error {
	// in case HeadlessServiceEnabled is changed, delete the service that was created by the previous
	// reconcile flow. The services must be deleted at the end of the reconcile flow after the new services
	// were created and broker configurations reflecting the new services otherwise the Kafka brokers
	// won't be reachable by koperator.
	//
	// A broker outside spec.Brokers can still be needed while its removal waits on Cruise Control to finish
	// draining data. Even when the per-broker loop above recovers or recreates that leaving broker (or skips
	// it when it cannot be restored yet), it keeps its existing ConfigMap and never gets a replacement address
	// on the other addressing scheme; its only reachable address is whichever Service this reconcile is about
	// to delete. Deleting that Service out from under a broker that is still alive or being restored would
	// orphan it from the network and stall Cruise Control. Rather than reasoning about whether this particular
	// deletion happens to be safe this time, skip both service-topology transitions while any broker outside
	// spec.Brokers still has a pod or was returned by reorderBrokers, log it clearly, and let a later reconcile
	// retry once it is gone.
	if pendingBrokerID, stillPending := firstBrokerOutsideSpec(existingPods, reorderedBrokers, r.KafkaCluster.Spec.Brokers); stillPending {
		log.Info("deferring headless/non-headless service reconciliation: a broker outside spec.Brokers is still pending removal",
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

	brokerIDsFromSpec := util.SpecBrokerIDs(r.KafkaCluster.Spec.Brokers)

	managedPods := filterManagedBrokerPods(podList.Items, r.KafkaCluster)
	// Four views of the brokers, each for one step below:
	//   - removed: those that left the spec and may still have an addition to cancel, with their pod if they have one
	//   - podsDeletedFromSpec: the pods of brokers that left the spec, to drain and delete
	//   - brokerIDsWithPod: every broker that has a pod, to tell which ones have none
	//   - podlessBrokerIDs: those that left the spec and have only a status left
	removed := map[string]*corev1.Pod{}
	for brokerID := range r.KafkaCluster.Status.BrokersState {
		if !brokerIDsFromSpec[brokerID] {
			removed[brokerID] = nil
		}
	}
	podsDeletedFromSpec := make([]corev1.Pod, 0, len(managedPods))
	brokerIDsWithPod := make(map[string]struct{}, len(managedPods))
	for _, pod := range managedPods {
		id, ok := pod.Labels[banzaiv1beta1.BrokerIdLabelKey]
		if !ok {
			continue
		}
		brokerIDsWithPod[id] = struct{}{}
		if _, ok = brokerIDsFromSpec[id]; !ok {
			podsDeletedFromSpec = append(podsDeletedFromSpec, pod)
			// Cruise Control does not add controller-only nodes.
			if pod.Labels[banzaiv1beta1.ProcessRolesKey] != banzaiv1beta1.ControllerNodeProcessRole {
				removed[id] = pod.DeepCopy()
			}
		}
	}

	var ccErr error
	waiting, err := r.cancelAdditionOfRemovedBrokers(ctx, removed, log)
	if err != nil {
		if !errors.As(err, &errorfactory.CruiseControlNotReady{}) {
			return err
		}
		ccErr = err
	}

	var podlessBrokerIDs []string
	for brokerID := range r.KafkaCluster.Status.BrokersState {
		if brokerIDsFromSpec[brokerID] {
			continue
		}
		if _, hasPod := brokerIDsWithPod[brokerID]; hasPod || waiting[brokerID] {
			continue
		}
		podlessBrokerIDs = append(podlessBrokerIDs, brokerID)
	}
	sort.Strings(podlessBrokerIDs)

	if len(podsDeletedFromSpec) > 0 || len(podlessBrokerIDs) > 0 {
		if err := r.markBrokersPendingGracefulDownscale(ctx, podsDeletedFromSpec, podlessBrokerIDs, log); err != nil {
			if !errors.As(err, &errorfactory.CruiseControlNotReady{}) {
				return err
			}
			ccErr = err
		}
	}
	ccAvailable := ccErr == nil

	for i := range podsDeletedFromSpec {
		broker := &podsDeletedFromSpec[i]
		if waiting[broker.Labels[banzaiv1beta1.BrokerIdLabelKey]] {
			continue
		}
		allowed := func() bool {
			return canDeleteRemovedBroker(broker, r.KafkaCluster.Status.BrokersState, ccAvailable, log)
		}
		if err := r.removeBrokerIfSafe(ctx, broker.Labels[banzaiv1beta1.BrokerIdLabelKey], broker, allowed, ccAvailable, log); err != nil {
			return err
		}
	}
	for _, brokerID := range podlessBrokerIDs {
		drained := func() bool {
			return r.KafkaCluster.Status.BrokersState[brokerID].GracefulActionState.CruiseControlState == banzaiv1beta1.GracefulDownscaleSucceeded
		}
		if err := r.removeBrokerIfSafe(ctx, brokerID, nil, drained, ccAvailable, log); err != nil {
			return err
		}
	}
	if err := r.startDrains(ctx, log); err != nil {
		return err
	}
	r.pruneRemovedBrokerRecoveryBackoff()
	return ccErr
}

// canDeleteRemovedBroker reports whether the recorded state allows the removal. removeBrokerIfSafe also asks Kafka.
func canDeleteRemovedBroker(broker *corev1.Pod, brokersState map[string]banzaiv1beta1.BrokerState, ccAvailable bool, log logr.Logger) bool {
	brokerID := broker.Labels[banzaiv1beta1.BrokerIdLabelKey]
	// Only applicable in KRaft: a controller-only node has no corresponding Cruise Control broker,
	// so it has no graceful-downscale state to honor and can be deleted directly.
	if broker.GetLabels()[banzaiv1beta1.ProcessRolesKey] == banzaiv1beta1.ControllerNodeProcessRole {
		return true
	}

	brokerState, ok := brokersState[brokerID]
	if !ok {
		return ccAvailable
	}

	ccState := brokerState.GracefulActionState.CruiseControlState
	if ccState == banzaiv1beta1.GracefulDownscaleSucceeded {
		return true
	}
	if ccState == banzaiv1beta1.GracefulUpscaleRequired {
		// Only Cruise Control can tell if an upscaling broker already holds data.
		return ccAvailable
	}
	if ccState == banzaiv1beta1.GracefulDownscaleRunning {
		log.Info("cc task is still running for broker", banzaiv1beta1.BrokerIdLabelKey, brokerID, "CruiseControlOperationReference", brokerState.GracefulActionState.CruiseControlOperationReference)
	}
	return false
}

func (r *Reconciler) deleteRemovedBroker(ctx context.Context, brokerID string, broker *corev1.Pod, log logr.Logger) error {
	configMapName := fmt.Sprintf(brokerConfigTemplate+"-%s", r.KafkaCluster.Name, brokerID)
	if err := r.Delete(ctx, &corev1.ConfigMap{ObjectMeta: templates.ObjectMeta(configMapName, apiutil.LabelsForKafka(r.KafkaCluster.Name), r.KafkaCluster)}); err != nil {
		if apierrors.IsNotFound(err) {
			// can happen when broker was not fully initialized and now is deleted
			log.Info(fmt.Sprintf("ConfigMap for Broker %s not found. Continue", brokerID))
		} else {
			return errors.WrapIfWithDetails(err, "could not delete configmap for broker", "id", brokerID)
		}
	} else {
		log.V(1).Info("configMap for broker deleted", "configMap name", configMapName, banzaiv1beta1.BrokerIdLabelKey, brokerID)
	}

	if !r.KafkaCluster.Spec.HeadlessServiceEnabled {
		serviceName := fmt.Sprintf("%s-%s", r.KafkaCluster.Name, brokerID)
		if err := r.Delete(ctx, &corev1.Service{ObjectMeta: templates.ObjectMeta(serviceName, apiutil.LabelsForKafka(r.KafkaCluster.Name), r.KafkaCluster)}); err != nil {
			if apierrors.IsNotFound(err) {
				// can happen when broker was not fully initialized and now is deleted
				log.Info(fmt.Sprintf("Service for Broker %s not found. Continue", brokerID))
			} else {
				return errors.WrapIfWithDetails(err, "could not delete service for broker", "id", brokerID)
			}
		} else {
			log.V(1).Info("service for broker deleted", "service name", serviceName, banzaiv1beta1.BrokerIdLabelKey, brokerID)
		}
	}

	if err := r.deleteBrokerPodPVCs(ctx, brokerID, log); err != nil {
		return err
	}

	if broker != nil {
		// Record first that the broker is drained: a pod that cannot be deleted, or a status that stays, then does not
		// fall back to Cruise Control.
		if r.KafkaCluster.Status.BrokersState[brokerID].GracefulActionState.CruiseControlState != banzaiv1beta1.GracefulDownscaleSucceeded {
			if err := k8sutil.UpdateBrokerStatus(r.Client, []string{brokerID}, r.KafkaCluster, k8sutil.SetGracefulActionState(
				banzaiv1beta1.GracefulActionState{CruiseControlState: banzaiv1beta1.GracefulDownscaleSucceeded}), log); err != nil {
				return errors.WrapIfWithDetails(err, "could not update status for broker", "id", brokerID)
			}
		}
		if err := r.Delete(ctx, broker, client.Preconditions{UID: &broker.UID}); err != nil {
			if !apierrors.IsNotFound(err) {
				return errors.WrapIfWithDetails(err, "could not delete broker", "id", brokerID)
			}
			log.Info(fmt.Sprintf("Pod for Broker %s not found. Continue", brokerID))
		} else {
			log.Info("broker pod deleted", banzaiv1beta1.BrokerIdLabelKey, brokerID, "pod", broker.GetName())
		}
	}

	if r.KafkaCluster.Spec.KRaftMode {
		if broker != nil {
			// Kafka may only forget a broker that is gone. The status stays until a reconcile finds no pod.
			return nil
		}
		if err := r.unregisterBroker(brokerID); err != nil {
			// The status stays, and the reconcile ends with a requeue to try again.
			log.Error(err, "could not unregister the removed broker from Kafka", banzaiv1beta1.BrokerIdLabelKey, brokerID)
			r.pass.unregisterErr = err
			return nil
		}
	}

	if err := k8sutil.DeleteBrokerStatus(r.Client, brokerID, r.KafkaCluster, log); err != nil {
		return errors.WrapIfWithDetails(err, "could not delete status for broker", "id", brokerID)
	}
	return nil
}

// unregisterBroker makes Kafka forget a removed broker. A registration that stays can block a later upgrade of the
// feature versions.
func (r *Reconciler) unregisterBroker(brokerID string) error {
	id, err := strconv.ParseInt(brokerID, 10, 32)
	if err != nil {
		return err
	}
	kClient, err := r.kafkaClient()
	if err != nil {
		return err
	}
	return kClient.UnregisterBroker(int32(id))
}

func (r *Reconciler) availableBrokersFromCruiseControl(ctx context.Context, log logr.Logger) ([]string, error) {
	cc, err := r.CruiseControlScalerFactory(ctx, r.KafkaCluster)
	if err != nil {
		return nil, errorfactory.New(errorfactory.CruiseControlNotReady{}, err,
			"failed to initialize Cruise Control Scaler", "cruise control url", scale.CruiseControlURLFromKafkaCluster(r.KafkaCluster))
	}

	brokerStates := []scale.KafkaBrokerState{
		scale.KafkaBrokerNew,
		scale.KafkaBrokerAlive,
		scale.KafkaBrokerDemoted,
		scale.KafkaBrokerBadDisks,
		// Cruise Control can rebuild the replicas of a dead broker from the other copies.
		scale.KafkaBrokerDead,
	}

	// Note: CC will not be able to query the controller-only nodes in KRaft mode
	// therefore, there will be no GracefulDownscale for deleting a controller-only node in the Kafka cluster
	availableBrokers, err := cc.BrokersWithState(ctx, brokerStates...)
	if err != nil {
		log.Error(err, "failed to get the list of available brokers from Cruise Control")
		return nil, errorfactory.New(errorfactory.CruiseControlNotReady{}, err,
			"failed to get the list of available brokers from Cruise Control")
	}

	return availableBrokers, nil
}

// markBrokersPendingGracefulDownscale asks for the drain of removed brokers, which have a pod or not.
func (r *Reconciler) markBrokersPendingGracefulDownscale(ctx context.Context, podsDeletedFromSpec []corev1.Pod,
	podlessBrokerIDs []string, log logr.Logger) error {
	type downscaleCandidate struct {
		brokerID string
		pod      *corev1.Pod
		ccState  banzaiv1beta1.CruiseControlState
	}
	candidates := make([]downscaleCandidate, 0, len(podsDeletedFromSpec)+len(podlessBrokerIDs))
	needsCC := false
	for _, brokerID := range podlessBrokerIDs {
		ccState := r.KafkaCluster.Status.BrokersState[brokerID].GracefulActionState.CruiseControlState
		if ccState == banzaiv1beta1.GracefulUpscaleSucceeded || ccState == banzaiv1beta1.GracefulUpscaleRequired {
			needsCC = true
			candidates = append(candidates, downscaleCandidate{brokerID: brokerID, ccState: ccState})
		}
	}
	for i := range podsDeletedFromSpec {
		pod := &podsDeletedFromSpec[i]
		if pod.Labels[banzaiv1beta1.ProcessRolesKey] == banzaiv1beta1.ControllerNodeProcessRole {
			continue
		}
		brokerID := pod.Labels[banzaiv1beta1.BrokerIdLabelKey]
		brokerState, ok := r.KafkaCluster.Status.BrokersState[brokerID]
		if !ok {
			if pod.DeletionTimestamp == nil {
				needsCC = true
			}
			continue
		}
		ccState := brokerState.GracefulActionState.CruiseControlState
		if ccState != banzaiv1beta1.GracefulUpscaleSucceeded && ccState != banzaiv1beta1.GracefulUpscaleRequired {
			continue
		}
		needsCC = true
		candidates = append(candidates, downscaleCandidate{
			brokerID: brokerID,
			pod:      pod,
			ccState:  ccState,
		})
	}
	if !needsCC {
		return nil
	}

	availableBrokers, ccErr := r.availableBrokersFromCruiseControl(ctx, log)
	brokersPendingGracefulDownscale := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		if slices.Contains(brokersPendingGracefulDownscale, candidate.brokerID) {
			continue
		}
		inCC := ccErr == nil && slices.Contains(availableBrokers, candidate.brokerID)
		failedOrTerminatingUpscaled := candidate.pod != nil && candidate.ccState == banzaiv1beta1.GracefulUpscaleSucceeded &&
			(isBrokerPodFailed(candidate.pod) || candidate.pod.DeletionTimestamp != nil)
		if inCC || failedOrTerminatingUpscaled {
			brokersPendingGracefulDownscale = append(brokersPendingGracefulDownscale, candidate.brokerID)
		}
	}

	if len(brokersPendingGracefulDownscale) > 0 {
		if err := k8sutil.UpdateBrokerStatus(r.Client, brokersPendingGracefulDownscale, r.KafkaCluster,
			k8sutil.SetGracefulActionState(banzaiv1beta1.GracefulActionState{
				CruiseControlState: banzaiv1beta1.GracefulDownscaleRequired,
			}), log); err != nil {
			return errors.WrapIfWithDetails(err, "could not update status for broker(s)", "id(s)",
				strings.Join(brokersPendingGracefulDownscale, ","))
		}
	} else if ccErr == nil {
		log.Info("no brokers found in Cruise Control which marked for deletion. No action is needed")
	}

	return ccErr
}

func (r *Reconciler) deleteControlledBrokerPVC(ctx context.Context, pvc *corev1.PersistentVolumeClaim, brokerID string, log logr.Logger) error {
	if r.KafkaCluster.GetUID() == "" || !metav1.IsControlledBy(pvc, r.KafkaCluster) {
		log.Info("skipping deletion of pvc not controlled by KafkaCluster", banzaiv1beta1.BrokerIdLabelKey, brokerID, "pvc", pvc.Name)
		return nil
	}
	if pvc.DeletionTimestamp != nil {
		log.V(1).Info("pvc for broker is already terminating", "pvc name", pvc.Name, banzaiv1beta1.BrokerIdLabelKey, brokerID)
		return nil
	}
	if err := r.Delete(ctx, pvc, client.Preconditions{UID: &pvc.UID}); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info(fmt.Sprintf("PVC for Broker %s not found. Continue", brokerID))
			return nil
		}
		return err
	}
	log.V(1).Info("pvc for broker deleted", "pvc name", pvc.Name, banzaiv1beta1.BrokerIdLabelKey, brokerID)
	return nil
}

func (r *Reconciler) deleteBrokerPodPVCs(ctx context.Context, brokerID string, log logr.Logger) error {
	pvcs, err := r.brokerPVCs(ctx, brokerID)
	if err != nil {
		return err
	}
	clusterPVCs := kafkautils.FilterClusterDataPVCs(pvcs, r.KafkaCluster)
	for i := range clusterPVCs {
		pvc := &clusterPVCs[i]
		if err := r.deleteControlledBrokerPVC(ctx, pvc, brokerID, log); err != nil {
			return errors.WrapIfWithDetails(err, "could not delete pvc for broker", "id", brokerID, "pvc", pvc.Name)
		}
	}
	return nil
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

func (r *Reconciler) reconcileKafkaPod(log logr.Logger, desiredPod *corev1.Pod, bConfig *banzaiv1beta1.BrokerConfig, recoveryOnly bool) error {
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
	if len(podList.Items) == 0 {
		if err := r.DirectClient.List(context.TODO(), podList, client.InNamespace(currentPod.Namespace), matchingLabels); err != nil {
			return errorfactory.New(errorfactory.APIFailure{}, err, "getting resource failed", "kind", desiredType)
		}
	}
	switch {
	case len(podList.Items) == 0:
		if err := patch.DefaultAnnotator.SetLastAppliedAnnotation(desiredPod); err != nil {
			return errors.WrapIf(err, "could not apply last state to annotation")
		}

		if err := r.Create(context.TODO(), desiredPod); err != nil {
			return errorfactory.New(errorfactory.APIFailure{}, err, "creating resource failed", "kind", desiredType)
		}
		brokerID := desiredPod.Labels[banzaiv1beta1.BrokerIdLabelKey]
		if util.GetBrokerFromKafkaClusterSpec(brokerID, r.KafkaCluster.Spec) != nil {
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
			statusErr := k8sutil.UpdateBrokerStatus(r.Client, []string{brokerID},
				r.KafkaCluster, k8sutil.SetExternalListenerConfigNames(externalConfigNames), log)
			if statusErr != nil {
				return errorfactory.New(errorfactory.StatusUpdateError{}, statusErr, "updating status for resource failed", "kind", desiredType)
			}
		}
		// Update status to Config InSync because broker is configured to go
		statusErr := k8sutil.UpdateBrokerStatus(r.Client, []string{brokerID}, r.KafkaCluster, k8sutil.SetConfigurationState(banzaiv1beta1.ConfigInSync), log)
		if statusErr != nil {
			return errorfactory.New(errorfactory.StatusUpdateError{}, statusErr, "updating status for resource failed", "kind", desiredType)
		}
		// Update status to per-broker Config InSync because broker is configured to go
		log.V(1).Info("setting per broker config status to in sync")
		statusErr = k8sutil.UpdateBrokerStatus(r.Client, []string{brokerID}, r.KafkaCluster, k8sutil.SetPerBrokerConfigurationState(banzaiv1beta1.PerBrokerConfigInSync), log)
		if statusErr != nil {
			return errorfactory.New(errorfactory.StatusUpdateError{}, statusErr, "updating per broker config status for resource failed", "kind", desiredType)
		}

		if val, hasBrokerState := r.KafkaCluster.Status.BrokersState[brokerID]; hasBrokerState {
			ccState := val.GracefulActionState.CruiseControlState
			if ccState != banzaiv1beta1.GracefulUpscaleSucceeded && !ccState.IsDownscale() {
				// Leave VolumeStates nil so UpdateBrokerStatus preserves the latest VolumeStates
				// from the cluster status on every attempt, including 409 Conflict retries.
				gracefulActionState := banzaiv1beta1.GracefulActionState{
					CruiseControlState: banzaiv1beta1.GracefulUpscaleSucceeded,
				}

				// TODO: remove this part when we have a better state management strategy for all the controller-only nodes
				controllerOnlyNode := false
				if r.KafkaCluster.Spec.KRaftMode {
					if processRoles, found := desiredPod.Labels[banzaiv1beta1.ProcessRolesKey]; found && processRoles == banzaiv1beta1.ControllerNodeProcessRole {
						controllerOnlyNode = true
					}
				}
				if !controllerOnlyNode && r.KafkaCluster.Status.CruiseControlTopicStatus == banzaiv1beta1.CruiseControlTopicReady {
					gracefulActionState.CruiseControlState = banzaiv1beta1.GracefulUpscaleRequired
				}
				statusErr = k8sutil.UpdateBrokerStatus(r.Client, []string{brokerID}, r.KafkaCluster, k8sutil.SetGracefulActionState(gracefulActionState), log)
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
			} else if r.KafkaCluster.Spec.RackAwareness != nil && !isBrokerPodFailed(currentPod) && kafkautils.IsManagedByCluster(currentPod, r.KafkaCluster) {
				rackAwarenessState, err := rackAwarenessStateForPod(currentPod, r.KafkaCluster, r.DirectClient, log)
				if err != nil {
					return err
				}
				statusErr := k8sutil.UpdateBrokerStatus(r.Client, []string{brokerId}, r.KafkaCluster, k8sutil.SetRackAwarenessState(rackAwarenessState), log)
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
	err = r.reconcileBrokerPodUpdate(log, desiredPod, currentPod, desiredType, recoveryOnly)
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
		if err := k8sutil.UpdateBrokerStatus(r.Client, []string{strconv.Itoa(int(result.brokerID))}, r.KafkaCluster, k8sutil.SetKafkaVersion(*result.kafkaVersion), log); err != nil {
			return err
		}
	}

	return nil
}

func (r *Reconciler) reconcileBrokerPodUpdate(log logr.Logger, desiredPod, currentPod *corev1.Pod, desiredType reflect.Type, recoveryOnly bool) error {
	log = log.WithValues("pod", currentPod.Name)
	brokerID := currentPod.Labels[banzaiv1beta1.BrokerIdLabelKey]
	decision := r.classifyBrokerPodUpdate(log, desiredPod, currentPod, recoveryOnly)
	if decision.action != brokerPodActionNone {
		if err := r.ensureBrokerPodManagedByCluster(currentPod, brokerID); err != nil {
			return err
		}
	}

	switch decision.action {
	case brokerPodActionNone:
		log.V(1).Info("desired pod spec is in sync with last-applied configuration")
		return nil
	case brokerPodActionWaitPendingGrace:
		log.Info("scheduled pending broker pod is still within startup grace period, deferring replacement",
			banzaiv1beta1.BrokerIdLabelKey, brokerID,
			"requeueAfter", decision.requeueAfter.Round(time.Millisecond))
		return errorfactory.BrokerRecoveryBackoff{
			Err:          errors.New("waiting for scheduled pending broker pod startup grace period"),
			RequeueAfter: decision.requeueAfter,
		}
	case brokerPodActionUpdateLabels:
		return r.updateBrokerPodLabels(log, desiredPod, currentPod, decision.patchBytes)
	case brokerPodActionRecoverFailed, brokerPodActionRecoverPending:
		r.logBrokerPodUpdateReason(log, desiredType, decision)
		return r.recoverBrokerPod(log, currentPod, desiredType, brokerID, decision)
	case brokerPodActionRollingUpgrade:
		r.logBrokerPodUpdateReason(log, desiredType, decision)
		if err := patch.DefaultAnnotator.SetLastAppliedAnnotation(desiredPod); err != nil {
			return errors.WrapIf(err, "could not apply last state to annotation")
		}
		if r.KafkaCluster.Status.State != banzaiv1beta1.KafkaClusterRollingUpgrading {
			if err := k8sutil.UpdateClusterState(r.Client, r.KafkaCluster, banzaiv1beta1.KafkaClusterRollingUpgrading, log); err != nil {
				return errorfactory.New(errorfactory.StatusUpdateError{}, err, "setting state to rolling upgrade failed")
			}
		}
		if r.KafkaCluster.Status.State == banzaiv1beta1.KafkaClusterRollingUpgrading {
			if err := r.checkRollingUpgradeGates(log, currentPod); err != nil {
				return err
			}
		}
		if decision.stoppedHelper {
			if currentPod.DeletionTimestamp != nil {
				return nil
			}
			if err := r.checkPodRecoveryBackoff(log, currentPod, brokerID, decision.bypassBackoff); err != nil {
				return err
			}
		}
		return r.deleteBrokerPod(log, currentPod, desiredType, brokerID)
	}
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

func filterManagedBrokerPods(pods []corev1.Pod, cluster *banzaiv1beta1.KafkaCluster) []corev1.Pod {
	managed := make([]corev1.Pod, 0, len(pods))
	for i := range pods {
		if kafkautils.IsManagedByCluster(&pods[i], cluster) {
			managed = append(managed, pods[i])
		}
	}
	return managed
}

//gocyclo:ignore
func (r *Reconciler) checkRollingUpgradeGates(log logr.Logger, currentPod *corev1.Pod) error {
	// Check if any kafka pod is in terminating or pending state
	podList := &corev1.PodList{}
	matchingLabels := client.MatchingLabels(apiutil.LabelsForKafka(r.KafkaCluster.Name))
	err := r.DirectClient.List(context.TODO(), podList, client.ListOption(client.InNamespace(r.KafkaCluster.Namespace)), client.ListOption(matchingLabels))
	if err != nil {
		return errors.WrapIf(err, "failed to reconcile resource")
	}
	managedPods := filterManagedBrokerPods(podList.Items, r.KafkaCluster)
	// Check that all pods are present as in spec, before checking for terminating or pending pods, as we can have absent pods
	if len(managedPods) < len(r.KafkaCluster.Spec.Brokers) {
		return errorfactory.New(errorfactory.ReconcileRollingUpgrade{}, errors.New("pod count differs from brokers spec"), "rolling upgrade in progress")
	}

	if blockingControllers := r.controllersBlockingKRaftQuorum(managedPods, currentPod); len(blockingControllers) > 0 {
		return errorfactory.New(errorfactory.ReconcileRollingUpgrade{},
			errors.New("KRaft controller quorum is not stable yet"),
			"waiting for KRaft controllers to rejoin the quorum before continuing rolling upgrade",
			"notReadyControllerBrokerIDs", strings.Join(blockingControllers, ","))
	}

	// Check if we support multiple broker restarts and restart only in same AZ, otherwise restart only 1 broker at once
	terminatingOrPendingPods := getPodsInTerminatingOrPendingState(managedPods)
	if len(terminatingOrPendingPods) >= r.KafkaCluster.Spec.RollingUpgradeConfig.ConcurrentBrokerRestartCountPerRack {
		return errorfactory.New(errorfactory.ReconcileRollingUpgrade{}, errors.New(strconv.Itoa(r.KafkaCluster.Spec.RollingUpgradeConfig.ConcurrentBrokerRestartCountPerRack)+" pod(s) is still terminating or creating"), "rolling upgrade in progress")
	}
	if r.KafkaCluster.Spec.RollingUpgradeConfig.ConcurrentBrokerRestartCountPerRack > 1 && len(terminatingOrPendingPods) > 0 {
		if err = r.checkCCRackAwareDistributionGoal(); err != nil {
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
	kClient, err := r.kafkaClient()
	if err != nil {
		return err
	}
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
	return nil
}

func (r *Reconciler) ensureBrokerPodManagedByCluster(pod *corev1.Pod, brokerID string) error {
	if !kafkautils.IsManagedByCluster(pod, r.KafkaCluster) {
		return errorfactory.New(
			errorfactory.InternalError{},
			errors.New("broker pod is controlled by another owner"),
			"refusing to modify broker pod controlled by another owner",
			banzaiv1beta1.BrokerIdLabelKey, brokerID,
			"pod", pod.Name,
		)
	}
	return nil
}

func (r *Reconciler) deleteBrokerPod(log logr.Logger, currentPod *corev1.Pod, desiredType reflect.Type, brokerID string) error {
	// Delete only the exact Pod version that was checked, so a change between read and delete is evaluated again.
	err := r.Delete(context.TODO(), currentPod, client.Preconditions{UID: &currentPod.UID, ResourceVersion: &currentPod.ResourceVersion})
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("broker pod already deleted", banzaiv1beta1.BrokerIdLabelKey, brokerID)
			return nil
		}
		if apierrors.IsConflict(err) {
			return errorfactory.New(errorfactory.ResourceNotReady{}, err, "broker pod changed before deletion", "kind", desiredType)
		}
		return errorfactory.New(errorfactory.APIFailure{}, err, "deleting resource failed", "kind", desiredType)
	}

	log.Info("broker pod deleted", banzaiv1beta1.BrokerIdLabelKey, brokerID)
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
		return errorfactory.New(errorfactory.CruiseControlNotReady{}, err, "failed to get status from Cruise Control")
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
func (r *Reconciler) reconcileKafkaPvc(ctx context.Context, log logr.Logger, brokersDesiredPvcs map[string][]*corev1.PersistentVolumeClaim) (bool, error) {
	brokersVolumesState := make(map[string]map[string]banzaiv1beta1.VolumeState)
	var brokersWithNewVolumeState []string
	waitForDiskRemovalToFinish := false
	desiredType := reflect.TypeOf(&corev1.PersistentVolumeClaim{})
	log = log.WithValues("kind", desiredType)

	for _, brokerId := range slices.Sorted(maps.Keys(brokersDesiredPvcs)) {
		desiredPvcs := brokersDesiredPvcs[brokerId]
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
			return false, errorfactory.New(errorfactory.APIFailure{}, err, "getting resource failed", "kind", desiredType)
		}
		pvcList.Items = kafkautils.FilterClusterDataPVCs(pvcList.Items, r.KafkaCluster)

		isController, err := r.isController(util.ConvertStringToInt32(brokerId))
		if err != nil {
			return false, errors.WrapIfWithDetails(err, "could not determine if broker is controller", "brokerId", brokerId)
		}

		if isController {
			if len(desiredPvcs) != 1 {
				return false, errors.New("controller broker can have only one volume")
			}
			// changing the controller's mount path leads to a new disk being added and the controller in an unrecoverable state
			// due to the new disk not being initialized for kafka.  we want to avoid this situation.
			if len(pvcList.Items) == 1 && pvcList.Items[0].Annotations[kafkautils.MountPathAnnotationKey] != desiredPvcs[0].Annotations[kafkautils.MountPathAnnotationKey] {
				return false, errors.New("controller broker volume mount path cannot be changed")
			}
		}

		// Handle disk removal
		brokerVolumesState, wait, err := r.handleDiskRemoval(ctx, pvcList.Items, desiredPvcs, brokerId, log)
		if err != nil {
			return false, err
		}
		waitForDiskRemovalToFinish = waitForDiskRemovalToFinish || wait

		for _, desiredPvc := range desiredPvcs {
			currentPvc := desiredPvc.DeepCopy()
			log.V(1).Info("searching with label because name is empty")

			err := r.List(ctx, pvcList,
				client.InNamespace(r.KafkaCluster.GetNamespace()), matchingLabels)
			if err != nil {
				return false, errorfactory.New(errorfactory.APIFailure{}, err, "getting resource failed", "kind", desiredType)
			}
			pvcList.Items = kafkautils.FilterClusterDataPVCs(pvcList.Items, r.KafkaCluster)

			mountPath := currentPvc.Annotations[kafkautils.MountPathAnnotationKey]
			alreadyCreated := false
			for _, pvc := range pvcList.Items {
				if mountPath == pvc.Annotations[kafkautils.MountPathAnnotationKey] {
					currentPvc = pvc.DeepCopy()
					alreadyCreated = true
					// Checking pvc state, if bounded, so the broker has already restarted and the CC GracefulDiskRebalance has not happened yet,
					// then we make it happening with status update.
					// If disk removal was set, and the disk was added back, we also need to mark the volume for rebalance
					volumeState, found := r.KafkaCluster.Status.BrokersState[brokerId].GracefulActionState.VolumeStates[mountPath]
					if currentPvc.Status.Phase == corev1.ClaimBound &&
						(!found || isDiskRemovalState(volumeState.CruiseControlVolumeState)) {
						// Stop the removal first: a failure keeps the reference for the next attempt.
						if found {
							if err := r.stopDiskRemoval(ctx, brokerId, mountPath, volumeState.CruiseControlOperationReference); err != nil {
								return false, err
							}
						}
						brokerVolumesState[mountPath] = banzaiv1beta1.VolumeState{CruiseControlVolumeState: banzaiv1beta1.GracefulDiskRebalanceRequired}
					}
					break
				}
			}

			if !alreadyCreated {
				if err := patch.DefaultAnnotator.SetLastAppliedAnnotation(desiredPvc); err != nil {
					return false, errors.WrapIf(err, "could not apply last state to annotation")
				}
				if err := r.Create(ctx, desiredPvc); err != nil {
					return false, errorfactory.New(errorfactory.APIFailure{}, err, "creating resource failed", "kind", desiredType)
				}
				log.Info("resource created")
				continue
			}

			// Compute desire state (only patchable fields) before checking if the object needs to be updated.
			resReq := desiredPvc.Spec.Resources.Requests
			labels := desiredPvc.Labels
			desiredPvc = currentPvc.DeepCopy()
			desiredPvc.Spec.Resources.Requests = resReq
			desiredPvc.Labels = labels

			if k8sutil.CheckIfObjectUpdated(log, desiredType, currentPvc, desiredPvc) {
				if err := patch.DefaultAnnotator.SetLastAppliedAnnotation(desiredPvc); err != nil {
					return false, errors.WrapIf(err, "could not apply last state to annotation")
				}

				if isDesiredStorageValueInvalid(desiredPvc, currentPvc) {
					return false, errorfactory.New(errorfactory.InternalError{}, errors.New("could not modify pvc size"),
						"one can not reduce the size of a PVC", "kind", desiredType)
				}

				if err := r.Update(ctx, desiredPvc); err != nil {
					return false, errorfactory.New(errorfactory.APIFailure{}, err, "updating resource failed", "kind", desiredType)
				}
				log.Info("resource updated", "name", desiredPvc.Name)
			}
		}

		if len(brokerVolumesState) > 0 {
			brokersWithNewVolumeState = append(brokersWithNewVolumeState, brokerId)
			brokersVolumesState[brokerId] = brokerVolumesState
		}
	}

	if len(brokersVolumesState) > 0 {
		err := k8sutil.UpdateBrokerStatus(r.Client, brokersWithNewVolumeState, r.KafkaCluster, k8sutil.SetVolumeStates(brokersVolumesState), log)
		if err != nil {
			return false, err
		}
		if err := r.deleteReplacedDrains(ctx, v1alpha1.OperationRemoveDisks, scale.ParamBrokerIDAndLogDirs,
			r.pass.replacedDiskDrains); err != nil {
			return false, err
		}
	}

	return waitForDiskRemovalToFinish, nil
}

// handleDiskRemoval handles the PVCs of a broker whose disks left the spec. It returns the volume states to record, and
// whether the reconcile has to wait for a disk operation.
func (r *Reconciler) handleDiskRemoval(ctx context.Context, pvcs []corev1.PersistentVolumeClaim,
	desiredPvcs []*corev1.PersistentVolumeClaim, brokerId string, log logr.Logger) (map[string]banzaiv1beta1.VolumeState, bool, error) {
	brokerVolumesState := make(map[string]banzaiv1beta1.VolumeState)
	waitForDiskRemovalToFinish := false
	for i := range pvcs {
		pvc := &pvcs[i]
		foundInDesired := false
		existingMountPath := pvc.Annotations[kafkautils.MountPathAnnotationKey]

		for _, desiredPvc := range desiredPvcs {
			desiredMountPath := desiredPvc.Annotations[kafkautils.MountPathAnnotationKey]

			if existingMountPath == desiredMountPath {
				foundInDesired = true
				break
			}
		}

		if foundInDesired {
			continue
		}

		mountPathToRemove := existingMountPath
		if state, ok := r.KafkaCluster.Status.BrokersState[brokerId].GracefulActionState.VolumeStates[mountPathToRemove]; ok && pvc.DeletionTimestamp != nil {
			// The PVC was deleted by hand. A disk that the broker can still read is drained first.
			alive, err := r.checks().isDiskAlive(ctx, brokerId, mountPathToRemove)
			if err != nil {
				return nil, false, err
			}
			if !alive {
				log.Info("the PVC of an unreadable disk is being deleted, dropping its state", "brokerId", brokerId,
					kafkautils.MountPathAnnotationKey, mountPathToRemove, "volumeState", state.CruiseControlVolumeState)
				if err := k8sutil.DeleteVolumeStatus(r.Client, brokerId, mountPathToRemove, r.KafkaCluster, log); err != nil {
					return nil, false, errors.WrapIfWithDetails(err, "could not delete volume status for broker volume", "brokerId", brokerId, kafkautils.MountPathAnnotationKey, mountPathToRemove)
				}
				continue
			}
		}
		if brokerState, ok := r.KafkaCluster.Status.BrokersState[brokerId]; ok {
			volumeStateStatus, found := brokerState.GracefulActionState.VolumeStates[mountPathToRemove]
			if !found {
				// If the state is not found, it means that the disk removal was done according to the disk removal succeeded branch
				log.Info("Disk removal was completed, waiting for Rolling Upgrade to remove PVC", "brokerId", brokerId, kafkautils.MountPathAnnotationKey, mountPathToRemove)
				continue
			}

			// Check the volume state
			ccVolumeState := volumeStateStatus.CruiseControlVolumeState
			switch {
			case ccVolumeState.IsDiskRemovalSucceeded():
				wait, err := r.finishDiskRemoval(ctx, pvc, brokerId, mountPathToRemove,
					volumeStateStatus.CruiseControlOperationReference, brokerVolumesState, log)
				if err != nil {
					return nil, false, err
				}
				waitForDiskRemovalToFinish = waitForDiskRemovalToFinish || wait
			case ccVolumeState.IsDiskRemoval():
				r.stillRetained(brokerId, mountPathToRemove)
				// Only block the reconcile while the CC task is actively progressing. When it has
				// stalled (CompletedWithError/Paused) there is no in-flight work a broker restart
				// could disrupt, and the removed disk stays in log.dirs and mounted until removal
				// is confirmed succeeded (shouldKeepRemovedLogDirInConfig), so proceeding is
				// data-safe. Blocking on a stalled task would freeze rolling upgrades indefinitely.
				if ccVolumeState.IsDiskOperationStalled() {
					log.Info("Graceful disk removal is not progressing (error/paused); not blocking reconcile",
						"brokerId", brokerId, kafkautils.MountPathAnnotationKey, mountPathToRemove, "volumeState", ccVolumeState)
				} else {
					log.Info("Graceful disk removal is in progress", "brokerId", brokerId, kafkautils.MountPathAnnotationKey, mountPathToRemove)
					waitForDiskRemovalToFinish = true
				}
			case ccVolumeState.IsDiskRebalance():
				if ccVolumeState.IsDiskOperationStalled() {
					log.Info("Graceful disk rebalance is not progressing (error/paused); not blocking reconcile",
						"brokerId", brokerId, kafkautils.MountPathAnnotationKey, mountPathToRemove, "volumeState", ccVolumeState)
				} else {
					log.Info("Graceful disk rebalance is in progress, waiting for it to finish before marking disk for removal", "brokerId", brokerId, kafkautils.MountPathAnnotationKey, mountPathToRemove)
					waitForDiskRemovalToFinish = true
				}
			default:
				brokerVolumesState[mountPathToRemove] = banzaiv1beta1.VolumeState{CruiseControlVolumeState: banzaiv1beta1.GracefulDiskRemovalRequired}
				log.Info("Marked the volume for removal", "brokerId", brokerId, kafkautils.MountPathAnnotationKey, mountPathToRemove)
				waitForDiskRemovalToFinish = true
			}
		}
	}
	if err := r.forgetDeletedDisks(ctx, brokerId, pvcs, desiredPvcs, log); err != nil {
		return nil, false, err
	}
	return brokerVolumesState, waitForDiskRemovalToFinish, nil
}

// finishDiskRemoval deletes a disk whose removal succeeded, if Kafka confirms that it holds no replicas. Otherwise it
// keeps the disk. If it then records a new removal in volumes, the reconcile has to wait for it.
func (r *Reconciler) finishDiskRemoval(ctx context.Context, pvc *corev1.PersistentVolumeClaim, brokerId, mountPath string,
	ref *corev1.LocalObjectReference, volumes map[string]banzaiv1beta1.VolumeState, log logr.Logger) (bool, error) {
	drainID := strings.Join([]string{string(r.KafkaCluster.UID), brokerId, mountPath}, "/")
	state, reason := r.checks().logDirData(brokerId, mountPath)
	if state != dataEmpty {
		r.retain(log, brokerId, mountPath, reason)
		if state != dataPresent {
			return false, nil
		}
		// The broker listed its replicas, so it is serving and another drain can do better.
		r.diskDrainBackoff.GC()
		// The finished operation can be deleted already, because of its ttlSecondsAfterFinished.
		if r.diskDrainBackoff.IsInBackOffSinceUpdate(drainID, r.now()) {
			return false, nil
		}
		mayStart, err := r.mayStartNewDrain(ctx, ref, max(drainRetryBackoff, r.diskDrainBackoff.Get(drainID)))
		if err != nil || !mayStart {
			return false, err
		}
		r.diskDrainBackoff.Next(drainID, r.now())
		volumes[mountPath] = banzaiv1beta1.VolumeState{CruiseControlVolumeState: banzaiv1beta1.GracefulDiskRemovalRequired}
		r.pass.replacedDiskDrains = append(r.pass.replacedDiskDrains,
			scale.DiskTarget(brokerId, scale.LogDirOfMountPath(mountPath)))
		return true, nil
	}
	r.diskDrainBackoff.DeleteEntry(drainID)
	if err := r.deleteControlledBrokerPVC(ctx, pvc, brokerId, log); err != nil {
		return false, errorfactory.New(errorfactory.APIFailure{}, err, "deleting resource failed", "kind", reflect.TypeOf(pvc))
	}
	if err := k8sutil.DeleteVolumeStatus(r.Client, brokerId, mountPath, r.KafkaCluster, log); err != nil {
		return false, errors.WrapIfWithDetails(err, "could not delete volume status for broker volume", "brokerId", brokerId, kafkautils.MountPathAnnotationKey, mountPath)
	}
	return false, nil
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
		ingressConfigs, defaultIngressConfigName, err := util.GetIngressConfigs(r.KafkaCluster.Spec, eListener)
		if err != nil {
			return nil, err
		}
		var listenerStatusList, previousStatusList banzaiv1beta1.ListenerStatusList
		for _, iConfigName := range slices.Sorted(maps.Keys(ingressConfigs)) {
			if !util.IsIngressConfigInUse(iConfigName, defaultIngressConfigName, r.KafkaCluster, log) {
				continue
			}
			statuses, previous, err := r.ingressListenerStatuses(log, eListener, iConfigName, defaultIngressConfigName, ingressConfigs[iConfigName])
			if err != nil {
				return nil, err
			}
			listenerStatusList = append(listenerStatusList, statuses...)
			previousStatusList = append(previousStatusList, previous...)
		}
		// A broker advertises its first address, so a broker that moves must get the one of its new ingress config: the
		// operator stops to use the previous one after the next restart of the broker.
		listenerStatusList = append(listenerStatusList, previousStatusList...)
		sort.Stable(listenerStatusList)

		extListenerStatuses[eListener.Name] = listenerStatusList
	}
	return extListenerStatuses, nil
}

// ingressListenerStatuses returns the addresses of the external listener through one of its ingress configs: the one for
// all brokers, which a NodePort listener does not have, and the one of each broker that uses this ingress config. The
// addresses of the brokers that move from this ingress config to another one are in the second list.
func (r *Reconciler) ingressListenerStatuses(log logr.Logger, eListener banzaiv1beta1.ExternalListenerConfig,
	iConfigName, defaultIngressConfigName string, iConfig banzaiv1beta1.IngressConfig) (statuses, previous banzaiv1beta1.ListenerStatusList, err error) {
	host := iConfig.HostnameOverride

	if accessMethod := eListener.GetAccessMethod(); accessMethod != corev1.ServiceTypeNodePort {
		service, err := getServiceFromExternalListener(r.Client, r.KafkaCluster, eListener.Name, iConfigName)
		if err != nil {
			return nil, nil, errors.WrapIfWithDetails(err, "could not get service corresponding to the external listener", "externalListenerName", eListener.Name)
		}
		if host == "" && accessMethod == corev1.ServiceTypeLoadBalancer {
			host, err = getLoadBalancerIP(service)
			if err != nil {
				return nil, nil, errors.WrapIfWithDetails(err, "could not extract IP from LoadBalancer service", "externalListenerName", eListener.Name)
			}
		}
		port := slices.IndexFunc(service.Spec.Ports, func(port corev1.ServicePort) bool { return port.Name == "tcp-all-broker" })
		if port < 0 {
			return nil, nil, errors.NewWithDetails("could not find port with name tcp-all-broker", "externalListenerName", eListener.Name)
		}
		name := "any-broker"
		if iConfigName != util.IngressConfigGlobalName {
			name += "-" + iConfigName
		}
		statuses = append(statuses, banzaiv1beta1.ListenerStatus{Name: name, Address: fmt.Sprintf("%s:%d", host, service.Spec.Ports[port].Port)})
	}

	for _, broker := range r.KafkaCluster.Spec.Brokers {
		address, err := r.getBrokerHost(log, host, broker, eListener, iConfig)
		if err != nil {
			return nil, nil, errors.WrapIfWithDetails(err, "could not get brokerHost for external listener status", "brokerID", broker.Id)
		}
		brokerConfig, err := broker.GetBrokerConfig(r.KafkaCluster.Spec)
		if err != nil {
			return nil, nil, err
		}
		status := banzaiv1beta1.ListenerStatus{Name: fmt.Sprintf("broker-%d", broker.Id), Address: address}
		if util.ShouldIncludeBroker(brokerConfig, banzaiv1beta1.KafkaClusterStatus{}, int(broker.Id), defaultIngressConfigName, iConfigName) {
			statuses = append(statuses, status)
		} else if util.ShouldIncludeBroker(brokerConfig, r.KafkaCluster.Status, int(broker.Id), defaultIngressConfigName, iConfigName) {
			previous = append(previous, status)
		}
	}
	return statuses, previous, nil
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
	if err := r.Get(context.TODO(), types.NamespacedName{Name: nodeName}, node); err != nil {
		return "", k8sutil.ExplainNodeAccessError(err)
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

func getPodsInTerminatingOrPendingState(items []corev1.Pod) []corev1.Pod {
	var pods []corev1.Pod
	for _, pod := range items {
		if k8sutil.IsMarkedForDeletion(pod.ObjectMeta) ||
			pod.Status.Phase == corev1.PodPending ||
			k8sutil.IsPodContainsPendingContainer(&pod) {
			pods = append(pods, pod)
		}
	}
	return pods
}

type preparedLeavingBroker struct {
	pod                    *corev1.Pod
	brokerConfig           *banzaiv1beta1.BrokerConfig
	headlessServiceEnabled bool
}

func (r *Reconciler) prepareLeavingBrokerPod(
	ctx context.Context,
	broker banzaiv1beta1.Broker,
	log logr.Logger,
) (preparedLeavingBroker, error) {
	existingConfigMap, err := r.getBrokerConfigMap(ctx, broker.Id)
	if err != nil {
		return preparedLeavingBroker{}, errors.WrapIfWithDetails(err, "failed to get broker configmap", banzaiv1beta1.BrokerIdLabelKey, broker.Id)
	}
	if existingConfigMap == nil {
		return preparedLeavingBroker{}, &brokerUnrestorableError{err: errors.New("broker ConfigMap not found")}
	}

	brokerConfigProperties, err := parseBrokerConfigMap(existingConfigMap)
	if err != nil {
		return preparedLeavingBroker{}, &brokerUnrestorableError{err: errors.WrapIf(err, "could not parse broker ConfigMap")}
	}
	mountPaths := mountPathsFromBrokerConfig(brokerConfigProperties)
	leavingLogDirs := make(map[string]struct{}, len(mountPaths))
	for _, p := range mountPaths {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			leavingLogDirs[trimmed] = struct{}{}
		}
	}
	if len(leavingLogDirs) == 0 {
		return preparedLeavingBroker{}, &brokerUnrestorableError{err: errors.New("broker ConfigMap has no log.dirs")}
	}

	brokerConfig, err := broker.GetBrokerConfig(r.KafkaCluster.Spec)
	if err != nil {
		return preparedLeavingBroker{}, &brokerUnrestorableError{err: err}
	}

	headlessServiceEnabled := headlessServiceEnabledFromBrokerConfig(r.KafkaCluster, broker.Id, brokerConfigProperties)
	leavingDynamicQuorum := dynamicKRaftQuorumFromBrokerConfig(brokerConfigProperties)
	desiredPod, err := r.desiredPodForBroker(ctx, broker, brokerConfig, leavingLogDirs, -1, headlessServiceEnabled, leavingDynamicQuorum, log)
	if err != nil {
		return preparedLeavingBroker{}, errors.WrapIfWithDetails(err, "failed to list PVC's")
	}
	return preparedLeavingBroker{
		pod:                    desiredPod,
		brokerConfig:           brokerConfig,
		headlessServiceEnabled: headlessServiceEnabled,
	}, nil
}

func (r *Reconciler) desiredPodForBroker(ctx context.Context, broker banzaiv1beta1.Broker, brokerConfig *banzaiv1beta1.BrokerConfig, leavingLogDirs map[string]struct{}, standaloneBootstrapControllerID int32, headlessServiceEnabled, leavingDynamicQuorum bool, log logr.Logger) (*corev1.Pod, error) {
	var brokerVolumeStates map[string]banzaiv1beta1.VolumeState
	if brokerState, ok := r.KafkaCluster.Status.BrokersState[strconv.Itoa(int(broker.Id))]; ok {
		brokerVolumeStates = brokerState.GracefulActionState.VolumeStates
	}
	pvcs, err := getCreatedPvcForBroker(ctx, r.Client, brokerVolumeStates, leavingLogDirs, broker.Id, brokerConfig.StorageConfigs, r.KafkaCluster)
	if err != nil {
		return nil, err
	}
	return r.pod(broker.Id, brokerConfig, pvcs, standaloneBootstrapControllerID, headlessServiceEnabled, leavingDynamicQuorum, log).(*corev1.Pod), nil
}

func pvcClaimNames(pod *corev1.Pod) map[string]struct{} {
	claims := make(map[string]struct{})
	for _, v := range pod.Spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			claims[v.PersistentVolumeClaim.ClaimName] = struct{}{}
		}
	}
	return claims
}

// podUnschedulableReferencingRemovedPVC reports whether currentPod is still unscheduled and
// references a PVC that desiredPod no longer mounts. Used as a narrow fallback when the
// last-applied annotation cannot be compared.
func podUnschedulableReferencingRemovedPVC(currentPod, desiredPod *corev1.Pod) bool {
	if currentPod == nil || desiredPod == nil {
		return false
	}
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

func (r *Reconciler) getBrokerConfigMap(ctx context.Context, brokerID int32) (*corev1.ConfigMap, error) {
	configMapName := fmt.Sprintf(brokerConfigTemplate+"-%d", r.KafkaCluster.Name, brokerID)
	cm := &corev1.ConfigMap{}
	err := r.DirectClient.Get(ctx, types.NamespacedName{Namespace: r.KafkaCluster.Namespace, Name: configMapName}, cm)
	if err == nil {
		return cm, nil
	}
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return nil, err
}

// controllersBlockingKRaftQuorum returns the broker IDs of other KRaft controllers that must be
// Ready before currentPod may be replaced, so deleting a second controller cannot lose metadata
// quorum majority. A controller pod with a stopped helper whose kafka container is not Ready is
// already out of the quorum, so replacing it needs no check. An ordinary restart requires every
// peer controller to report PodReady=True; only when currentPod itself has a stopped helper may
// a peer with a stopped helper and a Ready kafka container count as ready.
func (r *Reconciler) controllersBlockingKRaftQuorum(managedPods []corev1.Pod, currentPod *corev1.Pod) []string {
	if !r.KafkaCluster.Spec.KRaftMode || currentPod.Labels[banzaiv1beta1.IsControllerNodeKey] != configValueTrue {
		return nil
	}
	currentHasStoppedHelper := k8sutil.IsPodContainsTerminatedOtherContainer(currentPod, ContainerName)
	if currentHasStoppedHelper && !isContainerReady(currentPod, ContainerName) {
		return nil
	}

	currentBrokerID := currentPod.Labels[banzaiv1beta1.BrokerIdLabelKey]
	var blocking []string
	managedPodIDs := make(map[string]struct{}, len(managedPods))
	for i := range managedPods {
		pod := &managedPods[i]
		id := pod.Labels[banzaiv1beta1.BrokerIdLabelKey]
		if id != "" {
			managedPodIDs[id] = struct{}{}
		}
		if pod.Labels[banzaiv1beta1.IsControllerNodeKey] != configValueTrue {
			continue
		}
		if id != currentBrokerID && !isControllerPodReadyForQuorum(pod, currentHasStoppedHelper) {
			blocking = append(blocking, id)
		}
	}
	for _, broker := range r.KafkaCluster.Spec.Brokers {
		brokerConfig, err := broker.GetBrokerConfig(r.KafkaCluster.Spec)
		if err != nil || !brokerConfig.IsControllerNode() {
			continue
		}
		id := strconv.Itoa(int(broker.Id))
		if id == currentBrokerID {
			continue
		}
		if _, exists := managedPodIDs[id]; !exists {
			blocking = append(blocking, id)
		}
	}
	return blocking
}

func isControllerPodReadyForQuorum(pod *corev1.Pod, allowPeerStoppedHelper bool) bool {
	if pod == nil || pod.DeletionTimestamp != nil {
		return false
	}
	if isPodReady(pod) {
		return true
	}
	return allowPeerStoppedHelper &&
		k8sutil.IsPodContainsTerminatedOtherContainer(pod, ContainerName) &&
		isContainerReady(pod, ContainerName)
}

func isContainerReady(pod *corev1.Pod, containerName string) bool {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == containerName {
			return cs.Ready
		}
	}
	return false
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

// anyControllerPodReady reports whether at least one configured KRaft controller pod managed by
// cluster is Ready (reporting a leader/follower raft state), which indicates the dynamic
// controller quorum has formed.
func anyControllerPodReady(cluster *banzaiv1beta1.KafkaCluster, pods []corev1.Pod) bool {
	if cluster == nil {
		return false
	}
	configuredControllers := make(map[string]struct{})
	for _, b := range cluster.Spec.Brokers {
		brokerConfig, err := b.GetBrokerConfig(cluster.Spec)
		if err != nil {
			continue
		}
		if brokerConfig.IsControllerNode() {
			configuredControllers[strconv.Itoa(int(b.Id))] = struct{}{}
		}
	}
	if len(configuredControllers) == 0 {
		return false
	}
	managedPods := filterManagedBrokerPods(pods, cluster)
	for i := range managedPods {
		pod := &managedPods[i]
		if _, ok := configuredControllers[pod.Labels[banzaiv1beta1.BrokerIdLabelKey]]; !ok {
			continue
		}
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

func isUnfinishedDownscale(ccState banzaiv1beta1.CruiseControlState) bool {
	return ccState.IsDownscale() && !ccState.IsSucceeded()
}

// firstBrokerOutsideSpec reports whether any broker absent from desiredBrokers still has an existing pod
// (runningBrokers, keyed by BrokerIdLabelKey value) or was returned in reorderedBrokers for downscale
// recovery (including when skipped in this pass), returning its ID for logging. Iteration order over the
// map is nondeterministic, but finding any single one is enough for callers that only need to know whether
// it is safe to proceed.
func firstBrokerOutsideSpec(runningBrokers map[string]struct{}, reorderedBrokers, desiredBrokers []banzaiv1beta1.Broker) (string, bool) {
	inSpec := util.SpecBrokerIDs(desiredBrokers)
	for id := range runningBrokers {
		if _, ok := inSpec[id]; !ok {
			return id, true
		}
	}
	for _, b := range reorderedBrokers {
		id := strconv.Itoa(int(b.Id))
		if _, ok := inSpec[id]; !ok {
			return id, true
		}
	}
	return "", false
}

// reorderBrokers returns the KafkaCluster brokers list reordered for reconciliation such that:
//   - the active controller is reconciled last, so that a rolling upgrade moves the controller only once
//   - in KRaft mode, the nodes that cannot become the controller come after the active controller
//   - prioritize leaving brokers with an incomplete downscale whose pod is missing or queued for a recovery check (failed or never-started Pending, including while starting) so downscale can continue
//   - prioritize upscale in order to allow upscaling the cluster even when there is a stuck RU
//   - prioritize missing, failed, and never-started Pending broker pods ahead of stopped-helper pods and healthy brokers so recovery runs before rolling-upgrade checks
func reorderBrokers(runningBrokers, brokerPodsForRecoveryCheck, stoppedHelperBrokerPods, boundPersistentVolumeClaims map[string]struct{}, desiredBrokers []banzaiv1beta1.Broker, brokersState map[string]banzaiv1beta1.BrokerState, controllerBrokerID int32,
	brokerOnlyNodes map[string]bool, log logr.Logger) []banzaiv1beta1.Broker {
	brokersReconcilePriority := make(map[string]brokerReconcilePriority, len(desiredBrokers))
	missingBrokerDownScaleRunning := make(map[string]struct{})
	desiredBrokerIDs := util.SpecBrokerIDs(desiredBrokers)
	// Include a broker removed from spec if its downscale has not completed and its pod is missing
	// or queued for a recovery check (failed or never-started Pending, including while starting).
	for id, brokerState := range brokersState {
		if _, inSpec := desiredBrokerIDs[id]; inSpec {
			continue
		}
		_, running := runningBrokers[id]
		_, needsRecoveryCheck := brokerPodsForRecoveryCheck[id]
		_, pvcPresent := boundPersistentVolumeClaims[id]
		if (!running || needsRecoveryCheck) && isUnfinishedDownscale(brokerState.GracefulActionState.CruiseControlState) {
			log.Info("broker pod is missing or needs a recovery check for incomplete downscale operation", banzaiv1beta1.BrokerIdLabelKey, id)
			if pvcPresent {
				unfinishedBroker, err := util.GetBrokerFromBrokerConfigurationBackup(brokerState.ConfigurationBackup)
				if err != nil {
					log.Error(err, "unable to restore broker configuration from configuration backup", banzaiv1beta1.BrokerIdLabelKey, id)
					continue
				}
				if needsRecoveryCheck {
					log.Info("checking broker pod for recovery to continue downscale operation", banzaiv1beta1.BrokerIdLabelKey, id)
				} else {
					log.Info("re-creating broker pod to continue downscale operation", banzaiv1beta1.BrokerIdLabelKey, id)
				}
				missingBrokerDownScaleRunning[id] = struct{}{}
				desiredBrokers = append(desiredBrokers, unfinishedBroker)
			} else {
				log.Info("pvc is missing, unable to reconstruct broker pod for incomplete downscale", banzaiv1beta1.BrokerIdLabelKey, id)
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
		} else if _, ok := brokerPodsForRecoveryCheck[brokerID]; ok {
			brokersReconcilePriority[brokerID] = recoveryBrokerPodReconcilePriority
		} else if _, ok := stoppedHelperBrokerPods[brokerID]; ok {
			brokersReconcilePriority[brokerID] = stoppedHelperBrokerPodReconcilePriority
		} else if b.Id == controllerBrokerID {
			brokersReconcilePriority[brokerID] = controllerBrokerReconcilePriority
		} else if brokerOnlyNodes[brokerID] {
			brokersReconcilePriority[brokerID] = brokerOnlyReconcilePriority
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
