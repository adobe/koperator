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

package controllers

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"time"

	"emperror.dev/errors"
	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	apiutil "github.com/banzaicloud/koperator/api/util"
	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	"github.com/banzaicloud/koperator/pkg/k8sutil"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	"github.com/banzaicloud/koperator/pkg/util"
)

// clusterRefLabel is the label key used for referencing KafkaUsers/KafkaTopics
// to a KafkaCluster
var clusterRefLabel = "kafkaCluster"

// newKafkaFromCluster points to the function for retrieving kafka clients,
// use as var so it can be overwritten from unit tests
var newKafkaFromCluster = kafkaclient.NewFromCluster

func requeueAfter(sec int) (ctrl.Result, error) {
	return ctrl.Result{RequeueAfter: time.Duration(sec) * time.Second}, nil
}

// requeueWithError is a convenience wrapper around logging an error message
// separate from the stacktrace and then passing the error through to the controller
// manager
func requeueWithError(logger logr.Logger, msg string, err error) (ctrl.Result, error) {
	// Info log the error message and then let the reconciler dump the stacktrace
	logger.Info(msg)
	return ctrl.Result{}, err
}

// reconciled returns an empty result with nil error to signal a successful reconcile
// to the controller manager
func reconciled() (ctrl.Result, error) {
	return ctrl.Result{}, nil
}

// getClusterRefNamespace returns the expected namespace for a kafka cluster
// referenced by a user/topic CR. It takes the namespace of the CR as the first
// argument and the reference itself as the second.
func getClusterRefNamespace(ns string, ref v1alpha1.ClusterReference) string {
	clusterNamespace := ref.Namespace
	if clusterNamespace == "" {
		return ns
	}
	return clusterNamespace
}

// clusterLabelString returns a valid label value for a cluster reference.
func clusterLabelString(cluster *v1beta1.KafkaCluster) string {
	label := fmt.Sprintf("%s.%s", cluster.Name, cluster.Namespace)
	if len(label) <= validation.LabelValueMaxLength {
		return label
	}
	sum := sha256.Sum256([]byte(label))
	suffix := fmt.Sprintf("-%x", sum[:8])
	return label[:validation.LabelValueMaxLength-len(suffix)] + suffix
}

// isKRaftOnly reports whether cluster runs solely in KRaft mode.
// A cluster that still sets zkAddresses can run brokers with ZooKeeper during a migration, so it keeps the ZooKeeper rules.
func isKRaftOnly(cluster *v1beta1.KafkaCluster) bool {
	return cluster.Spec.KRaftMode && len(cluster.Spec.ZKAddresses) == 0
}

// isKRaftTeardown reports whether cluster is deleting in KRaft-only mode.
func isKRaftTeardown(cluster *v1beta1.KafkaCluster) bool {
	return k8sutil.IsMarkedForDeletion(cluster.ObjectMeta) && isKRaftOnly(cluster)
}

// checkBrokerConnectionError is a convenience wrapper for returning from common
// broker connection errors
func checkBrokerConnectionError(logger logr.Logger, err error) (ctrl.Result, error) {
	switch {
	case errors.As(err, &errorfactory.BrokersUnreachable{}):
		return requeueAfter(15)
	case errors.As(err, &errorfactory.BrokersNotReady{}):
		return requeueAfter(15)
	case errors.As(err, &errorfactory.ResourceNotReady{}):
		logger.Info("Needed resource for broker connection not found, may not be ready")
		return requeueAfter(5)
	default:
		return requeueWithError(logger, err.Error(), err)
	}
}

// referencesCluster reports whether ref (declared in objNamespace) resolves to cluster.
func referencesCluster(objNamespace string, ref v1alpha1.ClusterReference, cluster *v1beta1.KafkaCluster) bool {
	return ref.Name == cluster.Name && getClusterRefNamespace(objNamespace, ref) == cluster.Namespace
}

// listNamespaces returns the namespaces to list. No watched namespace, or a blank one, means all of them.
func listNamespaces(namespaces []string) []string {
	if len(namespaces) == 0 || slices.Contains(namespaces, metav1.NamespaceAll) {
		return []string{metav1.NamespaceAll}
	}
	return namespaces
}

// ensureClusterLabel writes the label with the cluster, if the object does not have it.
func ensureClusterLabel(ctx context.Context, c client.Client, cluster *v1beta1.KafkaCluster, obj client.Object) error {
	labels := applyClusterRefLabel(cluster, obj.GetLabels())
	if maps.Equal(labels, obj.GetLabels()) {
		return nil
	}
	obj.SetLabels(labels)
	return c.Update(ctx, obj)
}

// applyClusterRefLabel returns a copy of labels with the cluster reference label set.
func applyClusterRefLabel(cluster *v1beta1.KafkaCluster, labels map[string]string) map[string]string {
	return apiutil.MergeLabels(labels, map[string]string{clusterRefLabel: clusterLabelString(cluster)})
}

func SetNewKafkaFromCluster(f func(context.Context, client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error)) {
	newKafkaFromCluster = f
}

// SkipClusterRegistryOwnedResourcePredicate returns a controller event filter that filters
// out events triggered by Cluster Registry owned resources
type SkipClusterRegistryOwnedResourcePredicate struct{}

func (SkipClusterRegistryOwnedResourcePredicate) Create(e event.CreateEvent) bool {
	return !util.ObjectManagedByClusterRegistry(e.Object)
}

func (SkipClusterRegistryOwnedResourcePredicate) Delete(e event.DeleteEvent) bool {
	return !util.ObjectManagedByClusterRegistry(e.Object)
}

func (p SkipClusterRegistryOwnedResourcePredicate) Update(e event.UpdateEvent) bool {
	return !util.ObjectManagedByClusterRegistry(e.ObjectNew)
}

func (p SkipClusterRegistryOwnedResourcePredicate) Generic(e event.GenericEvent) bool {
	return !util.ObjectManagedByClusterRegistry(e.Object)
}
