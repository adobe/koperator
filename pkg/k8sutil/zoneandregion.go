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
	apierrors "k8s.io/apimachinery/pkg/api/errors"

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
