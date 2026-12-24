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

package k8sutil

import (
	"errors"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/banzaicloud/koperator/pkg/errorfactory"
)

func TestExplainNodeAccessError(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "node-0", errors.New("no access"))

	explained := ExplainNodeAccessError(forbidden)
	for _, want := range []string{"'get' permission on 'nodes'", "rbac.nodeAccess.enabled=true"} {
		if !strings.Contains(explained.Error(), want) {
			t.Errorf("error %q does not contain %q", explained, want)
		}
	}
	if !apierrors.IsForbidden(explained) {
		t.Error("the original error must stay wrapped")
	}
	var nodeAccessForbidden errorfactory.NodeAccessForbidden
	if !errors.As(explained, &nodeAccessForbidden) {
		t.Error("forbidden node access must be typed as errorfactory.NodeAccessForbidden")
	}

	other := errors.New("timeout")
	if got := ExplainNodeAccessError(other); got != other {
		t.Errorf("unrelated error changed to %q", got)
	}
}
