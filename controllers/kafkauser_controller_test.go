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
	"fmt"
	"testing"
	"time"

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

func TestKafkaUserDeletionWithoutCertificate(t *testing.T) {
	for _, liveCluster := range []bool{true, false} {
		for _, secretState := range []string{"missing", "unsigned", "invalid", "read failure"} {
			t.Run(fmt.Sprintf("live=%t/%s", liveCluster, secretState), func(t *testing.T) {
				ctx := t.Context()
				cluster := deletingSplitCluster()
				cluster.Spec.KRaftMode = false
				if liveCluster {
					cluster.DeletionTimestamp, cluster.Finalizers = nil, nil
				}
				user := &v1alpha1.KafkaUser{
					ObjectMeta: metav1.ObjectMeta{
						Name: "user", Namespace: cluster.Namespace, DeletionTimestamp: ptrTime(time.Now()),
						Finalizers: []string{userFinalizer, "test.example/hold"},
						Labels:     map[string]string{clusterRefLabel: clusterLabelString(cluster)},
					},
					Spec: v1alpha1.KafkaUserSpec{
						ClusterRef: v1alpha1.ClusterReference{Name: cluster.Name}, SecretName: "user-cert",
						TopicGrants: []v1alpha1.UserTopicGrant{{TopicName: "events", AccessType: v1alpha1.KafkaAccessTypeRead}},
					},
				}
				var objects []client.Object
				if secretState != "missing" {
					secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: user.Spec.SecretName, Namespace: user.Namespace},
						Data: map[string][]byte{corev1.TLSPrivateKeyKey: []byte("unsigned-key")}}
					if secretState == "invalid" {
						secret.Data[corev1.TLSCertKey] = []byte("invalid-certificate")
					}
					objects = append(objects, secret)
				}
				objects = append(objects, user)
				kube := teardownClient(t, cluster, interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, secret := obj.(*corev1.Secret); secret && secretState == "read failure" {
							return assert.AnError
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}, objects...)
				original := newKafkaFromCluster
				t.Cleanup(func() { SetNewKafkaFromCluster(original) })
				SetNewKafkaFromCluster(func(client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
					t.Error("cannot delete ACLs without a known principal")
					return nil, nil, assert.AnError
				})
				r := KafkaUserReconciler{Client: kube, DirectClient: kube}
				key := client.ObjectKeyFromObject(user)
				_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
				require.NoError(t, kube.Get(ctx, key, user))
				if secretState == "read failure" {
					require.ErrorIs(t, err, assert.AnError)
					require.Contains(t, user.Finalizers, userFinalizer)
					return
				}
				require.NoError(t, err)
				require.Equal(t, []string{"test.example/hold"}, user.Finalizers)
				if !liveCluster {
					parent := KafkaClusterReconciler{Client: kube, DirectClient: kube, Namespaces: []string{cluster.Namespace}}
					_, err = parent.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
					require.NoError(t, err)
					require.True(t, apierrors.IsNotFound(kube.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)))
				}
			})
		}
	}
}

func TestKafkaUserDeletionPreservesSharedPrincipalACLs(t *testing.T) {
	for _, mode := range []string{"shared topic", "different topic", "certificate", "terminating peer", "different principal", "different cluster", "list failure"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			cluster := deletingSplitCluster()
			cluster.DeletionTimestamp, cluster.Finalizers = nil, nil
			createCert := mode == "certificate"
			user := &v1alpha1.KafkaUser{
				ObjectMeta: metav1.ObjectMeta{Name: "shared-user", Namespace: "first", UID: "first",
					DeletionTimestamp: ptrTime(time.Now()), Finalizers: []string{userFinalizer, "test.example/hold"}},
				Spec: v1alpha1.KafkaUserSpec{
					CreateCert: &createCert, SecretName: "user-cert",
					ClusterRef: v1alpha1.ClusterReference{Name: cluster.Name, Namespace: cluster.Namespace},
					TopicGrants: []v1alpha1.UserTopicGrant{
						{TopicName: "shared", AccessType: v1alpha1.KafkaAccessTypeRead},
						{TopicName: "exclusive", AccessType: v1alpha1.KafkaAccessTypeWrite},
					},
				},
			}
			peer := user.DeepCopy()
			peer.Namespace, peer.UID, peer.DeletionTimestamp = "second", "second", nil
			peer.Spec.TopicGrants = peer.Spec.TopicGrants[:1]
			switch mode {
			case "different topic":
				peer.Spec.TopicGrants[0].TopicName = "other"
			case "terminating peer":
				peer.DeletionTimestamp = ptrTime(time.Now())
			case "different principal":
				peer.Name = "other-user"
			case "different cluster":
				peer.Spec.ClusterRef.Name = "other-cluster"
			}
			var objects = []client.Object{user, peer}
			principal := "CN=shared-user"
			peerPrincipal := "CN=" + peer.Name
			if createCert {
				cert, _, dn, err := certutil.GenerateTestCert()
				require.NoError(t, err)
				principal, peerPrincipal = dn, dn
				for _, ns := range []string{user.Namespace, peer.Namespace} {
					objects = append(objects, &corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{Name: user.Spec.SecretName, Namespace: ns},
						Data:       map[string][]byte{corev1.TLSCertKey: cert},
					})
				}
			}
			kube := teardownClient(t, cluster, interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, users := list.(*v1alpha1.KafkaUserList); users {
						require.Contains(t, []string{"first", "second"}, (&client.ListOptions{}).ApplyOptions(opts).Namespace)
						if mode == "list failure" {
							return assert.AnError
						}
					}
					return c.List(ctx, list, opts...)
				},
			}, objects...)
			broker, close, err := kafkaclient.NewMockFromCluster(kube, cluster)
			require.NoError(t, err)
			defer close()
			for _, grant := range user.Spec.TopicGrants {
				require.NoError(t, broker.CreateUserACLs(grant.AccessType, grant.PatternType, principal, grant.TopicName))
			}
			for _, grant := range peer.Spec.TopicGrants {
				require.NoError(t, broker.CreateUserACLs(grant.AccessType, grant.PatternType, peerPrincipal, grant.TopicName))
			}
			before, err := broker.ListUserACLs()
			require.NoError(t, err)
			original := newKafkaFromCluster
			t.Cleanup(func() { SetNewKafkaFromCluster(original) })
			SetNewKafkaFromCluster(func(client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
				return broker, func() {}, nil
			})
			cache := interceptor.NewClient(kube, interceptor.Funcs{
				List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
					return nil // A stale empty cache must not authorize ACL deletion.
				},
			})
			r := KafkaUserReconciler{Client: cache, DirectClient: kube, Namespaces: []string{" first ", "second"}}
			key := client.ObjectKeyFromObject(user)
			_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			remaining, listErr := broker.ListUserACLs()
			require.NoError(t, listErr)
			require.NoError(t, kube.Get(ctx, key, user))
			if mode == "list failure" {
				require.ErrorIs(t, err, assert.AnError)
				require.Contains(t, user.Finalizers, userFinalizer)
				require.ElementsMatch(t, before, remaining)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{"test.example/hold"}, user.Finalizers)
			var expected []kafkaclient.ACL
			if mode != "different cluster" && mode != "terminating peer" {
				topic := peer.Spec.TopicGrants[0].TopicName
				for _, operation := range []string{"DESCRIBE", "DESCRIBE_CONFIGS", "READ"} {
					expected = append(expected, kafkaclient.ACL{
						ResourceType: "TOPIC", ResourceName: topic, PatternType: "LITERAL",
						Principal: "User:" + peerPrincipal, Host: "*", Operation: operation, Permission: "ALLOW",
					})
				}
				expected = append(expected, kafkaclient.ACL{
					ResourceType: "GROUP", ResourceName: "*", PatternType: "LITERAL",
					Principal: "User:" + peerPrincipal, Host: "*", Operation: "READ", Permission: "ALLOW",
				})
			}
			require.ElementsMatch(t, expected, remaining)
		})
	}
}
