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

// Package access finds the namespaces that the operator is able to watch.
package access

import (
	"context"
	_ "embed"
	"slices"

	"emperror.dev/errors"
	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

//go:embed namespaced-rules.yaml
var namespacedRules []byte

// Check returns the namespaces where the operator may list and watch every namespaced resource that it
// uses. One informer without these permissions stops all controllers, in every namespace.
// The second result holds the missing permissions of the other namespaces.
func Check(ctx context.Context, c client.Client, namespaces []string) ([]string, map[string][]string, error) {
	var role rbacv1.ClusterRole
	if err := yaml.Unmarshal(namespacedRules, &role); err != nil {
		return nil, nil, errors.WrapIf(err, "could not parse the namespaced RBAC rules")
	}

	var accessible []string
	missing := map[string][]string{}
	for _, namespace := range namespaces {
		for _, rule := range role.Rules {
			for _, verb := range []string{"list", "watch"} {
				if !slices.Contains(rule.Verbs, verb) {
					continue
				}
				for _, group := range rule.APIGroups {
					for _, resource := range rule.Resources {
						review := &authorizationv1.SelfSubjectAccessReview{
							Spec: authorizationv1.SelfSubjectAccessReviewSpec{
								ResourceAttributes: &authorizationv1.ResourceAttributes{
									Namespace: namespace, Group: group, Resource: resource, Verb: verb,
								},
							},
						}
						if err := c.Create(ctx, review); err != nil {
							return nil, nil, errors.WrapIfWithDetails(err, "could not review access", "namespace", namespace)
						}
						if !review.Status.Allowed {
							missing[namespace] = append(missing[namespace], verb+" "+resource)
						}
					}
				}
			}
		}
		if len(missing[namespace]) == 0 {
			accessible = append(accessible, namespace)
		}
	}
	return accessible, missing, nil
}
