// Copyright © 2022 Cisco Systems, Inc. and/or its affiliates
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

package webhooks

import (
	"strings"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	cantConnectErrorMsg                            = "failed to connect to kafka cluster"
	cantConnectAPIServerMsg                        = "failed to connect to Kubernetes API server"
	invalidReplicationFactorErrMsg                 = "replication factor is larger than the number of nodes in the kafka cluster"
	outOfRangeReplicationFactorErrMsg              = "replication factor must be larger than 0 (or set it to be -1 to use the broker's default)"
	outOfRangePartitionsErrMsg                     = "number of partitions must be larger than 0 (or set it to be -1 to use the broker's default)"
	invalidExternalListenerStartingPortErrMsg      = "invalid external listener starting port number"
	invalidContainerPortForIngressControllerErrMsg = "invalid trarget port number for ingress controller deployment"

	// errorDuringValidationMsg is added to infrastructure errors (e.g. failed to connect), but not to field validation errors
	errorDuringValidationMsg = "error during validation"
)

func IsAdmissionCantConnect(err error) bool {
	return apierrors.IsInternalError(err) && strings.Contains(err.Error(), cantConnectErrorMsg)
}

func IsAdmissionInvalidReplicationFactor(err error) bool {
	return apierrors.IsInvalid(err) && strings.Contains(err.Error(), invalidReplicationFactorErrMsg)
}

// rejection returns the answer of the webhook for an object with these errors, or nil if there are none.
func rejection(log logr.Logger, obj client.Object, errs field.ErrorList) error {
	if len(errs) == 0 {
		return nil
	}
	log.Info("rejected", "name", obj.GetName(), "namespace", obj.GetNamespace(), "invalid field(s)", errs.ToAggregate().Error())
	return apierrors.NewInvalid(obj.GetObjectKind().GroupVersionKind().GroupKind(), obj.GetName(), errs)
}
