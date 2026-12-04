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
	"testing"

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	certutil "github.com/banzaicloud/koperator/pkg/util/cert"
)

func TestKafkaUserClusterAndStandaloneDeletion(t *testing.T) {
	const holdFinalizer = "test.example/hold"
	for _, tt := range []struct {
		name        string
		deleting    bool
		kraft       bool
		liveCluster bool
	}{
		{name: "deleting during KRaft teardown", deleting: true, kraft: true},
		{name: "waiting for deletion during ZooKeeper teardown"},
		{name: "deleting on a live KRaft cluster", deleting: true, kraft: true, liveCluster: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			cluster := deletingSplitCluster()
			cluster.Spec.KRaftMode = tt.kraft
			cluster.Spec.ListenersConfig.SSLSecrets = &v1beta1.SSLSecrets{PKIBackend: v1beta1.PKIBackendCertManager}
			user := &v1alpha1.KafkaUser{
				ObjectMeta: metav1.ObjectMeta{
					Name: "user", Namespace: cluster.Namespace, UID: "user-uid",
					Finalizers: []string{holdFinalizer, userFinalizer},
				},
				Spec: v1alpha1.KafkaUserSpec{
					ClusterRef: v1alpha1.ClusterReference{Name: cluster.Name},
					SecretName: "missing-user-secret",
					TopicGrants: []v1alpha1.UserTopicGrant{
						{TopicName: "topic", AccessType: v1alpha1.KafkaAccessTypeRead, PatternType: v1alpha1.KafkaPatternTypeLiteral},
					},
				},
			}
			wantFinalizers := []string{holdFinalizer, userFinalizer}
			if tt.deleting {
				user.DeletionTimestamp = cluster.DeletionTimestamp
				wantFinalizers = []string{holdFinalizer}
			}
			if tt.liveCluster {
				cluster.DeletionTimestamp, cluster.Finalizers = nil, nil
				createCert := false
				user.Spec.CreateCert = &createCert
			}
			var deletes int
			broker := &teardownKafkaClient{
				deleteUserACLs: func(dn string, grants []v1alpha1.UserTopicGrant) error {
					require.Equal(t, "CN=user", dn)
					require.Equal(t, user.Spec.TopicGrants, grants)
					deletes++
					return nil
				},
			}
			original := newKafkaFromCluster
			t.Cleanup(func() { SetNewKafkaFromCluster(original) })
			SetNewKafkaFromCluster(func(client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
				require.True(t, tt.liveCluster, "must not contact Kafka during cluster teardown")
				return broker, func() {}, nil
			})

			kube := teardownClient(t, cluster, interceptor.Funcs{}, user)
			cached := kube
			if tt.deleting {
				cached = teardownCacheWithLiveCluster(kube)
			}
			r := &KafkaUserReconciler{Client: cached, DirectClient: kube, Scheme: kube.Scheme()}

			key := client.ObjectKeyFromObject(user)
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			var certificates certv1.CertificateList
			require.NoError(t, kube.List(ctx, &certificates))
			require.Empty(t, certificates.Items, "do not issue a certificate during cluster teardown")
			require.NoError(t, kube.Get(ctx, key, user))
			require.Equal(t, wantFinalizers, user.Finalizers)
			if tt.liveCluster {
				require.Equal(t, 1, deletes)
			} else {
				require.Zero(t, deletes)
			}
		})
	}
}

func TestKafkaUserZooKeeperTeardownKeepsBrokerCredentials(t *testing.T) {
	ctx := t.Context()
	cluster := deletingSplitCluster()
	cluster.Spec.KRaftMode = false
	labels := map[string]string{clusterRefLabel: clusterLabelString(cluster)}
	user := &v1alpha1.KafkaUser{
		ObjectMeta: metav1.ObjectMeta{
			Name: "user", Namespace: cluster.Namespace, Labels: labels,
			Finalizers: []string{userFinalizer, "test.example/hold"},
		},
		Spec: v1alpha1.KafkaUserSpec{
			ClusterRef: v1alpha1.ClusterReference{Name: cluster.Name},
			SecretName: "user-cert",
			TopicGrants: []v1alpha1.UserTopicGrant{
				{TopicName: "topic", AccessType: v1alpha1.KafkaAccessTypeRead},
			},
		},
	}
	operatorUser := &v1alpha1.KafkaUser{ObjectMeta: metav1.ObjectMeta{
		Name: "operator", Namespace: cluster.Namespace, Labels: labels,
	}}
	cert, _, dn, err := certutil.GenerateTestCert()
	require.NoError(t, err)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: user.Spec.SecretName, Namespace: user.Namespace},
		Data:       map[string][]byte{corev1.TLSCertKey: cert},
	}
	kube := teardownClient(t, cluster, interceptor.Funcs{}, user, secret, operatorUser)
	var deletes int
	broker := &teardownKafkaClient{
		deleteUserACLs: func(principal string, grants []v1alpha1.UserTopicGrant) error {
			require.Equal(t, dn, principal)
			require.Equal(t, user.Spec.TopicGrants, grants)
			deletes++
			if deletes == 1 {
				return assert.AnError
			}
			return nil
		},
	}
	original := newKafkaFromCluster
	t.Cleanup(func() { SetNewKafkaFromCluster(original) })
	SetNewKafkaFromCluster(func(client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
		return broker, func() {}, nil
	})
	clusterReconciler := KafkaClusterReconciler{Client: kube, DirectClient: kube, Namespaces: []string{cluster.Namespace}}
	userReconciler := KafkaUserReconciler{Client: teardownCacheWithLiveCluster(kube), DirectClient: kube}
	clusterRequest := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}
	userRequest := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(user)}
	requireWaiting := func() {
		t.Helper()
		result, err := clusterReconciler.Reconcile(ctx, clusterRequest)
		require.NoError(t, err)
		require.Positive(t, result.RequeueAfter)
		require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(operatorUser), operatorUser))
		require.True(t, operatorUser.DeletionTimestamp.IsZero(), "keep the operator's Kafka credentials during ACL cleanup")
		require.NoError(t, kube.Get(ctx, userRequest.NamespacedName, user))
		require.False(t, user.DeletionTimestamp.IsZero())
		require.Contains(t, user.Finalizers, userFinalizer)
	}
	requireWaiting()
	_, err = userReconciler.Reconcile(ctx, userRequest)
	require.ErrorIs(t, err, assert.AnError)
	requireWaiting()
	_, err = userReconciler.Reconcile(ctx, userRequest)
	require.NoError(t, err)
	require.NoError(t, kube.Get(ctx, userRequest.NamespacedName, user))
	require.Equal(t, []string{"test.example/hold"}, user.Finalizers)
	_, err = clusterReconciler.Reconcile(ctx, clusterRequest)
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(kube.Get(ctx, clusterRequest.NamespacedName, cluster)))
	require.Equal(t, 2, deletes)
}
