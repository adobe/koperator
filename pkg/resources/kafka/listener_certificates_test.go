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
	"testing"

	"emperror.dev/errors"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	"github.com/banzaicloud/koperator/pkg/resources"
)

// Each listener with SSL gets its own secret, or else the generated one. A listener without SSL gets none.
func TestCertificateVolumes(t *testing.T) {
	listener := func(name string, protocol v1beta1.SecurityProtocol, secret string) v1beta1.CommonListenerSpec {
		spec := v1beta1.CommonListenerSpec{Name: name, Type: protocol}
		if secret != "" {
			spec.ServerSSLCertSecret = &corev1.LocalObjectReference{Name: secret}
		}
		return spec
	}
	spec := v1beta1.KafkaClusterSpec{ListenersConfig: v1beta1.ListenersConfig{
		InternalListeners: []v1beta1.InternalListenerConfig{
			{CommonListenerSpec: listener("plain-in", v1beta1.SecurityProtocolPlaintext, "")},
			{CommonListenerSpec: listener("ssl-in", v1beta1.SecurityProtocolSSL, "")},
		},
		ExternalListeners: []v1beta1.ExternalListenerConfig{
			{CommonListenerSpec: listener("plain-out", v1beta1.SecurityProtocolPlaintext, "")},
			{CommonListenerSpec: listener("ssl-out", v1beta1.SecurityProtocolSSL, "own-server")},
		},
	}}
	secretsByPath := func() map[string]string {
		secrets, paths := map[string]string{}, map[string]string{}
		var volumes, mounts []string
		for _, volume := range getVolumes(nil, nil, spec, "kafka", 0) {
			volumes = append(volumes, volume.Name)
			if volume.Secret != nil {
				secrets[volume.Name] = volume.Secret.SecretName
			}
		}
		for _, mount := range getVolumeMounts(nil, nil, spec, "kafka") {
			mounts = append(mounts, mount.Name)
			if secret, ok := secrets[mount.Name]; ok {
				paths[mount.MountPath] = secret
			}
		}
		require.ElementsMatch(t, volumes, mounts)
		return paths
	}
	serverPaths := map[string]string{
		serverKeystorePath + "/ssl-in":  "kafka-server-certificate",
		serverKeystorePath + "/ssl-out": "own-server",
	}
	require.Equal(t, serverPaths, secretsByPath())

	spec.ClientSSLCertSecret = &corev1.LocalObjectReference{Name: "own-client"}
	serverPaths[clientKeystorePath] = "own-client"
	require.Equal(t, serverPaths, secretsByPath())

	spec.ClientSSLCertSecret = nil
	spec.ListenersConfig.SSLSecrets = &v1beta1.SSLSecrets{}
	serverPaths[clientKeystorePath] = "kafka-controller"
	require.Equal(t, serverPaths, secretsByPath())
}

// The operator waits for a secret that it generates. A wrong secret of the user is an error.
func TestCertificateSecretThatCannotBeUsed(t *testing.T) {
	own := &corev1.LocalObjectReference{Name: "own"}
	for name, tc := range map[string]struct {
		own    *corev1.LocalObjectReference
		secret string // exists, but without data
		waits  bool
	}{
		"not generated yet":   {waits: true},
		"server not complete": {secret: "kafka-server-certificate", waits: true},
		"client not complete": {secret: "kafka-controller", waits: true},
		"own is missing":      {own: own},
		"own is not complete": {own: own, secret: "own"},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := &v1beta1.KafkaCluster{ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka"}}
			cluster.Spec.ListenersConfig.SSLSecrets = &v1beta1.SSLSecrets{}
			cluster.Spec.ClientSSLCertSecret = tc.own
			c := newTestClient(t, cluster)
			if tc.secret != "" {
				require.NoError(t, c.Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: tc.secret, Namespace: "kafka"}}))
			}
			r := &Reconciler{Reconciler: resources.Reconciler{Client: c, KafkaCluster: cluster}}

			_, serverErr := getListenerSSLCertSecret(c, v1beta1.CommonListenerSpec{ServerSSLCertSecret: tc.own}, "kafka", "kafka")
			_, _, clientErr := r.getClientPasswordKeyAndUser()
			for _, err := range []error{serverErr, clientErr} {
				require.Error(t, err)
				require.Equal(t, tc.waits, errors.As(err, &errorfactory.ResourceNotReady{}), "got: %v", err)
			}
		})
	}
}

// The name in the certificate of the operator becomes a superuser, so it must come from the secret that is used.
func TestClientCertificateOfTheUser(t *testing.T) {
	generated, generatedPassword := keystoreSecret(t, "kafka-controller", "generated")
	own, ownPassword := keystoreSecret(t, "own", "own")
	cluster := &v1beta1.KafkaCluster{ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka"}}
	cluster.Spec.ListenersConfig.SSLSecrets = &v1beta1.SSLSecrets{}
	r := &Reconciler{Reconciler: resources.Reconciler{Client: newTestClient(t, cluster, generated, own), KafkaCluster: cluster}}

	password, user, err := r.getClientPasswordKeyAndUser()
	require.NoError(t, err)
	require.Equal(t, []string{generatedPassword, "CN=generated"}, []string{password, user})

	cluster.Spec.ClientSSLCertSecret = &corev1.LocalObjectReference{Name: "own"}
	password, user, err = r.getClientPasswordKeyAndUser()
	require.NoError(t, err)
	require.Equal(t, []string{ownPassword, "CN=own"}, []string{password, user})
}
