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

// Package crdupgrade tests objects that were stored under an older CRD. It uses its own control plane, because it
// changes the CRD.
package crdupgrade

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

func TestClusterWithoutBrokersCanStillBeUpdatedAndDeleted(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, v1beta1.AddToScheme(scheme))
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))

	env := &envtest.Environment{
		ErrorIfCRDPathMissing: true,
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "..", "config", "base", "crds", "kafka.banzaicloud.io_kafkaclusters.yaml"),
		},
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })

	c, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)

	// setMinItems changes the minItems rule of spec.brokers in the installed CRD. nil removes it, like the old CRD.
	setMinItems := func(minItems *int64) {
		crd := &apiextensionsv1.CustomResourceDefinition{}
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "kafkaclusters.kafka.banzaicloud.io"}, crd))
		spec := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
		brokers := spec.Properties["brokers"]
		brokers.MinItems = minItems
		spec.Properties["brokers"] = brokers
		crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"] = spec
		require.NoError(t, c.Update(ctx, crd))
	}
	newCluster := func(name string) *v1beta1.KafkaCluster {
		return &v1beta1.KafkaCluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Finalizers: []string{"example.com/test"}},
			Spec: v1beta1.KafkaClusterSpec{
				Brokers: []v1beta1.Broker{},
				ListenersConfig: v1beta1.ListenersConfig{
					InternalListeners: []v1beta1.InternalListenerConfig{{
						CommonListenerSpec: v1beta1.CommonListenerSpec{
							Name: "internal", Type: "plaintext", ContainerPort: 29092, UsedForInnerBrokerCommunication: true,
						},
					}},
				},
			},
		}
	}
	// The API server takes a moment to apply a changed CRD.
	rejectsEmptyBrokers := func(want bool) {
		require.Eventually(t, func() bool {
			return apierrors.IsInvalid(c.Create(ctx, newCluster("probe"), client.DryRunAll)) == want
		}, 30*time.Second, 200*time.Millisecond)
	}

	setMinItems(nil)
	rejectsEmptyBrokers(false)
	cluster := newCluster("stored-without-brokers")
	require.NoError(t, c.Create(ctx, cluster))

	minItems := int64(1)
	setMinItems(&minItems)
	rejectsEmptyBrokers(true)

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	cluster.Status.State = v1beta1.KafkaClusterReconciling
	require.NoError(t, c.Status().Update(ctx, cluster), "status update")

	require.NoError(t, c.Delete(ctx, cluster))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	cluster.Finalizers = nil
	require.NoError(t, c.Update(ctx, cluster), "finalizer removal")
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)))
}
