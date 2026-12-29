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

package certmanagerpki

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"

	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	"github.com/banzaicloud/koperator/pkg/util"
	certutil "github.com/banzaicloud/koperator/pkg/util/cert"
	pkicommon "github.com/banzaicloud/koperator/pkg/util/pki"
)

func newMockUser() *v1alpha1.KafkaUser {
	user := &v1alpha1.KafkaUser{}
	user.Name = "test-user"
	user.Namespace = testNamespace
	user.Spec = v1alpha1.KafkaUserSpec{SecretName: "test-secret", IncludeJKS: true}
	return user
}

func newMockUserSecret() *corev1.Secret {
	secret := &corev1.Secret{}
	secret.Name = "test-secret"
	secret.Namespace = testNamespace
	cert, key, _, _ := certutil.GenerateTestCert()
	secret.Data = map[string][]byte{
		corev1.TLSCertKey:         cert,
		corev1.TLSPrivateKeyKey:   key,
		v1alpha1.TLSJKSKeyStore:   []byte("testkeystore"),
		v1alpha1.PasswordKey:      []byte("testpassword"),
		v1alpha1.TLSJKSTrustStore: []byte("testtruststore"),
		v1alpha1.CoreCACertKey:    cert,
	}
	return secret
}

func TestGetCA(t *testing.T) {
	manager, err := newMock(newMockCluster())
	require.NoError(t, err)

	user := newMockUser()
	user.Spec.PKIBackendSpec = &v1alpha1.PKIBackendSpec{
		IssuerRef: &cmmeta.IssuerReference{Name: "mine", Kind: "Issuer", Group: "cert-manager.io"},
	}
	name, kind, group := manager.getCA(user)
	require.Equal(t, []string{"mine", "Issuer", "cert-manager.io"}, []string{name, kind, group})

	// The ClusterIssuer does not exist yet.
	name, kind, _ = manager.getCA(newMockUser())
	require.Equal(t, fmt.Sprintf(pkicommon.BrokerClusterIssuerTemplate, testNamespace, "test"), name)
	require.Equal(t, certv1.ClusterIssuerKind, kind)
}

func TestFinalizeUserCertificate(t *testing.T) {
	manager, err := newMock(newMockCluster())
	if err != nil {
		t.Error("Expected no error during initialization, got:", err)
	}
	if err := manager.FinalizeUserCertificate(context.Background(), &v1alpha1.KafkaUser{}); err != nil {
		t.Error("Expected no error, got:", err)
	}
}

func TestJKSPasswordSecretHasOwnerWhenCertificateCreateFails(t *testing.T) {
	ctx := context.Background()
	manager, err := newMock(newMockCluster())
	require.NoError(t, err)
	user := newMockUser()
	user.UID = "kafka-user-uid"
	writeError := errors.New("certificate create failed")
	failing := true
	manager.client = interceptor.NewClient(manager.client.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*certv1.Certificate); ok && failing {
				return writeError
			}
			return c.Create(ctx, obj, opts...)
		},
	})

	_, err = manager.ReconcileUserCertificate(ctx, user, scheme.Scheme, "cluster.local")
	require.ErrorIs(t, err, writeError)
	secret := &corev1.Secret{}
	require.NoError(t, manager.client.Get(ctx, client.ObjectKey{Namespace: user.Namespace, Name: user.Spec.SecretName}, secret))
	require.Equal(t, []metav1.OwnerReference{{
		APIVersion: v1alpha1.GroupVersion.String(), Kind: "KafkaUser", Name: user.Name, UID: user.UID,
	}}, secret.OwnerReferences)
	require.Nil(t, metav1.GetControllerOf(secret), "cert-manager can still set its Certificate as the controller")

	failing = false
	_, err = manager.ReconcileUserCertificate(ctx, user, scheme.Scheme, "cluster.local")
	require.ErrorAs(t, err, &errorfactory.ResourceNotReady{}, "the next try uses the Secret of the first one")
	require.NoError(t, manager.client.Get(ctx, client.ObjectKeyFromObject(user), &certv1.Certificate{}))
}

func TestJKSPasswordProvisioningKeepsExistingSharedSecret(t *testing.T) {
	ctx := context.Background()
	manager, err := newMock(newMockCluster())
	require.NoError(t, err)
	user := newMockUser()
	user.UID = "kafka-user-uid"
	shared := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: user.Spec.SecretName, Namespace: user.Namespace, UID: "shared-secret-uid",
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(user, v1alpha1.GroupVersion.WithKind("KafkaUser")),
				{APIVersion: "v1", Kind: "ConfigMap", Name: "other-owner", UID: "other-owner-uid"},
			},
		},
		Data: map[string][]byte{v1alpha1.PasswordKey: []byte("test-password")},
	}
	require.NoError(t, manager.client.Create(ctx, shared))

	_, err = manager.ReconcileUserCertificate(ctx, user, scheme.Scheme, "cluster.local")
	require.True(t, apierrors.IsAlreadyExists(err), "expected the Secret collision, got %v", err)
	current := &corev1.Secret{}
	require.NoError(t, manager.client.Get(ctx, client.ObjectKeyFromObject(shared), current))
	require.Equal(t, shared.UID, current.UID)
	require.Equal(t, shared.ResourceVersion, current.ResourceVersion, "the shared Secret must not change")
	require.True(t, apierrors.IsNotFound(manager.client.Get(ctx, client.ObjectKeyFromObject(user), &certv1.Certificate{})))
}

// cert-manager writes only the keystores that the Certificate asks for, with the password that it finds in the secret.
func TestIncludeJKSCanBeChangedLater(t *testing.T) {
	ctx := t.Context()
	manager, err := newMock(newMockCluster())
	require.NoError(t, err)
	user := newMockUser()
	user.Spec.IncludeJKS = false
	reconcile := func() error {
		_, err := manager.ReconcileUserCertificate(ctx, user, scheme.Scheme, "cluster.local")
		return err
	}
	require.ErrorAs(t, reconcile(), &errorfactory.ResourceNotReady{})
	secret := newMockUserSecret()
	issued := map[string][]byte{
		corev1.TLSCertKey: secret.Data[corev1.TLSCertKey], corev1.TLSPrivateKeyKey: secret.Data[corev1.TLSPrivateKeyKey],
		v1alpha1.CoreCACertKey: secret.Data[v1alpha1.CoreCACertKey],
	}
	secret.Data = issued
	require.NoError(t, manager.client.Create(ctx, secret))
	require.NoError(t, reconcile())

	user.Spec.IncludeJKS = true
	require.ErrorAs(t, reconcile(), &errorfactory.ResourceNotReady{})
	certificate := &certv1.Certificate{}
	require.NoError(t, manager.client.Get(ctx, client.ObjectKeyFromObject(user), certificate))
	require.NotNil(t, certificate.Spec.Keystores)
	require.True(t, certificate.Spec.Keystores.JKS.Create)
	require.Equal(t, user.Spec.SecretName, certificate.Spec.Keystores.JKS.PasswordSecretRef.Name)
	require.NoError(t, manager.client.Get(ctx, client.ObjectKeyFromObject(secret), secret))
	password := secret.Data[certificate.Spec.Keystores.JKS.PasswordSecretRef.Key]
	require.NotEmpty(t, password)

	// cert-manager is done.
	secret.Data[v1alpha1.TLSJKSKeyStore], secret.Data[v1alpha1.TLSJKSTrustStore] = []byte("keystore"), []byte("truststore")
	require.NoError(t, manager.client.Update(ctx, secret))
	require.NoError(t, reconcile())
	require.NoError(t, manager.client.Get(ctx, client.ObjectKeyFromObject(secret), secret))
	require.Equal(t, password, secret.Data[v1alpha1.PasswordKey], "the password must not change")

	user.Spec.IncludeJKS = false
	require.NoError(t, reconcile())
}

func TestIncludeJKSDoesNotChangeAnotherSecret(t *testing.T) {
	ctx := t.Context()
	manager, err := newMock(newMockCluster())
	require.NoError(t, err)
	user := newMockUser()
	user.Spec.IncludeJKS = false
	_, err = manager.ReconcileUserCertificate(ctx, user, scheme.Scheme, "cluster.local")
	require.ErrorAs(t, err, &errorfactory.ResourceNotReady{})

	other := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: user.Namespace},
		Data:       map[string][]byte{"key": []byte("value")},
	}
	require.NoError(t, manager.client.Create(ctx, other))
	user.Spec.IncludeJKS, user.Spec.SecretName = true, other.Name
	_, err = manager.ReconcileUserCertificate(ctx, user, scheme.Scheme, "cluster.local")
	require.ErrorAs(t, err, &errorfactory.ResourceNotReady{})
	require.NoError(t, manager.client.Get(ctx, client.ObjectKeyFromObject(other), other))
	require.Equal(t, map[string][]byte{"key": []byte("value")}, other.Data)
}

func TestDeletedCertificateWithJKSIsCreatedAgain(t *testing.T) {
	ctx := t.Context()
	manager, err := newMock(newMockCluster())
	require.NoError(t, err)
	user := newMockUser()
	user.UID = "user"
	user.Spec.IncludeJKS = true
	reconcile := func() error {
		_, err := manager.ReconcileUserCertificate(ctx, user, scheme.Scheme, "cluster.local")
		return err
	}
	require.ErrorAs(t, reconcile(), &errorfactory.ResourceNotReady{})

	// cert-manager is done.
	secret := &corev1.Secret{}
	require.NoError(t, manager.client.Get(ctx, client.ObjectKey{Namespace: user.Namespace, Name: user.Spec.SecretName}, secret))
	password := secret.Data[v1alpha1.PasswordKey]
	require.NotEmpty(t, password)
	secret.Data = newMockUserSecret().Data
	secret.Data[v1alpha1.PasswordKey] = password
	secret.Data[v1alpha1.TLSJKSKeyStore], secret.Data[v1alpha1.TLSJKSTrustStore] = []byte("keystore"), []byte("truststore")
	require.NoError(t, manager.client.Update(ctx, secret))
	require.NoError(t, reconcile())

	certificate := &certv1.Certificate{}
	require.NoError(t, manager.client.Get(ctx, client.ObjectKeyFromObject(user), certificate))
	require.NoError(t, manager.client.Delete(ctx, certificate))
	require.NoError(t, reconcile())
	require.NoError(t, manager.client.Get(ctx, client.ObjectKeyFromObject(user), certificate))
	require.NoError(t, manager.client.Get(ctx, client.ObjectKeyFromObject(secret), secret))
	require.Equal(t, password, secret.Data[v1alpha1.PasswordKey], "the password must not change")
}

// The Secret was made without a password, because includeJKS was off when the Certificate was created.
func TestDeletedCertificateIsCreatedAgainWithJKS(t *testing.T) {
	ctx := t.Context()
	manager, err := newMock(newMockCluster())
	require.NoError(t, err)
	user := newMockUser()
	user.UID = "user"
	user.Spec.IncludeJKS = false
	reconcile := func() error {
		_, err := manager.ReconcileUserCertificate(ctx, user, scheme.Scheme, "cluster.local")
		return err
	}
	require.ErrorAs(t, reconcile(), &errorfactory.ResourceNotReady{})
	secret := newMockUserSecret()
	delete(secret.Data, v1alpha1.PasswordKey)
	require.NoError(t, manager.client.Create(ctx, secret))
	require.NoError(t, reconcile())

	certificate := &certv1.Certificate{}
	require.NoError(t, manager.client.Get(ctx, client.ObjectKeyFromObject(user), certificate))
	require.NoError(t, manager.client.Delete(ctx, certificate))
	user.Spec.IncludeJKS = true
	require.NotErrorAs(t, reconcile(), &errorfactory.APIFailure{})
	require.NoError(t, manager.client.Get(ctx, client.ObjectKeyFromObject(user), certificate))
	require.NotNil(t, certificate.Spec.Keystores)
	require.NoError(t, manager.client.Get(ctx, client.ObjectKeyFromObject(secret), secret))
	require.NotEmpty(t, secret.Data[v1alpha1.PasswordKey])
}

func TestReconcileUserCertificate(t *testing.T) {
	clusterDomain := "cluster.local"
	manager, err := newMock(newMockCluster())
	if err != nil {
		t.Error("Expected no error during initialization, got:", err)
	}
	ctx := context.Background()

	if err := manager.client.Create(context.TODO(), newMockUser()); err != nil {
		t.Error("Expected no error, got:", err)
	}
	if _, err := manager.ReconcileUserCertificate(ctx, newMockUser(), scheme.Scheme, clusterDomain); err == nil {
		t.Error("Expected resource not ready error, got nil")
	} else if reflect.TypeOf(err) != reflect.TypeOf(errorfactory.ResourceNotReady{}) {
		t.Error("Expected resource not ready error, got:", reflect.TypeOf(err))
	}
	if err := manager.client.Delete(context.TODO(), newMockUserSecret()); err != nil {
		t.Error("could not delete test secret")
	}
	if err := manager.client.Create(context.TODO(), newMockUserSecret()); err != nil {
		t.Error("could not update test secret")
	}
	if _, err := manager.ReconcileUserCertificate(ctx, newMockUser(), scheme.Scheme, clusterDomain); err != nil {
		t.Error("Expected no error, got:", err)
	}

	// Test IssuerRef case
	user := newMockUser()
	user.Spec.PKIBackendSpec = &v1alpha1.PKIBackendSpec{
		IssuerRef: &cmmeta.IssuerReference{
			Name:  "test",
			Kind:  "testKind",
			Group: "testGroup",
		},
	}

	if _, err := manager.ReconcileUserCertificate(ctx, user, scheme.Scheme, clusterDomain); err != nil {
		t.Error("Expected no error, got:", err)
	}

	// Test cert duration
	user = newMockUser()
	user.Spec.ExpirationSeconds = util.Int32Pointer(7200)

	if _, err := manager.ReconcileUserCertificate(ctx, user, scheme.Scheme, clusterDomain); err != nil {
		t.Error("Expected no error, got:", err)
	}

	// Test error conditions
	manager, err = newMock(newMockCluster())
	if err != nil {
		t.Error("Expected no error during initialization, got:", err)
	}
	if err := manager.client.Create(context.TODO(), newMockUser()); err != nil {
		t.Error("Expected no error, got:", err)
	}
	if err := manager.client.Create(context.TODO(),
		manager.clusterCertificateForUser(newMockUser(), clusterDomain)); err != nil {
		t.Error("Expected no error, got:", err)
	}
	if _, err := manager.ReconcileUserCertificate(ctx, newMockUser(), scheme.Scheme, clusterDomain); err == nil {
		t.Error("Expected  error, got nil")
	}
}
