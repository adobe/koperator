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
	"strings"
	"time"

	"emperror.dev/errors"

	apiutil "github.com/banzaicloud/koperator/api/util"

	"github.com/banzaicloud/k8s-objectmatcher/patch"

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	"github.com/go-logr/logr"
	certsigningreqv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlBuilder "sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	"github.com/banzaicloud/koperator/pkg/k8sutil"
	"github.com/banzaicloud/koperator/pkg/pki"
	"github.com/banzaicloud/koperator/pkg/util"
	kafkautil "github.com/banzaicloud/koperator/pkg/util/kafka"
	pkicommon "github.com/banzaicloud/koperator/pkg/util/pki"
)

var userFinalizer = "finalizer.kafkausers.kafka.banzaicloud.io"

// SetupKafkaUserWithManager registers KafkaUser controller to the manager
func SetupKafkaUserWithManager(mgr ctrl.Manager, certSigningEnabled bool, certManagerEnabled bool) *ctrl.Builder {
	log := mgr.GetLogger()
	builder := ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.KafkaUser{}).
		WithEventFilter(SkipClusterRegistryOwnedResourcePredicate{}).
		Named("KafkaUser")
	if certSigningEnabled {
		csrMapper := csrMapper{
			client: mgr.GetClient(),
			log:    log,
		}
		builder.Watches(
			&certsigningreqv1.CertificateSigningRequest{},
			handler.EnqueueRequestsFromMapFunc(csrMapper.mapToKafkaUser),
			ctrlBuilder.WithPredicates(certificateSigningRequestFilter(log)))
	}
	if certManagerEnabled {
		builder.Owns(&certv1.Certificate{})
	}
	return builder
}

func certificateSigningRequestFilter(log logr.Logger) predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(createEvent event.CreateEvent) bool {
			return false
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			patchResult, err := patch.DefaultPatchMaker.Calculate(e.ObjectOld, e.ObjectNew)
			if err != nil {
				log.Error(err, "could not match objects", "kind", e.ObjectOld.GetObjectKind())
			} else if patchResult.IsEmpty() {
				return false
			}
			return true
		},
		DeleteFunc: func(deleteEvent event.DeleteEvent) bool {
			return false
		},
	}
}

type csrMapper struct {
	client client.Reader
	log    logr.Logger
}

// mapToKafkaUser maps CertificateSigningRequest events to KafkaUser reconcile events
func (m *csrMapper) mapToKafkaUser(ctx context.Context, obj client.Object) []ctrl.Request {
	certSigningReqAnnotations := obj.GetAnnotations()
	kafkaUserResourceNamespacedName, ok := certSigningReqAnnotations[pkicommon.KafkaUserAnnotationName]
	if !ok {
		return []ctrl.Request{}
	}
	namespaceWithName := strings.Split(kafkaUserResourceNamespacedName, string(types.Separator))
	if len(namespaceWithName) != 2 {
		return []ctrl.Request{}
	}

	namespace := namespaceWithName[0]
	name := namespaceWithName[1]

	var kafkaUser v1alpha1.KafkaUser
	err := m.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &kafkaUser)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return []ctrl.Request{}
		}
		m.log.Error(err, "couldn't retrieve KafkaUser", "namespace", namespace, "name", name)
		return []ctrl.Request{}
	}

	// skip reconciling KafkaUser if owned by Cluster Registry
	if ok := util.ObjectManagedByClusterRegistry(&kafkaUser); ok {
		return []ctrl.Request{}
	}

	return []ctrl.Request{{
		NamespacedName: types.NamespacedName{
			Namespace: namespace,
			Name:      name,
		},
	}}
}

// blank assignment to verify that KafkaUserReconciler implements reconcile.kafkaUserReconciler
var _ reconcile.Reconciler = &KafkaUserReconciler{}

// KafkaUserReconciler reconciles a KafkaUser object
type KafkaUserReconciler struct {
	// This client, initialized using mgr.Client() above, is a split client
	// that reads objects from the cache and writes to the apiserver
	Client       client.Client
	DirectClient client.Reader
	Scheme       *runtime.Scheme
	Namespaces   []string
}

// +kubebuilder:rbac:groups=kafka.banzaicloud.io,resources=kafkausers,verbs=get;list;watch;create;update;patch;delete;deletecollection
// +kubebuilder:rbac:groups=kafka.banzaicloud.io,resources=kafkausers/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=kafka.banzaicloud.io,resources=kafkausers/finalizers,verbs=create;update;patch;delete
// +kubebuilder:rbac:groups=cert-manager.io,resources=certificates,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cert-manager.io,resources=issuers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cert-manager.io,resources=clusterissuers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=certificates.k8s.io,resources=certificatesigningrequests,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=certificates.k8s.io,resources=certificatesigningrequests/approval,verbs=update
// +kubebuilder:rbac:groups=certificates.k8s.io,resources=signers,verbs=approve

// Reconcile reads that state of the cluster for a KafkaUser object and makes changes based on the state read
// and what is in the KafkaUser.Spec
func (r *KafkaUserReconciler) Reconcile(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
	reqLogger := logr.FromContextOrDiscard(ctx)
	reqLogger.Info("Reconciling KafkaUser")
	var err error

	// Fetch the KafkaUser instance
	instance := &v1alpha1.KafkaUser{}
	if err = r.Client.Get(ctx, request.NamespacedName, instance); err != nil {
		if apierrors.IsNotFound(err) {
			// Request object not found, could have been deleted after reconcile request.
			return reconciled()
		}
		// Error reading the object - requeue the request.
		return requeueWithError(reqLogger, err.Error(), err)
	}

	deleting := k8sutil.IsMarkedForDeletion(instance.ObjectMeta)

	clusterReader := client.Reader(r.Client)
	if deleting {
		clusterReader = r.DirectClient
	}
	clusterNamespace := getClusterRefNamespace(instance.Namespace, instance.Spec.ClusterRef)
	cluster, err := k8sutil.LookupKafkaCluster(ctx, clusterReader, instance.Spec.ClusterRef.Name, clusterNamespace)
	if err != nil {
		if deleting && apierrors.IsNotFound(err) {
			reqLogger.Info("Cluster is gone already, there is nothing we can do")
			if err = r.removeFinalizer(ctx, instance); err != nil {
				return requeueWithError(reqLogger, "failed to remove finalizer from kafkauser", err)
			}
			return reconciled()
		}
		return requeueWithError(reqLogger, "failed to lookup referenced cluster", err)
	}

	clusterDeleting := k8sutil.IsMarkedForDeletion(cluster.ObjectMeta)
	if clusterDeleting && !deleting {
		return reconciled()
	}

	createCert := instance.Spec.GetIfCertShouldBeCreated()
	var pkiManager pkicommon.Manager
	if createCert {
		pkiManager = r.pkiManagerForUser(cluster, instance)
	}
	if deleting {
		return r.finalizeKafkaUser(ctx, cluster, instance, pkiManager)
	}

	var kafkaUser string
	if createCert {
		// Validate the KafkaUser instance annotations before creating a certificate request
		err := instance.Spec.ValidateAnnotations()
		if err != nil {
			return requeueWithError(reqLogger, "failed to reconcile kafkauser while validating annotations", err)
		}

		// TODO: refactor this and use webhook to validate if the cluster is eligible to create a kafka user
		if pkiManager == nil {
			return requeueWithError(reqLogger, "could not create kafka user since user specific PKI not configured", errors.New("failed to create kafka user"))
		}

		user, err := pkiManager.ReconcileUserCertificate(ctx, instance, r.Scheme, cluster.Spec.GetKubernetesClusterDomain())
		if err != nil {
			switch {
			case errors.As(err, &errorfactory.ResourceNotReady{}):
				reqLogger.Info("generated secret not found, may not be ready")
				return ctrl.Result{
					RequeueAfter: time.Duration(5) * time.Second,
				}, nil
			case errors.As(err, &errorfactory.FatalReconcileError{}):
				// TODO: (tinyzimmer) - Sleep for longer for now to give user time to see the error
				// But really we should catch these kinds of issues in a pre-admission hook in a future PR
				// The user can fix while this is looping and it will pick it up next reconcile attempt
				reqLogger.Error(err, "Fatal error attempting to reconcile the user certificate.")
				return ctrl.Result{
					RequeueAfter: time.Duration(15) * time.Second,
				}, nil
			default:
				return requeueWithError(reqLogger, "failed to reconcile user secret", err)
			}
		}
		kafkaUser, err = user.GetDistinguishedName()
		if err != nil {
			reqLogger.Error(err, "could not get Distinguished Name from the generated TLS certificate", "cert", string(user.Certificate))
			return ctrl.Result{}, err
		}
	} else {
		kafkaUser = fmt.Sprintf("CN=%s", instance.Name)
	}

	// ensure a kafkaCluster label
	if instance, err = r.ensureClusterLabel(ctx, cluster, instance); err != nil {
		return requeueWithError(reqLogger, "failed to ensure kafkacluster label on user", err)
	}

	// If topic grants supplied, grab a broker connection and set ACLs
	if len(instance.Spec.TopicGrants) > 0 {
		broker, close, err := newKafkaFromCluster(r.Client, cluster)
		if err != nil {
			return checkBrokerConnectionError(reqLogger, err)
		}
		defer close()

		// TODO (tinyzimmer): Should probably take this opportunity to see if we are removing any ACLs
		for _, grant := range instance.Spec.TopicGrants {
			reqLogger.Info(fmt.Sprintf("Ensuring %s ACLs for User: %s -> Topic: %s", grant.AccessType, kafkaUser, grant.TopicName))
			// CreateUserACLs returns no error if the ACLs already exist
			if err = broker.CreateUserACLs(grant.AccessType, grant.PatternType, kafkaUser, grant.TopicName); err != nil {
				return requeueWithError(reqLogger, "failed to ensure ACLs for kafkauser", err)
			}
		}
	}

	// ensure a finalizer for cleanup on deletion
	if !apiutil.StringSliceContains(instance.GetFinalizers(), userFinalizer) {
		r.addFinalizer(reqLogger, instance)
		if instance, err = r.updateAndFetchLatest(ctx, instance); err != nil {
			return requeueWithError(reqLogger, "failed to update kafkauser with finalizer", err)
		}
	}

	// set user status
	instance.Status = v1alpha1.KafkaUserStatus{
		State: v1alpha1.UserStateCreated,
	}
	if len(instance.Spec.TopicGrants) > 0 {
		instance.Status.ACLs = kafkautil.GrantsToACLStrings(kafkaUser, instance.Spec.TopicGrants)
	}
	if err := r.Client.Status().Update(ctx, instance); err != nil {
		return requeueWithError(reqLogger, "failed to update kafkauser status", err)
	}

	return reconciled()
}

func (r *KafkaUserReconciler) pkiManagerForUser(cluster *v1beta1.KafkaCluster, user *v1alpha1.KafkaUser) pkicommon.Manager {
	if user.Spec.PKIBackendSpec != nil {
		return pki.GetPKIManager(r.Client, cluster, v1beta1.PKIBackend(user.Spec.PKIBackendSpec.PKIBackend))
	}
	if cluster.Spec.ListenersConfig.SSLSecrets != nil {
		return pki.GetPKIManager(r.Client, cluster, v1beta1.PKIBackendProvided)
	}
	return nil
}

func (r *KafkaUserReconciler) ensureClusterLabel(ctx context.Context, cluster *v1beta1.KafkaCluster, user *v1alpha1.KafkaUser) (*v1alpha1.KafkaUser, error) {
	labels := applyClusterRefLabel(cluster, user.GetLabels())
	if !reflect.DeepEqual(labels, user.GetLabels()) {
		user.SetLabels(labels)
		return r.updateAndFetchLatest(ctx, user)
	}
	return user, nil
}

func (r *KafkaUserReconciler) updateAndFetchLatest(ctx context.Context, user *v1alpha1.KafkaUser) (*v1alpha1.KafkaUser, error) {
	typeMeta := user.TypeMeta
	err := r.Client.Update(ctx, user)
	if err != nil {
		return nil, err
	}
	user.TypeMeta = typeMeta
	return user, nil
}

func (r *KafkaUserReconciler) finalizeKafkaUser(ctx context.Context, cluster *v1beta1.KafkaCluster, instance *v1alpha1.KafkaUser,
	pkiManager pkicommon.Manager,
) (reconcile.Result, error) {
	reqLogger := logr.FromContextOrDiscard(ctx)
	hasFinalizer := apiutil.StringSliceContains(instance.Finalizers, userFinalizer)
	if hasFinalizer && len(instance.Spec.TopicGrants) > 0 {
		if cluster.Spec.KRaftMode && k8sutil.IsMarkedForDeletion(cluster.ObjectMeta) {
			reqLogger.Info("Skipping Kafka ACL cleanup during KRaft cluster teardown", "user", instance.Name)
		} else if err := r.finalizeKafkaUserACLs(ctx, cluster, instance); err != nil {
			return requeueWithError(reqLogger, "failed to finalize kafkauser ACLs", err)
		}
	}
	if pkiManager != nil {
		reqLogger.Info("Kafka user is marked for deletion, revoking certificates")
		if err := pkiManager.FinalizeUserCertificate(ctx, instance); err != nil {
			return requeueWithError(reqLogger, "failed to finalize user certificate", err)
		}
	}
	if hasFinalizer {
		if err := r.removeFinalizer(ctx, instance); err != nil {
			return requeueWithError(reqLogger, "failed to remove finalizer from kafkauser", err)
		}
	}
	return reconciled()
}

func (r *KafkaUserReconciler) removeFinalizer(ctx context.Context, user *v1alpha1.KafkaUser) error {
	user.SetFinalizers(util.StringSliceRemove(user.GetFinalizers(), userFinalizer))
	_, err := r.updateAndFetchLatest(ctx, user)
	return err
}

func (r *KafkaUserReconciler) finalizeKafkaUserACLs(ctx context.Context, cluster *v1beta1.KafkaCluster, user *v1alpha1.KafkaUser) error {
	principal, err := r.existingUserPrincipal(ctx, user)
	if err != nil || principal == "" {
		return err
	}
	var retained []v1alpha1.UserTopicGrant
	for _, ns := range teardownListNamespaces(r.Namespaces) {
		var users v1alpha1.KafkaUserList
		if err := r.DirectClient.List(ctx, &users, client.InNamespace(strings.TrimSpace(ns))); err != nil {
			return fmt.Errorf("list users before ACL cleanup: %w", err)
		}
		for i := range users.Items {
			peer := &users.Items[i]
			if client.ObjectKeyFromObject(peer) == client.ObjectKeyFromObject(user) ||
				!peer.DeletionTimestamp.IsZero() ||
				peer.Spec.ClusterRef.Name != cluster.Name ||
				getClusterRefNamespace(peer.Namespace, peer.Spec.ClusterRef) != cluster.Namespace ||
				len(peer.Spec.TopicGrants) == 0 {
				continue
			}
			peerPrincipal, err := r.existingUserPrincipal(ctx, peer)
			if err != nil {
				return err
			}
			// An unavailable peer certificate cannot authorize revoking its bindings.
			if peerPrincipal == principal || peerPrincipal == "" {
				retained = append(retained, peer.Spec.TopicGrants...)
			}
		}
	}

	logr.FromContextOrDiscard(ctx).Info("Deleting user ACLs from Kafka", "user", user.Name)
	broker, close, err := newKafkaFromCluster(r.Client, cluster)
	if err != nil {
		return err
	}
	defer close()
	return broker.DeleteUserACLs(principal, user.Spec.TopicGrants, retained)
}

func (r *KafkaUserReconciler) existingUserPrincipal(ctx context.Context, user *v1alpha1.KafkaUser) (string, error) {
	if !user.Spec.GetIfCertShouldBeCreated() {
		return fmt.Sprintf("CN=%s", user.Name), nil
	}
	var secret corev1.Secret
	err := r.DirectClient.Get(ctx, client.ObjectKey{Namespace: user.Namespace, Name: user.Spec.SecretName}, &secret)
	if err != nil && !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("read existing user certificate for ACL cleanup: %w", err)
	}
	cert := pkicommon.UserCertificate{Certificate: secret.Data[corev1.TLSCertKey]}
	principal, certErr := cert.GetDistinguishedName()
	if err != nil || certErr != nil {
		logr.FromContextOrDiscard(ctx).Info("Cannot recover user principal; leaving Kafka ACLs unchanged",
			"user", client.ObjectKeyFromObject(user).String())
		return "", nil
	}
	return principal, nil
}

func (r *KafkaUserReconciler) addFinalizer(reqLogger logr.Logger, user *v1alpha1.KafkaUser) {
	reqLogger.Info("Adding Finalizer for the KafkaUser")
	user.SetFinalizers(append(user.GetFinalizers(), userFinalizer))
}
