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

package controllers

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/health"
	"github.com/banzaicloud/koperator/pkg/k8sutil"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
)

const (
	healthCheckInterval = time.Minute
	// healthMinKafkaInterval limits how often Kafka is asked when operations are updated often.
	healthMinKafkaInterval = 15 * time.Second
	healthWorkers          = 5
)

// KafkaClusterHealthReconciler reports problems of a cluster in its status. It runs apart from the KafkaCluster
// reconciler, which stops early on many of those problems.
type KafkaClusterHealthReconciler struct {
	client.Client
	Checker *health.Checker
	// Nudge asks for a KafkaCluster reconcile. Only that reconcile can set ClusterRunning.
	Nudge    chan<- event.GenericEvent
	Recorder record.EventRecorder
	events   problemEvents
}

// Reconcile checks one cluster.
func (r *KafkaClusterHealthReconciler) Reconcile(ctx context.Context, request ctrl.Request) (ctrl.Result, error) {
	log := logr.FromContextOrDiscard(ctx)

	cluster := &v1beta1.KafkaCluster{}
	if err := r.Get(ctx, request.NamespacedName, cluster); err != nil {
		if apiErrors.IsNotFound(err) {
			return reconciled()
		}
		return requeueWithError(log, err.Error(), err)
	}
	if k8sutil.IsMarkedForDeletion(cluster.ObjectMeta) {
		return reconciled()
	}

	report, err := r.Checker.Evaluate(ctx, cluster)
	if err != nil {
		// The next check comes after the usual interval: an error backoff would grow far beyond it.
		log.Error(err, "failed to check the health of the cluster")
		return ctrl.Result{RequeueAfter: healthCheckInterval}, nil
	}
	var previous v1beta1.ClusterState
	err = k8sutil.UpdateClusterStatus(ctx, r.Client, cluster, func(c *v1beta1.KafkaCluster) {
		previous = c.Status.State
		c.Status.State = report.ObservedState(c)
		report.SetReasons(&c.Status)
	})
	if err != nil {
		return requeueWithError(log, err.Error(), err)
	}
	r.events.set(r.Recorder, cluster, eventOperationStuck, eventOperationStuckMessage, report.Stuck)
	if previous != cluster.Status.State {
		log.Info("cluster state changed by the health check", "from", previous, "to", cluster.Status.State)
	}

	if cluster.Status.State == v1beta1.KafkaClusterReconciling && !report.Unhealthy(cluster) && !report.Starting {
		select {
		case r.Nudge <- event.GenericEvent{Object: cluster}:
		default:
		}
	}
	next := healthCheckInterval
	if report.RecoversIn > 0 {
		next = min(next, report.RecoversIn)
	}
	return ctrl.Result{RequeueAfter: next}, nil
}

// SetupKafkaClusterHealthWithManager registers the health check.
func SetupKafkaClusterHealthWithManager(mgr ctrl.Manager) *ctrl.Builder {
	operationCluster := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
		operation, ok := obj.(*v1alpha1.CruiseControlOperation)
		if !ok || operation.GetClusterRef() == "" {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: operation.Namespace, Name: operation.GetClusterRef()}}}
	})
	return ctrl.NewControllerManagedBy(mgr).
		Named("KafkaClusterHealth").
		// Status updates do not count: the KafkaCluster reconciler makes two of them in every pass.
		For(&v1beta1.KafkaCluster{}, builder.WithPredicates(predicate.GenerationChangedPredicate{}, SkipClusterRegistryOwnedResourcePredicate{})).
		Watches(&v1alpha1.CruiseControlOperation{}, operationCluster).
		WithOptions(controller.Options{MaxConcurrentReconciles: healthWorkers})
}

// NewHealthChecker returns the checker of the health controller.
func NewHealthChecker(c client.Client, provider kafkaclient.Provider) *health.Checker {
	return &health.Checker{Client: c, KafkaClientProvider: provider,
		RecheckDelay: health.DefaultRecheckDelay, MinKafkaInterval: healthMinKafkaInterval}
}
