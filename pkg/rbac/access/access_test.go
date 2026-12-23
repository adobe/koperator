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

package access

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestCheck(t *testing.T) {
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			review := obj.(*authorizationv1.SelfSubjectAccessReview)
			attributes := review.Spec.ResourceAttributes
			// "partial" lacks one permission, as with a Role from an older release
			lacked := attributes.Resource == "secrets" && attributes.Verb == "watch"
			review.Status.Allowed = attributes.Namespace == "granted" || (attributes.Namespace == "partial" && !lacked)
			return nil
		},
	}).Build()

	accessible, missing, err := Check(context.Background(), c, []string{"partial", "granted", "denied"})

	require.NoError(t, err)
	require.Equal(t, []string{"granted"}, accessible)
	require.Equal(t, []string{"watch secrets"}, missing["partial"])
	require.Contains(t, missing["denied"], "list kafkaclusters")
}
