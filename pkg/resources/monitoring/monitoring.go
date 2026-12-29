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

// Package monitoring creates the configuration of the JMX exporters of Kafka and Cruise Control.
package monitoring

import (
	"fmt"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/k8sutil"
	"github.com/banzaicloud/koperator/pkg/resources"
	"github.com/banzaicloud/koperator/pkg/resources/templates"
)

const (
	// BrokerJmxTemplate is the name of the ConfigMap for Kafka
	BrokerJmxTemplate = "%s-kafka-jmx-exporter"
	// CruiseControlJmxTemplate is the name of the ConfigMap for Cruise Control
	CruiseControlJmxTemplate = "%s-cc-jmx-exporter"
)

// Reconciler implements the Component Reconciler
type Reconciler struct {
	resources.Reconciler
}

// New creates a new reconciler for the monitoring of Kafka and Cruise Control
func New(client client.Client, cluster *v1beta1.KafkaCluster) *Reconciler {
	return &Reconciler{Reconciler: resources.Reconciler{Client: client, KafkaCluster: cluster}}
}

// Reconcile implements the reconcile logic for the monitoring of Kafka and Cruise Control
func (r *Reconciler) Reconcile(log logr.Logger) error {
	config := r.KafkaCluster.Spec.MonitoringConfig
	if err := r.reconcileConfigMap(log.WithValues("component", "kafka_monitoring"),
		BrokerJmxTemplate, "kafka-jmx", config.GetKafkaJMXExporterConfig()); err != nil {
		return err
	}
	if r.KafkaCluster.Spec.CruiseControlConfig.CruiseControlEndpoint != "" {
		return nil // Cruise Control is not managed by the operator
	}
	return r.reconcileConfigMap(log.WithValues("component", "cruisecontrol_monitoring"),
		CruiseControlJmxTemplate, "cruisecontrol-jmx", config.GetCCJMXExporterConfig())
}

func (r *Reconciler) reconcileConfigMap(log logr.Logger, nameTemplate, app, exporterConfig string) error {
	log.V(1).Info("Reconciling")
	name := r.KafkaCluster.Name
	if err := k8sutil.Reconcile(log, r.Client, &corev1.ConfigMap{
		ObjectMeta: templates.ObjectMeta(fmt.Sprintf(nameTemplate, name),
			map[string]string{v1beta1.AppLabelKey: app, v1beta1.KafkaCRLabelKey: name}, r.KafkaCluster),
		Data: map[string]string{"config.yaml": exporterConfig},
	}, r.KafkaCluster); err != nil {
		return err
	}
	log.V(1).Info("Reconciled")
	return nil
}
