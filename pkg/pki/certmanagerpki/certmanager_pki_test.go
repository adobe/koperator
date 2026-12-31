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
	"fmt"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"

	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	certutil "github.com/banzaicloud/koperator/pkg/util/cert"
	pkicommon "github.com/banzaicloud/koperator/pkg/util/pki"
)

const (
	testNamespace = "test-namespace"
)

func newServerSecret() *corev1.Secret {
	secret := &corev1.Secret{}
	secret.Name = fmt.Sprintf(pkicommon.BrokerServerCertTemplate, "test")
	secret.Namespace = testNamespace
	cert, key, _, _ := certutil.GenerateTestCert()
	secret.Data = map[string][]byte{
		corev1.TLSCertKey:       cert,
		corev1.TLSPrivateKeyKey: key,
		v1alpha1.CoreCACertKey:  cert,
	}
	return secret
}

func newControllerSecret() *corev1.Secret {
	secret := &corev1.Secret{}
	secret.Name = fmt.Sprintf(pkicommon.BrokerControllerTemplate, "test")
	secret.Namespace = testNamespace
	cert, key, _, _ := certutil.GenerateTestCert()
	secret.Data = map[string][]byte{
		corev1.TLSCertKey:       cert,
		corev1.TLSPrivateKeyKey: key,
		v1alpha1.CoreCACertKey:  cert,
	}
	return secret
}

func newCASecret() *corev1.Secret {
	secret := &corev1.Secret{}
	secret.Name = fmt.Sprintf(pkicommon.BrokerCACertTemplate, "test")
	secret.Namespace = "cert-manager"
	cert, key, _, _ := certutil.GenerateTestCert()
	secret.Data = map[string][]byte{
		corev1.TLSCertKey:       cert,
		corev1.TLSPrivateKeyKey: key,
		v1alpha1.CoreCACertKey:  cert,
	}
	return secret
}

func newPreCreatedSecret() *corev1.Secret {
	secret := &corev1.Secret{}
	secret.Name = "test-controller"
	secret.Namespace = testNamespace
	cert, key, _, _ := certutil.GenerateTestCert()
	secret.Data = map[string][]byte{
		v1alpha1.CAPrivateKeyKey: key,
		v1alpha1.CACertKey:       cert,
	}
	return secret
}

// The CA in the namespace of cert-manager goes only when the operator created it.
func TestFinalizePKI(t *testing.T) {
	ctx := context.Background()
	server := client.ObjectKey{Namespace: testNamespace, Name: "test-server-certificate"}
	controller := client.ObjectKey{Namespace: testNamespace, Name: "test-controller"}
	user := client.ObjectKey{Namespace: testNamespace, Name: "test-user"}
	ca := client.ObjectKey{Namespace: "cert-manager", Name: "test-ca-certificate"}

	for name, tc := range map[string]struct {
		change func(*v1beta1.SSLSecrets)
		kept   []client.ObjectKey
	}{
		"CA of the operator":  {func(*v1beta1.SSLSecrets) {}, []client.ObjectKey{user}},
		"issuer of the user":  {func(s *v1beta1.SSLSecrets) { s.IssuerRef = &cmmeta.IssuerReference{Name: "own"} }, []client.ObjectKey{user, ca}},
		"secrets of the user": {func(s *v1beta1.SSLSecrets) { s.Create = false }, []client.ObjectKey{server, controller, user, ca}},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := newMockCluster()
			tc.change(cluster.Spec.ListenersConfig.SSLSecrets)
			manager, err := newMock(cluster)
			require.NoError(t, err)
			for _, key := range []client.ObjectKey{server, controller, user, ca} {
				meta := metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}
				require.NoError(t, manager.client.Create(ctx, &certv1.Certificate{ObjectMeta: meta}))
				require.NoError(t, manager.client.Create(ctx, &corev1.Secret{ObjectMeta: meta}))
			}

			require.NoError(t, manager.FinalizePKI(ctx))
			require.NoError(t, manager.FinalizePKI(ctx), "a second run finds nothing to delete")

			var certificates certv1.CertificateList
			var secrets corev1.SecretList
			require.NoError(t, manager.client.List(ctx, &certificates))
			require.NoError(t, manager.client.List(ctx, &secrets))
			var keptCertificates, keptSecrets []client.ObjectKey
			for i := range certificates.Items {
				keptCertificates = append(keptCertificates, client.ObjectKeyFromObject(&certificates.Items[i]))
			}
			for i := range secrets.Items {
				keptSecrets = append(keptSecrets, client.ObjectKeyFromObject(&secrets.Items[i]))
			}
			require.ElementsMatch(t, tc.kept, keptCertificates)
			require.ElementsMatch(t, tc.kept, keptSecrets)
		})
	}
}

func TestReconcilePKI(t *testing.T) {
	cluster := newMockCluster()
	manager, err := newMock(cluster)
	if err != nil {
		t.Error("Expected no error during initialization, got:", err)
	}
	ctx := context.Background()

	if err := manager.client.Create(ctx, newServerSecret()); err != nil {
		t.Error("error during server secret creation", reflect.TypeOf(err))
	}
	if err := manager.ReconcilePKI(ctx, make(map[string]v1beta1.ListenerStatusList)); err != nil {
		if reflect.TypeOf(err) != reflect.TypeFor[errorfactory.ResourceNotReady]() {
			t.Error("Expected not ready error, got:", reflect.TypeOf(err))
		}
	}

	if err := manager.client.Create(ctx, newControllerSecret()); err != nil {
		t.Error("error during controller secret creation", reflect.TypeOf(err))
	}
	if err := manager.ReconcilePKI(ctx, make(map[string]v1beta1.ListenerStatusList)); err != nil {
		if reflect.TypeOf(err) != reflect.TypeFor[errorfactory.ResourceNotReady]() {
			t.Error("Expected not ready error, got:", reflect.TypeOf(err))
		}
	}

	if err := manager.client.Create(ctx, newCASecret()); err != nil {
		t.Error("error during CA secret creation", reflect.TypeOf(err))
	}
	if err := manager.ReconcilePKI(ctx, make(map[string]v1beta1.ListenerStatusList)); err != nil {
		t.Error("Expected successful reconcile, got:", err)
	}

	// Testing IssuerRef case
	cluster.Spec.ListenersConfig.SSLSecrets.IssuerRef = &cmmeta.IssuerReference{
		Name:  "test",
		Kind:  "testKind",
		Group: "testGroup",
	}
	manager, err = newMock(cluster)
	if err != nil {
		t.Error("Expected no error during initialization, got:", err)
	}

	if err := manager.ReconcilePKI(ctx, make(map[string]v1beta1.ListenerStatusList)); err != nil {
		t.Error("Expected successful reconcile, got:", err)
	}
	var issuers certv1.ClusterIssuerList
	require.NoError(t, manager.client.List(ctx, &issuers))
	require.Empty(t, issuers.Items, "the user brings an issuer")

	cluster.Spec.ListenersConfig.SSLSecrets.Create = false
	manager, err = newMock(cluster)
	if err != nil {
		t.Error("Expected no error during mocking the cluster, got:", err)
	}
	if err := manager.ReconcilePKI(ctx, make(map[string]v1beta1.ListenerStatusList)); err == nil {
		t.Error("Expected error got nil")
	} else if reflect.TypeOf(err) != reflect.TypeFor[errorfactory.ResourceNotReady]() {
		t.Error("Expected not ready error, got:", reflect.TypeOf(err))
	}
	if err := manager.client.Create(ctx, newPreCreatedSecret()); err != nil {
		t.Error("error during pre created secret creation", reflect.TypeOf(err))
	}
	if err := manager.ReconcilePKI(ctx, make(map[string]v1beta1.ListenerStatusList)); err != nil {
		t.Error("Expected successful reconcile, got:", err)
	}
}
