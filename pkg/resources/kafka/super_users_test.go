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

package kafka

import (
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	certutil "github.com/banzaicloud/koperator/pkg/util/cert"
)

// keystoreSecret returns a secret with the keystore of a certificate with this common name, and its password.
func keystoreSecret(t *testing.T, name, commonName string) (*corev1.Secret, string) {
	t.Helper()
	keyPEM, err := certutil.GeneratePrivateKeyInPemFormat()
	require.NoError(t, err)
	key, err := certutil.DecodePrivateKeyBytes(keyPEM)
	require.NoError(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: commonName}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	require.NoError(t, err)
	certificate, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	keystore, password, err := certutil.GenerateJKS([]*x509.Certificate{certificate}, keyPEM)
	require.NoError(t, err)
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kafka"},
		Data: map[string][]byte{
			v1alpha1.TLSJKSKeyStore: keystore, v1alpha1.TLSJKSTrustStore: keystore, v1alpha1.PasswordKey: password,
		},
	}, string(password)
}

// The brokers connect with the certificate of the listener that they use, so its name must be a superuser, also if a
// listener with its own certificate stands before it.
func TestSuperUsersHaveTheNameOfTheListenerCertificate(t *testing.T) {
	t.Parallel()
	generated, generatedPassword := keystoreSecret(t, "kafka-server-certificate", "generated")
	custom, customPassword := keystoreSecret(t, "custom", "custom")
	cluster := &v1beta1.KafkaCluster{ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka"}}
	cluster.Spec.ListenersConfig = v1beta1.ListenersConfig{
		SSLSecrets: &v1beta1.SSLSecrets{},
		InternalListeners: []v1beta1.InternalListenerConfig{
			{CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "clients", Type: v1beta1.SecurityProtocolSSL}},
			{CommonListenerSpec: v1beta1.CommonListenerSpec{
				Name: "partners", Type: v1beta1.SecurityProtocolSSL, ServerSSLCertSecret: &corev1.LocalObjectReference{Name: "custom"},
			}},
			{CommonListenerSpec: v1beta1.CommonListenerSpec{
				Name: "brokers", Type: v1beta1.SecurityProtocolSSL, UsedForInnerBrokerCommunication: true,
			}},
		},
	}
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(generated, custom).Build()

	passwords, superUsers, err := New(c, c, cluster, nil).getServerPasswordKeysAndUsers()
	require.NoError(t, err)
	require.Equal(t, []string{"CN=generated"}, superUsers)
	require.Equal(t, map[string]string{
		"clients": generatedPassword, "partners": customPassword, "brokers": generatedPassword,
	}, passwords)
}
