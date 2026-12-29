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

package certmanagerpki

import (
	"context"
	"fmt"
	"time"

	"emperror.dev/errors"

	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	"github.com/banzaicloud/koperator/pkg/resources/templates"

	certutil "github.com/banzaicloud/koperator/pkg/util/cert"
	pkicommon "github.com/banzaicloud/koperator/pkg/util/pki"

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	certmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

// FinalizeUserCertificate for cert-manager backend auto returns because controller references handle cleanup
func (c *certManager) FinalizeUserCertificate(_ context.Context, _ *v1alpha1.KafkaUser) (err error) {
	return
}

// ReconcileUserCertificate ensures a certificate/secret combination using cert-manager
func (c *certManager) ReconcileUserCertificate(
	ctx context.Context, user *v1alpha1.KafkaUser, scheme *runtime.Scheme, clusterDomain string) (*pkicommon.UserCertificate, error) {
	var secret *corev1.Secret
	// See if we have an existing certificate for this user already
	existing, err := c.getUserCertificate(ctx, user)

	switch {
	case apierrors.IsNotFound(err):
		// the certificate does not exist, let's make one
		// check if jks is required and create password for it
		if user.Spec.IncludeJKS {
			if err := c.injectJKSPassword(ctx, user); err != nil {
				return nil, err
			}
		}
		cert := c.clusterCertificateForUser(user, clusterDomain)
		if err = c.client.Create(ctx, cert); err != nil {
			return nil, errorfactory.New(errorfactory.APIFailure{}, err, "could not create user certificate")
		}
	case err != nil:
		// API failure, requeue
		return nil, errorfactory.New(errorfactory.APIFailure{}, err, "failed looking up user certificate")
	case user.Spec.IncludeJKS && (existing.Spec.Keystores == nil || existing.Spec.Keystores.JKS == nil):
		if err := c.addJKSKeystore(ctx, user, existing); err != nil {
			return nil, err
		}
	}

	// Get the secret created from the certificate
	secret, err = c.getUserSecret(ctx, user)
	if err != nil {
		return nil, err
	}

	// Ensure controller reference on user secret
	if err = pkicommon.EnsureControllerReference(ctx, user, secret, scheme, c.client); err != nil {
		return nil, err
	}

	return &pkicommon.UserCertificate{
		CA:          secret.Data[v1alpha1.CoreCACertKey],
		Certificate: secret.Data[corev1.TLSCertKey],
		Key:         secret.Data[corev1.TLSPrivateKeyKey],
	}, nil
}

// injectJKSPassword ensures that a secret contains JKS password when requested
func (c *certManager) injectJKSPassword(ctx context.Context, user *v1alpha1.KafkaUser) error {
	var err error
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      user.Spec.SecretName,
			Namespace: user.Namespace,
			// Garbage collection covers partial provisioning. cert-manager can still set a controller reference.
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: v1alpha1.GroupVersion.String(),
				Kind:       "KafkaUser",
				Name:       user.Name,
				UID:        user.UID,
			}},
		},
		Data: map[string][]byte{},
	}
	secret, err = certutil.EnsureSecretPassJKS(secret)
	if err != nil {
		return errorfactory.New(errorfactory.InternalError{}, err, "could not inject secret with jks password")
	}
	err = c.client.Create(ctx, secret)
	if apierrors.IsAlreadyExists(err) {
		// An earlier try may have ended after this step, or the Certificate was deleted. The Secret of anybody else stays as
		// it is.
		existing, getErr := c.readUserSecret(ctx, user)
		if getErr != nil {
			return getErr
		}
		owners := existing.OwnerReferences
		if len(owners) == 1 && owners[0].UID == user.UID {
			return c.ensureJKSPassword(ctx, existing)
		}
	}
	if err != nil {
		return errorfactory.New(errorfactory.APIFailure{}, err, "could not create secret with jks password")
	}

	return nil
}

// addJKSKeystore asks for a JKS keystore in the secret of a certificate that was created without one. cert-manager adds it
// without a new certificate, and needs the password in the secret for that.
func (c *certManager) addJKSKeystore(ctx context.Context, user *v1alpha1.KafkaUser, cert *certv1.Certificate) error {
	if cert.Spec.SecretName != user.Spec.SecretName {
		// The other Secret can belong to anybody.
		return errorfactory.New(errorfactory.ResourceNotReady{}, errors.New("secretName changed after the certificate was created"),
			"could not add jks keystore to user certificate", "secret of the certificate", cert.Spec.SecretName)
	}
	secret, err := c.readUserSecret(ctx, user)
	if err != nil {
		return err
	}
	if err := c.ensureJKSPassword(ctx, secret); err != nil {
		return err
	}
	if cert.Spec.Keystores == nil {
		cert.Spec.Keystores = &certv1.CertificateKeystores{}
	}
	cert.Spec.Keystores.JKS = jksKeystore(user)
	if err := c.client.Update(ctx, cert); err != nil {
		return errorfactory.New(errorfactory.APIFailure{}, err, "could not add jks keystore to user certificate")
	}
	return nil
}

// ensureJKSPassword adds a password to an existing secret that has none.
func (c *certManager) ensureJKSPassword(ctx context.Context, secret *corev1.Secret) error {
	if len(secret.Data[v1alpha1.PasswordKey]) > 0 {
		return nil
	}
	withPassword, err := certutil.EnsureSecretPassJKS(secret)
	if err != nil {
		return errorfactory.New(errorfactory.InternalError{}, err, "could not inject secret with jks password")
	}
	if err := c.client.Update(ctx, withPassword); err != nil {
		return errorfactory.New(errorfactory.APIFailure{}, err, "could not add jks password to user secret")
	}
	return nil
}

// getUserCertificate fetches the cert-manager Certificate for a user
func (c *certManager) getUserCertificate(ctx context.Context, user *v1alpha1.KafkaUser) (*certv1.Certificate, error) {
	cert := &certv1.Certificate{}
	err := c.client.Get(ctx, types.NamespacedName{Name: user.Name, Namespace: user.Namespace}, cert)
	return cert, err
}

func (c *certManager) readUserSecret(ctx context.Context, user *v1alpha1.KafkaUser) (*corev1.Secret, error) {
	secret := &corev1.Secret{}
	err := c.client.Get(ctx, types.NamespacedName{Name: user.Spec.SecretName, Namespace: user.Namespace}, secret)
	if apierrors.IsNotFound(err) {
		return nil, errorfactory.New(errorfactory.ResourceNotReady{}, err, "user secret not ready")
	}
	if err != nil {
		return nil, errorfactory.New(errorfactory.APIFailure{}, err, "failed to get user secret")
	}
	return secret, nil
}

// getUserSecret fetches the secret created from a cert-manager Certificate for a user
func (c *certManager) getUserSecret(ctx context.Context, user *v1alpha1.KafkaUser) (*corev1.Secret, error) {
	secret, err := c.readUserSecret(ctx, user)
	if err != nil {
		return nil, err
	}
	keys := []string{v1alpha1.CoreCACertKey, corev1.TLSCertKey, corev1.TLSPrivateKeyKey}
	if user.Spec.IncludeJKS {
		keys = append(keys, v1alpha1.TLSJKSKeyStore, v1alpha1.TLSJKSTrustStore, v1alpha1.PasswordKey)
	}
	for _, key := range keys {
		if len(secret.Data[key]) == 0 {
			return secret, errorfactory.New(errorfactory.ResourceNotReady{}, errors.New("user secret not populated yet"), "secret is not ready", "key", key)
		}
	}

	return secret, nil
}

// clusterCertificateForUser generates a Certificate object for a KafkaUser
func (c *certManager) clusterCertificateForUser(
	user *v1alpha1.KafkaUser, clusterDomain string) *certv1.Certificate {
	caName, caKind, caGroup := c.getCA(user)
	cert := &certv1.Certificate{
		ObjectMeta: templates.ObjectMetaWithKafkaUserOwnerAndWithoutLabels(user.GetName(), user),
		Spec: certv1.CertificateSpec{
			SecretName: user.Spec.SecretName,
			PrivateKey: &certv1.CertificatePrivateKey{
				Encoding: certv1.PKCS8,
			},
			CommonName: user.GetName(),
			URIs:       []string{fmt.Sprintf(spiffeIdTemplate, clusterDomain, user.GetNamespace(), user.GetName())},
			Usages:     []certv1.KeyUsage{certv1.UsageClientAuth, certv1.UsageServerAuth},
			IssuerRef: certmeta.IssuerReference{
				Name:  caName,
				Kind:  caKind,
				Group: caGroup,
			},
			Duration: &metav1.Duration{Duration: time.Duration(user.Spec.GetExpirationSeconds()) * time.Second},
		},
	}
	if user.Spec.IncludeJKS {
		cert.Spec.Keystores = &certv1.CertificateKeystores{JKS: jksKeystore(user)}
	}
	if len(user.Spec.DNSNames) > 0 {
		cert.Spec.DNSNames = user.Spec.DNSNames
	}
	return cert
}

// jksKeystore describes a JKS keystore in the secret of the user, with the password from the same secret.
func jksKeystore(user *v1alpha1.KafkaUser) *certv1.JKSKeystore {
	return &certv1.JKSKeystore{
		Create: true,
		PasswordSecretRef: certmeta.SecretKeySelector{
			LocalObjectReference: certmeta.LocalObjectReference{Name: user.Spec.SecretName},
			Key:                  v1alpha1.PasswordKey,
		},
	}
}

// getCA returns the CA name/kind/group for the KafkaCluster
func (c *certManager) getCA(user *v1alpha1.KafkaUser) (caName, caKind, caGroup string) {
	var issuerRef *certmeta.IssuerReference
	if user.Spec.PKIBackendSpec != nil {
		issuerRef = user.Spec.PKIBackendSpec.IssuerRef
	} else {
		issuerRef = c.cluster.Spec.ListenersConfig.SSLSecrets.IssuerRef
	}
	if issuerRef != nil {
		return issuerRef.Name, issuerRef.Kind, issuerRef.Group
	}
	// The issuer may not exist yet: a KafkaUser can be created together with its cluster.
	caKind = certv1.ClusterIssuerKind
	caName = fmt.Sprintf(pkicommon.BrokerClusterIssuerTemplate,
		c.cluster.Namespace, c.cluster.Name)
	caGroup = certv1.SchemeGroupVersion.Group
	return
}
