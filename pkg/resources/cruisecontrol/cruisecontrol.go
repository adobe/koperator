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

package cruisecontrol

import (
	"context"
	"fmt"
	"sort"

	"emperror.dev/errors"
	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	apiutil "github.com/banzaicloud/koperator/api/util"
	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	"github.com/banzaicloud/koperator/pkg/k8sutil"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	"github.com/banzaicloud/koperator/pkg/resources"
	certutil "github.com/banzaicloud/koperator/pkg/util/cert"
	kafkautils "github.com/banzaicloud/koperator/pkg/util/kafka"
	pkicommon "github.com/banzaicloud/koperator/pkg/util/pki"
)

const (
	componentNameTemplate                                 = "%s-cruisecontrol"
	serviceNameTemplate                                   = "%s-cruisecontrol-svc"
	configAndVolumeNameTemplate                           = "%s-cruisecontrol-config"
	deploymentNameTemplate                                = "%s-cruisecontrol"
	keystoreVolume                                        = "ks-files"
	keystoreVolumePath                                    = "/var/run/secrets/java.io/keystores"
	jmxVolumePath                                         = "/opt/jmx-exporter/"
	jmxVolumeName                                         = "jmx-jar-data"
	metricsPort                                           = 9020
	capacityConfigAnnotation                              = "cruise-control.banzaicloud.com/broker-capacity-config"
	staticCapacityConfig         CapacityConfigAnnotation = "static"
	warnLevel                                             = -1
	capacityConfigDegradedReason                          = "CruiseControlCapacityConfigDegraded"
)

type CapacityConfigAnnotation string

// Reconciler implements the Component Reconciler
type Reconciler struct {
	resources.Reconciler
	KafkaClientProvider kafkaclient.Provider
}

func ccLabelSelector(kafkaCluster string) map[string]string {
	return map[string]string{
		v1beta1.AppLabelKey:     "cruisecontrol",
		v1beta1.KafkaCRLabelKey: kafkaCluster,
	}
}

// New creates a new reconciler for CC
func New(client client.Client, cluster *v1beta1.KafkaCluster, kafkaClientProvider kafkaclient.Provider) *Reconciler {
	return &Reconciler{
		Reconciler: resources.Reconciler{
			Client:       client,
			KafkaCluster: cluster,
		},
		KafkaClientProvider: kafkaClientProvider,
	}
}

// Reconcile implements the reconcile logic for CC
func (r *Reconciler) Reconcile(log logr.Logger) error {
	log = log.WithValues("component", fmt.Sprintf(componentNameTemplate, r.KafkaCluster.Name))

	log.V(1).Info("Reconciling")

	var clientPass string
	var err error

	// Get configuration data from client secret
	if r.KafkaCluster.Spec.IsClientSSLSecretPresent() {
		if clientPass, err = r.getClientPassword(); err != nil {
			return err
		}
	}

	if r.KafkaCluster.Spec.CruiseControlConfig.CruiseControlEndpoint == "" {
		if err := r.ensureCCTopic(log); err != nil {
			return err
		}

		if r.KafkaCluster.Status.CruiseControlTopicStatus == v1beta1.CruiseControlTopicReady {
			o := r.service()
			err := k8sutil.Reconcile(log, r.Client, o, r.KafkaCluster)
			if err != nil {
				return errors.WrapIfWithDetails(err, "failed to reconcile resource", "resource", o.GetObjectKind().GroupVersionKind())
			}

			config, err := r.getPreviousCapacityConfig(context.Background())
			if err != nil {
				return err
			}
			capacityConfig, err := r.generateCapacityConfig(context.Background(), log, config)
			if err != nil {
				return errors.WrapIf(err, "failed to generate capacity config")
			}

			o = r.configMap(clientPass, capacityConfig, log)
			err = k8sutil.Reconcile(log, r.Client, o, r.KafkaCluster)
			if err != nil {
				return errors.WrapIfWithDetails(err, "failed to reconcile resource", "resource", o.GetObjectKind().GroupVersionKind())
			}

			podAnnotations := GeneratePodAnnotations(
				r.KafkaCluster.Spec.CruiseControlConfig.GetCruiseControlAnnotations(),
				o.(*corev1.ConfigMap).Data,
			)

			o = r.deployment(podAnnotations)
			err = k8sutil.Reconcile(log, r.Client, o, r.KafkaCluster)
			if err != nil {
				return errors.WrapIfWithDetails(err, "failed to reconcile resource", "resource", o.GetObjectKind().GroupVersionKind())
			}
		}
	}

	log.V(1).Info("Reconciled")

	return nil
}

func (r *Reconciler) ensureCCTopic(log logr.Logger) error {
	genErr := generateCCTopic(r.KafkaCluster, r.Client, r.KafkaClientProvider, log.WithName("generateCCTopic"))
	if genErr != nil {
		updateErr := k8sutil.UpdateCruiseControlTopicStatus(r.Client, r.KafkaCluster, v1beta1.CruiseControlTopicNotReady, log)
		return errors.Combine(genErr, updateErr)
	}
	if statusErr := k8sutil.UpdateCruiseControlTopicStatus(r.Client, r.KafkaCluster, v1beta1.CruiseControlTopicReady, log); statusErr != nil {
		return errors.WrapIf(statusErr, "could not update CC topic status")
	}
	return nil
}

// EnsureMissingResources recreates missing Cruise Control Service, ConfigMap,
// or Deployment resources without modifying any existing ones.
func (r *Reconciler) EnsureMissingResources(ctx context.Context, log logr.Logger) error {
	log = log.WithValues("component", fmt.Sprintf(componentNameTemplate, r.KafkaCluster.Name))

	if r.KafkaCluster.Spec.CruiseControlConfig.CruiseControlEndpoint != "" {
		return nil
	}
	if r.KafkaCluster.Status.CruiseControlTopicStatus != v1beta1.CruiseControlTopicReady {
		if err := r.ensureCCTopic(log); err != nil {
			return errorfactory.New(errorfactory.CruiseControlNotReady{}, err, "cruise control topic is not ready")
		}
	}

	svcKey := types.NamespacedName{
		Name:      fmt.Sprintf(serviceNameTemplate, r.KafkaCluster.Name),
		Namespace: r.KafkaCluster.Namespace,
	}
	if err := k8sutil.EnsureMissingObject(ctx, r.Client, svcKey, &corev1.Service{}, r.service, log); err != nil {
		return err
	}

	cmData, err := r.ensureMissingConfigMapData(ctx, log)
	if err != nil {
		return err
	}

	depKey := types.NamespacedName{
		Name:      fmt.Sprintf(deploymentNameTemplate, r.KafkaCluster.Name),
		Namespace: r.KafkaCluster.Namespace,
	}
	return k8sutil.EnsureMissingObject(ctx, r.Client, depKey, &appsv1.Deployment{}, func() runtime.Object {
		podAnnotations := GeneratePodAnnotations(
			r.KafkaCluster.Spec.CruiseControlConfig.GetCruiseControlAnnotations(),
			cmData,
		)
		return r.deployment(podAnnotations)
	}, log)
}

func (r *Reconciler) ensureMissingConfigMapData(ctx context.Context, log logr.Logger) (map[string]string, error) {
	cmKey := types.NamespacedName{
		Name:      fmt.Sprintf(configAndVolumeNameTemplate, r.KafkaCluster.Name),
		Namespace: r.KafkaCluster.Namespace,
	}
	existingCM := &corev1.ConfigMap{}
	err := r.Get(ctx, cmKey, existingCM)
	if err == nil {
		return existingCM.Data, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, errorfactory.New(errorfactory.APIFailure{}, err, "getting cruise control configmap failed", "name", cmKey.Name)
	}

	var clientPass string
	if r.KafkaCluster.Spec.IsClientSSLSecretPresent() {
		if clientPass, err = r.getClientPassword(); err != nil {
			return nil, err
		}
	}
	capacityConfig, err := r.generateCapacityConfig(ctx, log, nil)
	if err != nil {
		return nil, errors.WrapIf(err, "failed to generate capacity config")
	}
	desiredCM := r.configMap(clientPass, capacityConfig, log).(*corev1.ConfigMap)
	alreadyExists, err := k8sutil.CreateIfMissing(ctx, r.Client, desiredCM, log)
	if err != nil {
		return nil, err
	}
	if !alreadyExists {
		return desiredCM.Data, nil
	}
	if err := r.Get(ctx, cmKey, existingCM); err != nil {
		return nil, errorfactory.New(errorfactory.APIFailure{}, err, "getting cruise control configmap failed", "name", cmKey.Name)
	}
	return existingCM.Data, nil
}

func (r *Reconciler) getPreviousCapacityConfig(ctx context.Context) (*corev1.ConfigMap, error) {
	brokerState := r.KafkaCluster.Status.BrokersState
	if !isBrokerDeletionInProgress(brokerState) && !isDiskRemovalOrRebalanceInProgress(brokerState) {
		return nil, nil
	}

	key := types.NamespacedName{
		Name:      fmt.Sprintf(configAndVolumeNameTemplate, r.KafkaCluster.Name),
		Namespace: r.KafkaCluster.Namespace,
	}
	config := &corev1.ConfigMap{}
	if err := r.Get(ctx, key, config); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, errorfactory.New(
			errorfactory.APIFailure{},
			err,
			"getting cruise control configmap failed",
			"name", key.Name,
		)
	}
	return config, nil
}

func (r *Reconciler) generateCapacityConfig(ctx context.Context, log logr.Logger, previousConfig *corev1.ConfigMap) (string, error) {
	removedBrokerStorage, err := r.storageConfigsFromBrokerPVCs(ctx)
	if err != nil {
		return "", err
	}
	return GenerateCapacityConfig(r.KafkaCluster, log, previousConfig, removedBrokerStorage)
}

func (r *Reconciler) storageConfigsFromBrokerPVCs(ctx context.Context) (map[string][]v1beta1.StorageConfig, error) {
	pvcList := &corev1.PersistentVolumeClaimList{}
	if err := r.List(ctx, pvcList,
		client.InNamespace(r.KafkaCluster.Namespace),
		client.MatchingLabels(apiutil.LabelsForKafka(r.KafkaCluster.Name)),
	); err != nil {
		return nil, errors.WrapIf(err, "failed to list broker PVCs for Cruise Control capacity config")
	}

	clusterPVCs := kafkautils.FilterClusterDataPVCs(pvcList.Items, r.KafkaCluster)
	sort.Slice(clusterPVCs, func(i, j int) bool {
		return clusterPVCs[i].Name < clusterPVCs[j].Name
	})

	result := make(map[string][]v1beta1.StorageConfig)
	for i := range clusterPVCs {
		pvc := &clusterPVCs[i]
		brokerID := pvc.Labels[v1beta1.BrokerIdLabelKey]
		if brokerID == "" {
			continue
		}
		pvcSpec := pvc.Spec
		result[brokerID] = append(result[brokerID], v1beta1.StorageConfig{
			MountPath: pvc.Annotations[kafkautils.MountPathAnnotationKey],
			PvcSpec:   &pvcSpec,
		})
	}
	return result, nil
}

func (r *Reconciler) getClientPassword() (string, error) {
	clientSecret, err := r.getClientSecret()
	if err != nil {
		return "", err
	}
	return string(clientSecret.Data[v1alpha1.PasswordKey]), nil
}

func (r *Reconciler) getClientSecret() (*corev1.Secret, error) {
	clientSecret := &corev1.Secret{}
	// Use that secret as default which has autogenerated for clients by us
	clientNamespacedName := types.NamespacedName{Name: fmt.Sprintf(pkicommon.BrokerControllerTemplate, r.KafkaCluster.Name), Namespace: r.KafkaCluster.Namespace}
	if r.KafkaCluster.Spec.GetClientSSLCertSecretName() != "" {
		clientNamespacedName = types.NamespacedName{Name: r.KafkaCluster.Spec.GetClientSSLCertSecretName(), Namespace: r.KafkaCluster.Namespace}
	}

	if err := r.Get(context.Background(), clientNamespacedName, clientSecret); err != nil {
		// We only return with ResourceNotReady (which is going to retry after a period time)
		// when we use our cert generation for client cert
		if apierrors.IsNotFound(err) && r.KafkaCluster.Spec.GetClientSSLCertSecretName() == "" {
			return nil, errorfactory.New(errorfactory.ResourceNotReady{}, err, "client secret not ready")
		}

		return nil, errors.WrapIfWithDetails(err, "failed to get client secret")
	}

	if err := certutil.CheckSSLCertSecret(clientSecret); err != nil {
		if r.KafkaCluster.Spec.GetClientSSLCertSecretName() == "" {
			return nil, errorfactory.New(errorfactory.ResourceNotReady{}, errors.Errorf("SSL JKS certificate has not generated properly yet into client secret: %s", clientSecret.Name), "checking secret data fields")
		}
		return nil, errors.WrapIfWithDetails(err, "failed to get certificates from client secret")
	}

	return clientSecret, nil
}

func isBrokerDeletionInProgress(brokerState map[string]v1beta1.BrokerState) bool {
	for _, state := range brokerState {
		if state.GracefulActionState.CruiseControlState.IsDownscale() {
			return true
		}
	}
	return false
}

// isDiskRemovalOrRebalanceInProgress reports whether any broker has a disk removal/rebalance that is
// not yet confirmed succeeded (see kafkautils.KeepRemovedVolume). When true, the old Cruise Control
// capacity config must be fetched so its previous disk sizes can be additively kept in the newly
// generated capacity.json for as long as the removal/rebalance is pending, otherwise Cruise Control's
// own model would be missing a disk that Kafka/the broker pod still actively use.
func isDiskRemovalOrRebalanceInProgress(brokerState map[string]v1beta1.BrokerState) bool {
	for _, state := range brokerState {
		volumeStates := state.GracefulActionState.VolumeStates
		for mountPath := range volumeStates {
			if kafkautils.KeepRemovedVolume(volumeStates, mountPath) {
				return true
			}
		}
	}
	return false
}
