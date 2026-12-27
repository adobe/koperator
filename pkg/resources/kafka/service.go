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

package kafka

import (
	"context"
	"fmt"

	"emperror.dev/errors"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	apiutil "github.com/banzaicloud/koperator/api/util"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/resources/templates"
	"github.com/banzaicloud/koperator/pkg/util"
)

// publishNotReadyBrokers updates the Services that an older operator version created without publishNotReadyAddresses,
// for the brokers that this pass does not reconcile: those that left the spec, and with recoveryOnly also the others. A
// merge patch cannot conflict with the update of the same Service by another step of the pass.
func (r *Reconciler) publishNotReadyBrokers(ctx context.Context, recoveryOnly bool) error {
	var services corev1.ServiceList
	if err := r.List(ctx, &services, client.InNamespace(r.KafkaCluster.Namespace),
		client.MatchingLabels(apiutil.LabelsForKafka(r.KafkaCluster.Name))); err != nil {
		return errors.WrapIf(err, "failed to list broker services")
	}
	for i := range services.Items {
		svc := &services.Items[i]
		brokerID := svc.Spec.Selector[v1beta1.BrokerIdLabelKey]
		if brokerID == "" || svc.Spec.PublishNotReadyAddresses || !metav1.IsControlledBy(svc, r.KafkaCluster) ||
			(!recoveryOnly && util.GetBrokerFromKafkaClusterSpec(brokerID, r.KafkaCluster.Spec) != nil) {
			continue
		}
		patch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"publishNotReadyAddresses":true}}`))
		if err := r.Patch(ctx, svc, patch); client.IgnoreNotFound(err) != nil {
			return errors.WrapIfWithDetails(err, "failed to update broker service", "service", svc.Name)
		}
	}
	return nil
}

func (r *Reconciler) service(id int32, _ *v1beta1.BrokerConfig) *corev1.Service {
	var usedPorts []corev1.ServicePort
	// Append internal listener ports
	usedPorts = append(usedPorts,
		generateServicePortForIListeners(r.KafkaCluster.Spec.ListenersConfig.InternalListeners)...)
	// Append external listener ports
	usedPorts = append(usedPorts,
		generateServicePortForEListeners(r.KafkaCluster.Spec.ListenersConfig.ExternalListeners)...)
	// Append additional ports
	usedPorts = append(usedPorts,
		generateServicePortForAdditionalPorts(r.KafkaCluster.Spec.AdditionalPorts)...)

	usedPorts = append(usedPorts, corev1.ServicePort{
		Name:       metricsPortName,
		Port:       MetricsPort,
		TargetPort: intstr.FromInt(MetricsPort),
		Protocol:   corev1.ProtocolTCP,
	})

	svc := &corev1.Service{
		ObjectMeta: templates.ObjectMetaWithAnnotations(brokerHostName(r.KafkaCluster.Name, id),
			apiutil.MergeLabels(
				apiutil.LabelsForKafka(r.KafkaCluster.Name),
				map[string]string{v1beta1.BrokerIdLabelKey: fmt.Sprintf("%d", id)},
			),
			r.KafkaCluster.Spec.ListenersConfig.GetServiceAnnotations(),
			r.KafkaCluster),
		Spec: corev1.ServiceSpec{
			Type:                     corev1.ServiceTypeClusterIP,
			SessionAffinity:          corev1.ServiceAffinityNone,
			Selector:                 apiutil.MergeLabels(apiutil.LabelsForKafka(r.KafkaCluster.Name), map[string]string{v1beta1.BrokerIdLabelKey: fmt.Sprintf("%d", id)}),
			Ports:                    usedPorts,
			PublishNotReadyAddresses: true,
		},
	}
	if r.KafkaCluster.Spec.LocalDebugEnabled {
		svc.Spec.Type = corev1.ServiceTypeLoadBalancer
	}
	return svc
}
