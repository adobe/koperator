// Copyright © 2019 Cisco Systems, Inc. and/or its affiliates
// Copyright 2025 Adobe. All rights reserved.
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

package contour

import (
	corev1 "k8s.io/api/core/v1"

	"github.com/banzaicloud/koperator/api/v1beta1"
)

const (

	// EnvoyServiceName name for loadbalancer service
	ContourServiceName = "contour-svc-%s-%s"
	// EnvoyServiceNameWithScope name for loadbalancer service
	ContourServiceNameWithScope = "countour-svc-%s-%s-%s"
	// IngressControllerName name for contour ingress service
	IngressControllerName = "contour"
)

// ServesListener returns true if Contour serves the external listener. The broker services of the listener then belong to
// Contour, although they have the same names as the NodePort services.
func ServesListener(cluster *v1beta1.KafkaCluster, listener v1beta1.ExternalListenerConfig) bool {
	return cluster.Spec.GetIngressController() == IngressControllerName && listener.GetAccessMethod() == corev1.ServiceTypeClusterIP
}
