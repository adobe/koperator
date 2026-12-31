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

package resources

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

func TestDeleteUnusedIngressRemembersTheSearch(t *testing.T) {
	searches := 0
	var listError error
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			searches++
			if listError != nil {
				return listError
			}
			return c.List(ctx, list, opts...)
		},
	}).Build()
	cluster := &v1beta1.KafkaCluster{ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka", UID: uuid.NewUUID()}}
	r := Reconciler{Client: c, KafkaCluster: cluster}
	search := func(ingress string) int {
		err := r.DeleteUnusedIngress(logr.Discard(), ingress, []string{"external"}, nil, nil, corev1.SchemeGroupVersion.WithKind("Service"))
		require.ErrorIs(t, err, listError)
		return searches
	}

	listError = context.DeadlineExceeded
	require.Equal(t, 1, search("envoy"))
	listError = nil
	require.Equal(t, 2, search("envoy"), "a failed search is tried again")
	require.Equal(t, 2, search("envoy"))
	require.Equal(t, 3, search("contour"), "each ingress has its own search")
	cluster.Generation++
	require.Equal(t, 4, search("envoy"))
	ingressSearches.Store(ingressSearch{cluster: cluster.UID, ingress: "envoy"},
		ingressSearchDone{generation: cluster.Generation, at: time.Now().Add(-ingressSearchInterval)})
	require.Equal(t, 5, search("envoy"))
}
