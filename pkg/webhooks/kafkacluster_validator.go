// Copyright © 2022 Cisco Systems, Inc. and/or its affiliates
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

package webhooks

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"

	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/go-logr/logr"

	banzaicloudv1beta1 "github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/util"
)

type KafkaClusterValidator struct {
	Log logr.Logger
}

func (s KafkaClusterValidator) ValidateUpdate(_ context.Context, kafkaClusterOld, kafkaClusterNew *banzaicloudv1beta1.KafkaCluster) (warnings admission.Warnings, err error) {
	allErrs := checkListeners(&kafkaClusterNew.Spec)
	// Only reject the removal of the last broker. A cluster that already has none, or is being deleted, must still
	// accept updates, because the operator removes its finalizers with one.
	if len(kafkaClusterOld.Spec.Brokers) > 0 && kafkaClusterNew.DeletionTimestamp == nil {
		allErrs = append(allErrs, checkBrokersNotEmpty(&kafkaClusterNew.Spec)...)
	}
	return nil, rejection(s.Log, kafkaClusterNew, allErrs)
}

func (s KafkaClusterValidator) ValidateCreate(_ context.Context, kafkaCluster *banzaicloudv1beta1.KafkaCluster) (warnings admission.Warnings, err error) {
	return nil, rejection(s.Log, kafkaCluster, append(checkListeners(&kafkaCluster.Spec), checkBrokersNotEmpty(&kafkaCluster.Spec)...))
}

func (s KafkaClusterValidator) ValidateDelete(_ context.Context, _ *banzaicloudv1beta1.KafkaCluster) (warnings admission.Warnings, err error) {
	return nil, nil
}

// checkBrokersNotEmpty rejects an empty broker list. The CRD has the same rule, but Helm does not upgrade CRDs.
func checkBrokersNotEmpty(kafkaClusterSpec *banzaicloudv1beta1.KafkaClusterSpec) field.ErrorList {
	if len(kafkaClusterSpec.Brokers) > 0 {
		return nil
	}
	return field.ErrorList{field.Required(field.NewPath("spec").Child("brokers"),
		"at least one broker is required; to remove all brokers, delete the KafkaCluster")}
}

// checkListeners validates the spec.listenersConfig object
func checkListeners(kafkaClusterSpec *banzaicloudv1beta1.KafkaClusterSpec) field.ErrorList {
	return slices.Concat(
		checkUniqueListenerContainerPort(kafkaClusterSpec.ListenersConfig),
		checkExternalListenerStartingPort(kafkaClusterSpec),
		checkTargetPortsCollisionForEnvoy(kafkaClusterSpec))
}

// checkUniqueListenerContainerPort checks for duplicate containerPort numbers across both internal and external listeners
// which would subsequently generate a "Duplicate value" error when creating a Service which accumulates all these ports.
// The first time a port number is found will not be reported as duplicate; only subsequent instances using that port are.
// (this is done to keep in tune with the way the K8s Service would report the "Duplicate value" error which ignores the first instance)
func checkUniqueListenerContainerPort(listeners banzaicloudv1beta1.ListenersConfig) field.ErrorList {
	var allErrs field.ErrorList
	var containerPorts = make(map[int32]int)

	for i, intListener := range listeners.InternalListeners {
		containerPorts[intListener.ContainerPort] += 1
		if containerPorts[intListener.ContainerPort] > 1 {
			fldErr := field.Duplicate(field.NewPath("spec").Child("listenersConfig").Child("internalListeners").Index(i).Child("containerPort"), intListener.ContainerPort)
			allErrs = append(allErrs, fldErr)
		}
	}
	for i, extListener := range listeners.ExternalListeners {
		containerPorts[extListener.ContainerPort] += 1
		if containerPorts[extListener.ContainerPort] > 1 {
			fldErr := field.Duplicate(field.NewPath("spec").Child("listenersConfig").Child("externalListeners").Index(i).Child("containerPort"), extListener.ContainerPort)
			allErrs = append(allErrs, fldErr)
		}
	}

	return allErrs
}

// checkExternalListenerStartingPort checks the generic sanity of the resulting external port (valid number between 1 and 65535)
func checkExternalListenerStartingPort(kafkaClusterSpec *banzaicloudv1beta1.KafkaClusterSpec) field.ErrorList {
	var allErrs field.ErrorList
	const maxPort int32 = 65535
	for i, extListener := range kafkaClusterSpec.ListenersConfig.ExternalListeners {
		// Two values are not added to the broker IDs: with NodePort, 0 lets Kubernetes choose the ports. With the other
		// access methods, -1 turns on TLS, and all brokers use the anyCastPort.
		if extListener.GetAccessMethod() == corev1.ServiceTypeNodePort {
			if extListener.ExternalStartingPort == 0 {
				continue
			}
		} else if extListener.TLSEnabled() {
			continue
		}

		var outOfRangeBrokerIDs, collidingPortsBrokerIDs []int32
		for _, broker := range kafkaClusterSpec.Brokers {
			externalPort := util.GetExternalPortForBroker(extListener.ExternalStartingPort, broker.Id)
			if externalPort < 1 || externalPort > maxPort {
				outOfRangeBrokerIDs = append(outOfRangeBrokerIDs, broker.Id)
			}

			if kafkaClusterSpec.GetIngressController() == "envoy" {
				// Envoy serves only the listeners with LoadBalancer. With NodePort, the anyCastPort has no effect.
				if extListener.GetAccessMethod() == corev1.ServiceTypeLoadBalancer && externalPort == extListener.GetAnyCastPort() {
					collidingPortsBrokerIDs = append(collidingPortsBrokerIDs, broker.Id)
				}
				if externalPort == kafkaClusterSpec.EnvoyConfig.GetEnvoyAdminPort() || externalPort == kafkaClusterSpec.EnvoyConfig.GetEnvoyHealthCheckPort() {
					collidingPortsBrokerIDs = append(collidingPortsBrokerIDs, broker.Id)
				}
			}
		}

		if len(outOfRangeBrokerIDs) > 0 {
			errmsg := invalidExternalListenerStartingPortErrMsg + ": " + fmt.Sprintf("ExternalListener '%s' would generate external access port numbers (externalStartingPort + Broker ID) that are out of range (not between 1 and 65535) for brokers %v", extListener.Name, outOfRangeBrokerIDs)
			fldErr := field.Invalid(field.NewPath("spec").Child("listenersConfig").Child("externalListeners").Index(i).Child("externalStartingPort"), extListener.ExternalStartingPort, errmsg)
			allErrs = append(allErrs, fldErr)
		}

		if len(collidingPortsBrokerIDs) > 0 {
			errmsg := invalidExternalListenerStartingPortErrMsg + ": " + fmt.Sprintf("ExternalListener '%s' would generate external access port numbers ("+ //nolint:goconst
				"externalStartingPort + Broker ID) that collide with either the envoy admin port ('%d'), the envoy health-check port ('%d'), or the anyCastPort ('%d') for brokers %v",
				extListener.Name, kafkaClusterSpec.EnvoyConfig.GetEnvoyAdminPort(), kafkaClusterSpec.EnvoyConfig.GetEnvoyHealthCheckPort(), extListener.GetAnyCastPort(), collidingPortsBrokerIDs)
			fldErr := field.Invalid(field.NewPath("spec").Child("listenersConfig").Child("externalListeners").Index(i).Child("externalStartingPort"), extListener.ExternalStartingPort, errmsg)
			allErrs = append(allErrs, fldErr)
		}
	}
	return allErrs
}

// checkTargetPortsCollisionForEnvoy checks if the anyCastPort, on which Envoy listens, collides with the other container ports for envoy deployment
func checkTargetPortsCollisionForEnvoy(kafkaClusterSpec *banzaicloudv1beta1.KafkaClusterSpec) field.ErrorList {
	if kafkaClusterSpec.GetIngressController() != "envoy" {
		return nil
	}

	var allErrs field.ErrorList

	ap := kafkaClusterSpec.EnvoyConfig.GetEnvoyAdminPort()
	hcp := kafkaClusterSpec.EnvoyConfig.GetEnvoyHealthCheckPort()

	if ap == hcp {
		errmsg := invalidContainerPortForIngressControllerErrMsg + ": The envoy configuration uses an admin port number that collides with the health-check port number" //nolint:goconst
		fldErr := field.Invalid(field.NewPath("spec").Child("envoyConfig").Child("adminPort"), kafkaClusterSpec.EnvoyConfig.GetEnvoyAdminPort(), errmsg)
		allErrs = append(allErrs, fldErr)
	}

	for i, extListener := range kafkaClusterSpec.ListenersConfig.ExternalListeners {
		// the anyCastPort only has impact while using LoadBalancer to access the Kafka cluster
		if extListener.GetAccessMethod() != corev1.ServiceTypeLoadBalancer {
			continue
		}

		// Each Envoy of the listener can have its own ports. The merge changes its input, so it gets a copy.
		ingressConfigs, _, err := util.GetIngressConfigs(*kafkaClusterSpec, *extListener.DeepCopy())
		anyCastPortPath := field.NewPath("spec").Child("listenersConfig").Child("externalListeners").Index(i).Child("anyCastPort")
		if err != nil {
			allErrs = append(allErrs, field.InternalError(anyCastPortPath, err))
			continue
		}
		collidesWith := func(port func(*banzaicloudv1beta1.EnvoyConfig) int32) bool {
			for _, ingressConfig := range ingressConfigs {
				if port(ingressConfig.EnvoyConfig) == extListener.GetAnyCastPort() {
					return true
				}
			}
			return false
		}

		if collidesWith((*banzaicloudv1beta1.EnvoyConfig).GetEnvoyAdminPort) {
			errmsg := invalidContainerPortForIngressControllerErrMsg + ": " + fmt.Sprintf(
				"ExternalListener '%s' uses an anyCastPort that collides with the envoy's admin port", extListener.Name)
			allErrs = append(allErrs, field.Invalid(anyCastPortPath, extListener.GetAnyCastPort(), errmsg))
		}

		if collidesWith((*banzaicloudv1beta1.EnvoyConfig).GetEnvoyHealthCheckPort) {
			errmsg := invalidContainerPortForIngressControllerErrMsg + ": " + fmt.Sprintf(
				"ExternalListener '%s' uses an anyCastPort that collides with the envoy's health-check port", extListener.Name)
			allErrs = append(allErrs, field.Invalid(anyCastPortPath, extListener.GetAnyCastPort(), errmsg))
		}
	}

	return allErrs
}
