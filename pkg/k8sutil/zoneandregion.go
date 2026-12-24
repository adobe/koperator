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

package k8sutil

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	runtimeClient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/banzaicloud/koperator/pkg/errorfactory"
)

// ExplainNodeAccessError names the missing permission and the chart setting when a Node read is forbidden.
func ExplainNodeAccessError(err error) error {
	if apierrors.IsForbidden(err) {
		return errorfactory.New(errorfactory.NodeAccessForbidden{}, err,
			"the operator needs the 'get' permission on 'nodes', set rbac.nodeAccess.enabled=true in the Helm chart")
	}
	return err
}

func getSpecificNodeLabels(nodeName string, client runtimeClient.Reader, filter []string) (map[string]string, error) {
	node := &corev1.Node{}
	err := client.Get(context.TODO(), types.NamespacedName{Name: nodeName, Namespace: ""}, node)
	if err != nil {
		return nil, ExplainNodeAccessError(err)
	}
	requestedLabels := map[string]string{}

	for _, label := range filter {
		if val, ok := node.Labels[label]; ok {
			requestedLabels[label] = val
		}
	}
	return requestedLabels, nil
}
