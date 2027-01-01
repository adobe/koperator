// Copyright © 2023 Cisco Systems, Inc. and/or its affiliates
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

package e2e

// Software versions used in e2e tests
// These versions are monitored by Renovate for automatic updates
const (
	// CertManagerVersion is the version of cert-manager Helm chart
	CertManagerVersion = "v1.22.0" // renovate: datasource=helm depName=cert-manager registryUrl=https://charts.jetstack.io

	// ContourVersion is the version of Contour ingress controller Helm chart
	ContourVersion = "0.10.0" // renovate: datasource=helm depName=contour registryUrl=https://projectcontour.github.io/helm-charts

	// PrometheusOperatorVersion is the version of kube-prometheus-stack Helm chart
	PrometheusOperatorVersion = "96.14.2" // renovate: datasource=helm depName=kube-prometheus-stack registryUrl=https://prometheus-community.github.io/helm-charts

	// ZookeeperOperatorVersion is the version of zookeeper-operator
	ZookeeperOperatorVersion = "0.2.15-adobe-20261230" // renovate: datasource=docker depName=ghcr.io/adobe/helm-charts/zookeeper-operator

	// KclVersion is the version of the kcl Kafka CLI image used by the internal produce/consume helpers
	KclVersion = "v0.20.0" // renovate: datasource=docker depName=ghcr.io/twmb/kcl

	// KafkaUpgradeFromVersion is the tag of the Kafka image that testKafkaUpgradeFromV39toV4 upgrades from. It is fixed on
	// purpose and not updated by Renovate: the test always upgrades from Kafka 3.9 to the image of the sample, which
	// Renovate updates.
	KafkaUpgradeFromVersion = "2.13-3.9.2-jdk21.0.13.1"
)
