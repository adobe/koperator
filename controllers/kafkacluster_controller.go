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

package controllers

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"time"

	"emperror.dev/errors"
	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/flowcontrol"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	apiutil "github.com/banzaicloud/koperator/api/util"

	"github.com/banzaicloud/k8s-objectmatcher/patch"

	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	"github.com/banzaicloud/koperator/pkg/health"
	"github.com/banzaicloud/koperator/pkg/k8sutil"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	"github.com/banzaicloud/koperator/pkg/pki"
	"github.com/banzaicloud/koperator/pkg/resources"
	"github.com/banzaicloud/koperator/pkg/resources/contouringress"
	"github.com/banzaicloud/koperator/pkg/resources/cruisecontrol"
	"github.com/banzaicloud/koperator/pkg/resources/cruisecontrolmonitoring"
	"github.com/banzaicloud/koperator/pkg/resources/envoy"
	"github.com/banzaicloud/koperator/pkg/resources/kafka"
	"github.com/banzaicloud/koperator/pkg/resources/kafkamonitoring"
	"github.com/banzaicloud/koperator/pkg/resources/nodeportexternalaccess"
	"github.com/banzaicloud/koperator/pkg/util"

	contour "github.com/projectcontour/contour/apis/projectcontour/v1"
)

var clusterFinalizer = "finalizer.kafkaclusters.kafka.banzaicloud.io"
var clusterTopicsFinalizer = "topics.kafkaclusters.kafka.banzaicloud.io"
var clusterUsersFinalizer = "users.kafkaclusters.kafka.banzaicloud.io"

// nodeAccessForbiddenRequeue bounds the retry cadence while the operator waits for the Node read
// permission (rackAwareness, or NodePort listeners with nodePortNodeAddressType). The case returns
// a fixed RequeueAfter with a nil error, which also resets the workqueue failure counter: once the
// RBAC grants the permission, the cluster recovers within nodeAccessForbiddenRequeue. Returning
// the error instead would arm the workqueue backoff (capped at maxRequeueBackoff), log an error on
// every retry, and grow the failure counter; a fixed RequeueAfter with a nil error avoids all
// three, and keeps recovery at 30s rather than the 5m error backoff.
const nodeAccessForbiddenRequeue = 30 * time.Second

// maxRequeueBackoff caps the workqueue backoff for reconcile errors returned to the controller
// manager. The controller-runtime default caps at 1000s: a persistent error that is fixed
// externally - RBAC, quota, a restored dependency - produces no watch event, so the cluster could
// sit unreconciled for up to ~17 minutes. With the 5m cap, the next retry picks the fix up within
// 5 minutes while keeping the steady-state retry rate for a permanently broken cluster at one
// reconcile pass per 5 minutes.
const maxRequeueBackoff = 5 * time.Minute

// newKafkaClusterRateLimiter keeps the controller-runtime default per-item exponential backoff
// (5ms doubling on every failure) but caps the delay at maxRequeueBackoff instead of the 1000s
// default. Errors with a known, expected recovery get their own faster, fixed requeue through a
// typed case in Reconcile; this limiter is the general safety net for everything else.
func newKafkaClusterRateLimiter() workqueue.TypedRateLimiter[reconcile.Request] {
	return workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](5*time.Millisecond, maxRequeueBackoff)
}

// KafkaClusterReconciler reconciles a KafkaCluster object
type KafkaClusterReconciler struct {
	client.Client
	DirectClient        client.Reader
	Namespaces          []string
	KafkaClientProvider kafkaclient.Provider
	// Health decides between ClusterRunning and ClusterDegraded at the end of a reconcile. Nil means healthy.
	Health                  HealthEvaluator
	Recorder                record.EventRecorder
	events                  problemEvents
	podRecoveryBackoffOnce  sync.Once
	podRecoveryBackoffState *kafka.PodRecoveryBackoff
	diskDrainBackoffOnce    sync.Once
	diskDrainBackoffState   *flowcontrol.Backoff
	// ignoredFieldLogged holds the UIDs of the clusters for which the deprecated field was logged.
	ignoredFieldLogged sync.Map
}

func (r *KafkaClusterReconciler) podRecoveryBackoff() *kafka.PodRecoveryBackoff {
	r.podRecoveryBackoffOnce.Do(func() {
		if r.podRecoveryBackoffState == nil {
			r.podRecoveryBackoffState = kafka.NewPodRecoveryBackoff()
		}
	})
	return r.podRecoveryBackoffState
}

func (r *KafkaClusterReconciler) diskDrainBackoff() *flowcontrol.Backoff {
	r.diskDrainBackoffOnce.Do(func() { r.diskDrainBackoffState = kafka.NewDiskDrainBackoff() })
	return r.diskDrainBackoffState
}

// Reconcile reads that state of the cluster for a KafkaCluster object and makes changes based on the state read
// and what is in the KafkaCluster.Spec
// Automatically generate RBAC rules to allow the Controller to read and write Deployments
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;delete;patch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="policy",resources=poddisruptionbudgets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kafka.banzaicloud.io,resources=kafkaclusters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kafka.banzaicloud.io,resources=kafkaclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=kafka.banzaicloud.io,resources=kafkaclusters/finalizers,verbs=create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=projectcontour.io,resources=httpproxies,verbs=get;list;watch;create;update;patch;delete

func (r *KafkaClusterReconciler) Reconcile(ctx context.Context, request ctrl.Request) (ctrl.Result, error) {
	log := logr.FromContextOrDiscard(ctx)

	log.Info("Reconciling KafkaCluster")

	// Fetch the KafkaCluster instance
	instance := &v1beta1.KafkaCluster{}
	err := r.Get(ctx, request.NamespacedName, instance)
	if err != nil {
		if apiErrors.IsNotFound(err) {
			r.podRecoveryBackoff().DeleteCluster(request.Namespace, request.Name)
			// Object not found, return.  Created objects are automatically garbage collected.
			// For additional cleanup logic use finalizers.
			return reconciled()
		}
		// Error reading the object - requeue the request.
		return requeueWithError(log, err.Error(), err)
	}

	// Check if marked for deletion and run finalizers
	if k8sutil.IsMarkedForDeletion(instance.ObjectMeta) {
		return r.checkFinalizers(ctx, instance)
	}

	if instance, err = r.ensureFinalizers(ctx, instance); err != nil {
		return requeueWithError(log, "failed to ensure finalizers on kafkacluster instance", err)
	}

	if instance.Spec.PublishNotReadyAddresses { //nolint:staticcheck // the only use left of the deprecated field
		if _, logged := r.ignoredFieldLogged.LoadOrStore(instance.UID, true); !logged {
			log.Info("spec.publishNotReadyAddresses is deprecated and ignored, you can remove it from the KafkaCluster. " +
				"For safety, the value is always true: a failing readiness check must not cut off a broker that still works, " +
				"because no other broker can answer for the partitions that it leads")
		}
	}

	// The CRD rejects an empty list, but an older CRD does not and the webhook is off by default. Reconciling it
	// would remove every broker. The health check reports the cluster as degraded.
	if len(instance.Spec.Brokers) == 0 {
		log.Info(eventEmptyBrokerListMessage)
		r.events.set(r.Recorder, instance, eventEmptyBrokerList, eventEmptyBrokerListMessage, "spec.brokers")
		return reconciled()
	}
	r.events.set(r.Recorder, instance, eventEmptyBrokerList, eventEmptyBrokerListMessage, "")

	ignoredOption := ""
	if kafka.IgnoresDNSCacheTTL(instance) {
		ignoredOption = "sun.net.inetaddr.ttl"
	}
	if r.events.set(r.Recorder, instance, eventJVMOptionIgnored, eventJVMOptionIgnoredMessage, ignoredOption) {
		log.Info(eventJVMOptionIgnoredMessage) // Kubernetes deletes events after an hour
	}

	retained := slices.Clone(instance.Status.RetainedData)
	defer func() {
		if keptMoreData(retained, instance.Status.RetainedData) && r.Recorder != nil {
			r.Recorder.Event(instance, corev1.EventTypeWarning, eventDataRetained, eventDataRetainedMessage)
		}
	}()

	if err := k8sutil.UpdateClusterStatus(ctx, r.Client, instance, func(c *v1beta1.KafkaCluster) {
		// A running rolling upgrade and a degraded cluster keep their state until this reconcile has succeeded.
		if s := c.Status.State; s != v1beta1.KafkaClusterRollingUpgrading && s != v1beta1.KafkaClusterDegraded {
			c.Status.State = v1beta1.KafkaClusterReconciling
		}
	}); err != nil {
		return requeueWithError(log, err.Error(), err)
	}

	ccReconciler := cruisecontrol.New(r.Client, instance, r.KafkaClientProvider)
	reconcilers := []resources.ComponentReconciler{
		envoy.New(r.Client, instance),
		nodeportexternalaccess.New(r.Client, instance),
		contouringress.New(r.Client, instance),
		kafkamonitoring.New(r.Client, instance),
		cruisecontrolmonitoring.New(r.Client, instance),
		kafka.New(r.Client, r.DirectClient, instance, r.KafkaClientProvider).
			WithPodRecoveryBackoff(r.podRecoveryBackoff()).WithDiskDrainBackoff(r.diskDrainBackoff()),
		ccReconciler,
	}

	var recoveryBackoffRequeue time.Duration
	for _, rec := range reconcilers {
		err = rec.Reconcile(log)
		if err != nil {
			var backoffErr errorfactory.BrokerRecoveryBackoff
			switch {
			case errors.As(err, &errorfactory.CruiseControlTaskRunning{}):
				requeueAfter := 20 * time.Second
				if errors.As(err, &backoffErr) && backoffErr.RequeueAfter > 0 && backoffErr.RequeueAfter < requeueAfter {
					requeueAfter = backoffErr.RequeueAfter
				}
				if ccErr := ccReconciler.EnsureMissingResources(ctx, log); ccErr != nil {
					if errors.As(ccErr, &errorfactory.CruiseControlNotReady{}) {
						log.Info("Cruise Control topic is not ready during disk removal, requeuing", "error", ccErr.Error())
						return ctrl.Result{RequeueAfter: requeueAfter}, nil
					}
					if errors.As(ccErr, &errorfactory.ResourceNotReady{}) {
						log.Info("A new Cruise Control resource dependency was not found or may not be ready", "error", ccErr.Error())
						return ctrl.Result{RequeueAfter: min(7*time.Second, requeueAfter)}, nil
					}
					return requeueWithError(log, ccErr.Error(), ccErr)
				}
				log.Info("Cruise Control task running, requeuing", "error", err.Error())
				return ctrl.Result{RequeueAfter: requeueAfter}, nil
			case errors.As(err, &backoffErr):
				log.Info("will reconcile again", "reason", err.Error(), "requeueAfter", backoffErr.RequeueAfter)
				if recoveryBackoffRequeue == 0 || backoffErr.RequeueAfter < recoveryBackoffRequeue {
					recoveryBackoffRequeue = backoffErr.RequeueAfter
				}
				continue
			case allBrokerStartupErrors(err):
				log.Info("Brokers may still be starting up", "error", err.Error())
				return ctrl.Result{
					RequeueAfter: time.Duration(15) * time.Second,
				}, nil
			case errors.As(err, &errorfactory.ResourceNotReady{}):
				log.Info("A new resource was not found or may not be ready", "error", err.Error())
				return ctrl.Result{
					RequeueAfter: time.Duration(7) * time.Second,
				}, nil
			case errors.As(err, &errorfactory.ReconcileRollingUpgrade{}):
				log.Info("Rolling Upgrade in Progress")
				return ctrl.Result{
					RequeueAfter: time.Duration(15) * time.Second,
				}, nil
			case errors.As(err, &errorfactory.CruiseControlNotReady{}):
				log.Info("Cruise Control is not ready, requeuing", "error", err.Error())
				if ccErr := ccReconciler.EnsureMissingResources(ctx, log); ccErr != nil {
					log.Error(ccErr, "ensuring missing Cruise Control resources while Cruise Control is not ready failed")
				}
				return ctrl.Result{
					RequeueAfter: time.Duration(15) * time.Second,
				}, nil
			case errors.As(err, &errorfactory.CruiseControlTaskTimeout{}):
				return ctrl.Result{
					RequeueAfter: time.Duration(20) * time.Second,
				}, nil
			case errors.As(err, &errorfactory.CruiseControlTaskFailure{}):
				return ctrl.Result{
					RequeueAfter: time.Duration(20) * time.Second,
				}, nil
			case errors.As(err, &errorfactory.PerBrokerConfigNotReady{}):
				log.V(1).Info("dynamically updated broker configuration hasn't propagated through yet")
				// for exponential backoff
				return ctrl.Result{}, err
			case errors.As(err, &errorfactory.LoadBalancerIPNotReady{}):
				return ctrl.Result{
					RequeueAfter: time.Duration(30) * time.Second,
				}, nil
			case errors.As(err, &errorfactory.NodeAccessForbidden{}):
				r.events.set(r.Recorder, instance, eventNodeAccessForbidden, eventNodeAccessForbiddenMessage, "Nodes")
				log.Info("operator is not allowed to read Nodes, requeuing until the permission is granted", "error", err.Error())
				return ctrl.Result{
					RequeueAfter: nodeAccessForbiddenRequeue,
				}, nil
			default:
				return requeueWithError(log, err.Error(), err)
			}
		}
	}

	if recoveryBackoffRequeue > 0 {
		return ctrl.Result{
			RequeueAfter: recoveryBackoffRequeue,
		}, nil
	}

	r.events.set(r.Recorder, instance, eventNodeAccessForbidden, eventNodeAccessForbiddenMessage, "")
	return r.concludeReconcile(ctx, instance)
}

// HealthEvaluator checks the health of a cluster.
type HealthEvaluator interface {
	Evaluate(ctx context.Context, cluster *v1beta1.KafkaCluster) (health.Report, error)
}

// reconcilePendingRequeue is how soon a cluster that is not yet Running or Degraded is reconciled again.
const reconcilePendingRequeue = 15 * time.Second

// concludeReconcile sets the state after a successful reconcile.
func (r *KafkaClusterReconciler) concludeReconcile(ctx context.Context, instance *v1beta1.KafkaCluster) (ctrl.Result, error) {
	log := logr.FromContextOrDiscard(ctx)
	var report health.Report
	if r.Health != nil {
		var err error
		if report, err = r.Health.Evaluate(ctx, instance); err != nil {
			return requeueWithError(log, "failed to check the health of the cluster", err)
		}
	}
	if err := k8sutil.UpdateClusterStatus(ctx, r.Client, instance, func(c *v1beta1.KafkaCluster) {
		state := report.StateAfterReconcile(c)
		if c.Status.State == v1beta1.KafkaClusterRollingUpgrading && state == v1beta1.KafkaClusterRunning {
			c.Status.RollingUpgrade.LastSuccess = time.Now().Format(time.DateTime)
		}
		c.Status.State = state
		// Without a check there is nothing to say about the reasons.
		if r.Health != nil {
			report.SetReasons(&c.Status)
		}
	}); err != nil {
		return requeueWithError(log, err.Error(), err)
	}
	if s := instance.Status.State; s != v1beta1.KafkaClusterRunning && s != v1beta1.KafkaClusterDegraded {
		return ctrl.Result{RequeueAfter: reconcilePendingRequeue}, nil
	}
	// Reconcile again when a broker that was down counts as up, so that the cluster does not stay degraded.
	if report.RecoversIn > 0 {
		return ctrl.Result{RequeueAfter: report.RecoversIn}, nil
	}
	return reconciled()
}

func allBrokerStartupErrors(err error) bool {
	for err != nil {
		switch current := err.(type) {
		case errorfactory.BrokersNotReady, errorfactory.BrokersUnreachable:
			return true
		case interface{ Unwrap() []error }:
			causes := current.Unwrap()
			for _, cause := range causes {
				if !allBrokerStartupErrors(cause) {
					return false
				}
			}
			return len(causes) > 0
		}
		err = errors.Unwrap(err)
	}
	return false
}

func (r *KafkaClusterReconciler) checkFinalizers(ctx context.Context, cluster *v1beta1.KafkaCluster) (ctrl.Result, error) {
	log := logr.FromContextOrDiscard(ctx)
	log.Info("KafkaCluster is marked for deletion, checking for children")

	// If the main finalizer is gone then we've already finished up
	if !apiutil.StringSliceContains(cluster.GetFinalizers(), clusterFinalizer) {
		return reconciled()
	}

	fresh := &v1beta1.KafkaCluster{}
	if err := r.DirectClient.Get(ctx, client.ObjectKeyFromObject(cluster), fresh); err != nil {
		if apiErrors.IsNotFound(err) {
			return reconciled()
		}
		return requeueWithError(log, "failed to refresh deleting kafkacluster", err)
	}
	if fresh.UID != cluster.UID || !apiutil.StringSliceContains(fresh.Finalizers, clusterFinalizer) {
		return reconciled()
	}
	cluster = fresh

	var err error

	// Delete matching KafkaTopics and wait until none remain before shutting down brokers or
	// deleting KafkaUsers; deleting users first can remove the controller certificate that topic cleanup needs.
	if topic, err := r.deleteClusterChildren(ctx, cluster, &v1alpha1.KafkaTopicList{}, topicClusterRef); err != nil {
		return requeueWithError(log, "failed to delete children kafkatopics", err)
	} else if topic != "" {
		log.Info("Still waiting for KafkaTopic deletion", "topic", topic)
		return requeueAfter(3)
	}
	if apiutil.StringSliceContains(cluster.GetFinalizers(), clusterTopicsFinalizer) {
		if cluster, err = r.removeFinalizer(ctx, cluster, clusterTopicsFinalizer); err != nil {
			return requeueWithError(log, "failed to remove topics finalizer from kafkacluster", err)
		}
	}

	if isKRaftTeardown(cluster) {
		wait, err := r.reconcileBrokerFirstTeardown(ctx, cluster)
		if err != nil {
			return requeueWithError(log, "failed to finalize KRaft brokers", err)
		}
		if wait > 0 {
			return ctrl.Result{RequeueAfter: wait}, nil
		}
	}

	// Delete matching KafkaUsers without waiting for their finalizers.
	if apiutil.StringSliceContains(cluster.GetFinalizers(), clusterUsersFinalizer) {
		log.Info(fmt.Sprintf("Sending delete kafkausers request to all namespaces for cluster %s/%s", cluster.Namespace, cluster.Name))
		if _, err := r.deleteClusterChildren(ctx, cluster, &v1alpha1.KafkaUserList{}, userClusterRef); err != nil {
			return requeueWithError(log, "failed to delete children kafkausers", err)
		}
		if cluster, err = r.removeFinalizer(ctx, cluster, clusterUsersFinalizer); err != nil {
			return requeueWithError(log, "failed to remove users finalizer from kafkacluster", err)
		}
	}
	if cluster.Spec.ListenersConfig.SSLSecrets != nil {
		// Do any necessary PKI cleanup - a PKI backend should make sure any
		// user finalizations are done before it does its final cleanup
		log.Info("Tearing down any PKI resources for the kafkacluster")
		if err = pki.GetPKIManager(r.Client, cluster, v1beta1.PKIBackendProvided).FinalizePKI(ctx); err != nil {
			// Use errors.As for consistency with the rest of the controller
			if errors.As(err, &errorfactory.ResourceNotReady{}) {
				log.Info("The PKI is not ready to be torn down")
				return ctrl.Result{
					RequeueAfter: time.Duration(5) * time.Second,
				}, nil
			}
			return requeueWithError(log, "failed to finalize PKI", err)
		}
	}

	log.Info("Finalizing deletion of kafkacluster instance")
	if _, err = r.removeFinalizer(ctx, cluster, clusterFinalizer); err != nil {
		if client.IgnoreNotFound(err) == nil {
			// We may have been a requeue from earlier with all conditions met - but with
			// the state of the finalizer not yet reflected in the response we got.
			return reconciled()
		}
		return requeueWithError(log, "failed to remove main finalizer", err)
	}

	return ctrl.Result{}, nil
}

// deleteClusterChildren requests deletion of the cluster's objects of the given list type and returns the first one that still exists.
func (r *KafkaClusterReconciler) deleteClusterChildren(ctx context.Context, cluster *v1beta1.KafkaCluster,
	listType client.ObjectList, clusterRef func(client.Object) v1alpha1.ClusterReference,
) (string, error) {
	var firstRemaining string
	for _, ns := range listNamespaces(r.Namespaces) {
		list := listType.DeepCopyObject().(client.ObjectList)
		if err := r.DirectClient.List(ctx, list, client.InNamespace(ns), client.MatchingLabels{clusterRefLabel: clusterLabelString(cluster)}); err != nil {
			return "", err
		}
		if err := meta.EachListItem(list, func(item runtime.Object) error {
			child := item.(client.Object)
			if !referencesCluster(child.GetNamespace(), clusterRef(child), cluster) {
				return nil
			}
			if firstRemaining == "" {
				firstRemaining = client.ObjectKeyFromObject(child).String()
			}
			if !child.GetDeletionTimestamp().IsZero() {
				return nil
			}
			uid, rv := child.GetUID(), child.GetResourceVersion()
			return client.IgnoreNotFound(r.Delete(ctx, child, client.Preconditions{UID: &uid, ResourceVersion: &rv}))
		}); err != nil {
			return "", err
		}
	}
	return firstRemaining, nil
}

func topicClusterRef(obj client.Object) v1alpha1.ClusterReference {
	return obj.(*v1alpha1.KafkaTopic).Spec.ClusterRef
}

func userClusterRef(obj client.Object) v1alpha1.ClusterReference {
	return obj.(*v1alpha1.KafkaUser).Spec.ClusterRef
}

func (r *KafkaClusterReconciler) ensureFinalizers(ctx context.Context, cluster *v1beta1.KafkaCluster) (updated *v1beta1.KafkaCluster, err error) {
	originalCount := len(cluster.Finalizers)
	finalizers := []string{clusterFinalizer, clusterTopicsFinalizer, clusterUsersFinalizer}
	for _, finalizer := range finalizers {
		if apiutil.StringSliceContains(cluster.GetFinalizers(), finalizer) {
			continue
		}
		cluster.SetFinalizers(append(cluster.GetFinalizers(), finalizer))
	}
	if len(cluster.Finalizers) == originalCount {
		return cluster, nil
	}
	return r.updateAndFetchLatest(ctx, cluster)
}

func (r *KafkaClusterReconciler) removeFinalizer(ctx context.Context, cluster *v1beta1.KafkaCluster, finalizer string) (updated *v1beta1.KafkaCluster, err error) {
	cluster.SetFinalizers(util.StringSliceRemove(cluster.GetFinalizers(), finalizer))
	return r.updateAndFetchLatest(ctx, cluster)
}

func (r *KafkaClusterReconciler) updateAndFetchLatest(ctx context.Context, cluster *v1beta1.KafkaCluster) (*v1beta1.KafkaCluster, error) {
	typeMeta := cluster.TypeMeta
	err := r.Update(ctx, cluster)
	if err != nil {
		return nil, err
	}

	cluster.TypeMeta = typeMeta
	return cluster, nil
}

// SetupKafkaClusterWithManager registers kafka cluster controller to the manager
func SetupKafkaClusterWithManager(mgr ctrl.Manager, contourEnabled bool, nudge <-chan event.GenericEvent) *ctrl.Builder {
	log := mgr.GetLogger()
	builder := ctrl.NewControllerManagedBy(mgr).
		For(&v1beta1.KafkaCluster{}).
		WithEventFilter(SkipClusterRegistryOwnedResourcePredicate{}).
		Named("KafkaCluster").
		WithOptions(controller.Options{RateLimiter: newKafkaClusterRateLimiter()})

	kafkaWatches(builder)
	envoyWatches(builder)
	// The Contour watch (Owns(&contour.HTTPProxy{})) is only registered when
	// Contour ingress is enabled. Registering it unconditionally makes the
	// manager depend on Project Contour's HTTPProxy CRD being installed: when it
	// is absent the informer never syncs and the operator crash-loops.
	// See https://github.com/adobe/koperator/issues/229.
	if contourEnabled {
		contourWatches(builder)
	}
	cruiseControlWatches(builder)
	if nudge != nil {
		builder.WatchesRawSource(source.Channel(nudge, &handler.EnqueueRequestForObject{}))
	}

	builder.WithEventFilter(
		predicate.Funcs{
			CreateFunc: func(e event.CreateEvent) bool {
				if _, ok := e.Object.(*v1beta1.KafkaCluster); ok {
					return true
				}
				return false
			},
			UpdateFunc: func(e event.UpdateEvent) bool {
				return kafkaClusterUpdateRelevant(log, e)
			},
		})

	return builder
}

func kafkaClusterUpdateRelevant(log logr.Logger, e event.UpdateEvent) bool {
	switch newObj := e.ObjectNew.(type) {
	case *corev1.Pod:
		// Compare Pod status directly: 3-way merge against last-applied ignores status field removals.
		if oldPod, ok := e.ObjectOld.(*corev1.Pod); !ok || !reflect.DeepEqual(oldPod.Status, newObj.Status) {
			return true
		}
	case *corev1.PersistentVolumeClaim:
		if oldPVC, ok := e.ObjectOld.(*corev1.PersistentVolumeClaim); !ok || !reflect.DeepEqual(oldPVC.Status, newObj.Status) {
			return true
		}
	case *corev1.ConfigMap:
	case *v1beta1.KafkaCluster:
		oldObj := e.ObjectOld.(*v1beta1.KafkaCluster)
		return !reflect.DeepEqual(oldObj.Spec, newObj.Spec) ||
			!oldObj.GetDeletionTimestamp().Equal(newObj.GetDeletionTimestamp()) ||
			oldObj.GetGeneration() != newObj.GetGeneration() ||
			// The health check found the cluster healthy again. Only a reconcile can set ClusterRunning.
			(oldObj.Status.State == v1beta1.KafkaClusterDegraded && newObj.Status.State == v1beta1.KafkaClusterReconciling) ||
			!reflect.DeepEqual(oldObj.Status.BrokersState, newObj.Status.BrokersState)
	default:
		return true
	}
	patchResult, err := patch.DefaultPatchMaker.Calculate(e.ObjectOld, e.ObjectNew, patch.IgnoreStatusFields(), patch.IgnoreMetadataFields("managedFields", "resourceVersion"))
	if err != nil {
		log.Error(err, "could not match objects", "kind", e.ObjectOld.GetObjectKind())
		return true
	}
	return !patchResult.IsEmpty()
}

func kafkaWatches(builder *ctrl.Builder) *ctrl.Builder {
	return builder.
		Owns(&corev1.Service{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&policyv1.PodDisruptionBudget{}).
		Owns(&corev1.PersistentVolumeClaim{}).
		Owns(&corev1.Pod{})
}

func envoyWatches(builder *ctrl.Builder) *ctrl.Builder {
	return builder.
		Owns(&corev1.Service{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.ConfigMap{})
}

func contourWatches(builder *ctrl.Builder) *ctrl.Builder {
	return builder.
		Owns(&corev1.Service{}).
		Owns(&contour.HTTPProxy{})
}

func cruiseControlWatches(builder *ctrl.Builder) *ctrl.Builder {
	return builder.
		Owns(&corev1.Service{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.ConfigMap{})
}
