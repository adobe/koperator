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
	"reflect"
	"slices"
	"strings"

	"emperror.dev/errors"

	"github.com/banzaicloud/k8s-objectmatcher/patch"

	"github.com/go-logr/logr"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	runtimeClient "sigs.k8s.io/controller-runtime/pkg/client"

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"

	"github.com/banzaicloud/koperator/pkg/util/kafka"
	properties "github.com/banzaicloud/koperator/properties/pkg"
)

// CreateIfMissing creates desired with its last-applied annotation and treats AlreadyExists as a no-op.
// It returns alreadyExists=true when the object already existed in the API server.
func CreateIfMissing(ctx context.Context, client runtimeClient.Client, desired runtime.Object, log logr.Logger) (bool, error) {
	desiredType := reflect.TypeOf(desired)
	if err := patch.DefaultAnnotator.SetLastAppliedAnnotation(desired); err != nil {
		return false, errors.WrapIf(err, "could not apply last state to annotation")
	}
	obj := desired.(runtimeClient.Object)
	if err := client.Create(ctx, obj); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return true, nil
		}
		return false, errorfactory.New(
			errorfactory.APIFailure{},
			err,
			"creating resource failed",
			"kind", desiredType, "name", obj.GetName(),
		)
	}
	log.Info("resource created", "kind", desiredType, "name", obj.GetName())
	return false, nil
}

// EnsureMissingObject creates the object returned by build only when key does not already exist.
// Existing objects are never updated.
func EnsureMissingObject(ctx context.Context, client runtimeClient.Client, key types.NamespacedName, existing runtimeClient.Object, build func() runtime.Object, log logr.Logger) error {
	err := client.Get(ctx, key, existing)
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return errorfactory.New(
			errorfactory.APIFailure{},
			err,
			"getting resource failed",
			"kind", reflect.TypeOf(existing), "name", key.Name,
		)
	}
	_, err = CreateIfMissing(ctx, client, build(), log)
	return err
}

// Reconcile reconciles K8S resources
func Reconcile(log logr.Logger, client runtimeClient.Client, desired runtime.Object, cr *v1beta1.KafkaCluster) error {
	desiredType := reflect.TypeOf(desired)
	var current = desired.DeepCopyObject().(runtimeClient.Object)
	var err error

	switch desired.(type) {
	default:
		key := runtimeClient.ObjectKeyFromObject(current)
		log = log.WithValues("kind", desiredType, "name", key.Name)

		err = client.Get(context.TODO(), key, current)
		if err != nil && !apierrors.IsNotFound(err) {
			return errorfactory.New(
				errorfactory.APIFailure{},
				err,
				"getting resource failed",
				"kind", desiredType, "name", key.Name,
			)
		}
		if apierrors.IsNotFound(err) {
			if err := patch.DefaultAnnotator.SetLastAppliedAnnotation(desired); err != nil {
				return errors.WrapIf(err, "could not apply last state to annotation")
			}
			if err := client.Create(context.TODO(), desired.(runtimeClient.Object)); err != nil {
				return errorfactory.New(
					errorfactory.APIFailure{},
					err,
					"creating resource failed",
					"kind", desiredType, "name", key.Name,
				)
			}
			log.Info("resource created")
			return nil
		}
		// TODO check if this ClusterIssuer part here is necessary or can be handled in default (baluchicken)
	case *certv1.ClusterIssuer:
		key := runtimeClient.ObjectKeyFromObject(current)
		err = client.Get(context.TODO(), types.NamespacedName{Namespace: metav1.NamespaceAll, Name: key.Name}, current)
		if err != nil && !apierrors.IsNotFound(err) {
			return errorfactory.New(
				errorfactory.APIFailure{},
				err,
				"getting resource failed",
				"kind", desiredType, "name", key.Name,
			)
		}
		if apierrors.IsNotFound(err) {
			if err := patch.DefaultAnnotator.SetLastAppliedAnnotation(desired); err != nil {
				return errors.WrapIf(err, "could not apply last state to annotation")
			}
			if err := client.Create(context.TODO(), desired.(runtimeClient.Object)); err != nil {
				return errorfactory.New(
					errorfactory.APIFailure{},
					err,
					"creating resource failed",
					"kind", desiredType, "name", key.Name,
				)
			}
			log.Info("resource created")
			return nil
		}
	}
	if err == nil {
		if CheckIfObjectUpdated(log, desiredType, current, desired) {
			if err := patch.DefaultAnnotator.SetLastAppliedAnnotation(desired); err != nil {
				return errors.WrapIf(err, "could not apply last state to annotation")
			}

			switch d := desired.(type) {
			default:
				d.(metav1.ObjectMetaAccessor).GetObjectMeta().SetResourceVersion(current.(metav1.ObjectMetaAccessor).GetObjectMeta().GetResourceVersion())
			case *corev1.Service:
				svc := desired.(*corev1.Service)
				svc.ResourceVersion = current.(*corev1.Service).ResourceVersion
				svc.Spec.ClusterIP = current.(*corev1.Service).Spec.ClusterIP
				svc.Spec.HealthCheckNodePort = current.(*corev1.Service).Spec.HealthCheckNodePort
				desired = svc
			}

			// Update the broker status before the ConfigMap. If either write fails, the ConfigMap still differs
			// from the desired one, so the next reconcile tries both again. In the opposite order, a failed status
			// write would be lost, and the broker would not be restarted with its new configuration.
			if configMap, ok := desired.(*corev1.ConfigMap); ok {
				if err := updateBrokerConfigStatus(log, client, current.(*corev1.ConfigMap), configMap, cr); err != nil {
					return err
				}
			}

			if err := client.Update(context.TODO(), desired.(runtimeClient.Object)); err != nil {
				return errorfactory.New(errorfactory.APIFailure{}, err, "updating resource failed", "kind", desiredType)
			}
			log.Info("resource updated")
		}
	}
	return nil
}

// updateBrokerConfigStatus marks the configuration of a broker as out of sync if the desired ConfigMap changes it.
// It does nothing for a ConfigMap that does not belong to a broker.
func updateBrokerConfigStatus(log logr.Logger, client runtimeClient.Client, current, desired *corev1.ConfigMap, cr *v1beta1.KafkaCluster) error {
	id, ok := desired.Labels[v1beta1.BrokerIdLabelKey]
	if !ok {
		return nil
	}

	desiredConfigs, err := properties.NewFromString(desired.Data[kafka.ConfigPropertyName])
	if err != nil {
		return errors.WrapWithDetails(err, "could not parse the desired configuration for broker", v1beta1.BrokerIdLabelKey, id)
	}

	state := SetConfigurationState(v1beta1.ConfigOutOfSync)
	currentConfigs, err := properties.NewFromString(current.Data[kafka.ConfigPropertyName])
	switch {
	case err != nil:
		// Do not return the error: it would block the update that repairs the ConfigMap.
		log.Error(err, "could not parse the current configuration for broker, setting config status to out of sync", v1beta1.BrokerIdLabelKey, id)
	case currentConfigs.Equal(desiredConfigs):
		return nil
	case kafka.ShouldRefreshOnlyPerBrokerConfigs(currentConfigs, desiredConfigs, log):
		// if only per broker configs are changed, do not trigger rolling upgrade by setting ConfigOutOfSync status
		log.V(1).Info("setting per broker config status to out of sync")
		state = SetPerBrokerConfigurationState(v1beta1.PerBrokerConfigOutOfSync)
	}

	if err := UpdateBrokerStatus(client, []string{id}, cr, state, log); err != nil {
		return errors.WrapIfWithDetails(err, "updating status for resource failed", "kind", reflect.TypeOf(desired))
	}
	return nil
}

// CheckIfObjectUpdated checks if the given object is updated using K8sObjectMatcher
func CheckIfObjectUpdated(log logr.Logger, desiredType reflect.Type, current, desired runtime.Object) bool {
	patchResult, err := patch.DefaultPatchMaker.Calculate(current, desired)
	if err != nil {
		log.Error(err, "could not match objects", "kind", desiredType)
		return true
	}
	if !patchResult.IsEmpty() {
		switch desired.(type) {
		case *corev1.ConfigMap, *corev1.Secret:
			log.V(1).Info("resource diffs", "kind", desiredType, "name", desired.(metav1.Object).GetName())
		default:
			log.V(1).Info("resource diffs",
				"patch", string(patchResult.Patch),
				"current", string(patchResult.Current),
				"modified", string(patchResult.Modified),
				"original", string(patchResult.Original))
		}
		return true
	}
	log.V(1).Info("resource is in sync")
	return false
}

func containerRestartRuleMatches(rule corev1.ContainerRestartRule, exitCode int32) bool {
	if rule.ExitCodes == nil {
		return false
	}
	inValues := slices.Contains(rule.ExitCodes.Values, exitCode)
	switch rule.ExitCodes.Operator {
	case corev1.ContainerRestartRuleOnExitCodesOpIn:
		return inValues
	case corev1.ContainerRestartRuleOnExitCodesOpNotIn:
		return !inValues
	default:
		return false
	}
}

func isContainerRestartableForExit(containers []corev1.Container, name string, podRestartPolicy corev1.RestartPolicy, exitCode int32) bool {
	for i := range containers {
		if containers[i].Name == name {
			for _, rule := range containers[i].RestartPolicyRules {
				if containerRestartRuleMatches(rule, exitCode) {
					return rule.Action == corev1.ContainerRestartRuleActionRestart ||
						rule.Action == corev1.ContainerRestartRuleActionRestartAllContainers
				}
			}
			if rp := containers[i].RestartPolicy; rp != nil {
				return *rp == corev1.ContainerRestartPolicyAlways ||
					(*rp == corev1.ContainerRestartPolicyOnFailure && exitCode != 0)
			}
			break
		}
	}
	return podRestartPolicy == corev1.RestartPolicyAlways ||
		(podRestartPolicy == corev1.RestartPolicyOnFailure && exitCode != 0)
}

func isAllContainersRestarting(pod *corev1.Pod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.AllContainersRestarting {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

// IsFailedTermination reports whether a terminated container state indicates failure
// (non-zero exit code or a reason containing "Error").
func IsFailedTermination(terminated *corev1.ContainerStateTerminated) bool {
	return terminated != nil && (terminated.ExitCode != 0 || strings.Contains(terminated.Reason, "Error"))
}

func hasNonRestartableTerminatedContainer(pod *corev1.Pod, match func(corev1.ContainerStatus) bool) bool {
	if isAllContainersRestarting(pod) {
		return false
	}
	for _, containerState := range pod.Status.ContainerStatuses {
		if match(containerState) &&
			containerState.State.Terminated != nil &&
			!isContainerRestartableForExit(pod.Spec.Containers, containerState.Name, pod.Spec.RestartPolicy, containerState.State.Terminated.ExitCode) {
			return true
		}
	}
	return false
}

// IsPodContainsTerminatedContainerByName reports whether pod has a failed non-restartable
// init container or the named regular container has terminated and will not restart.
func IsPodContainsTerminatedContainerByName(pod *corev1.Pod, containerName string) bool {
	return hasFailedNonRestartableInitContainer(pod) ||
		hasNonRestartableTerminatedContainer(pod, func(cs corev1.ContainerStatus) bool {
			return cs.Name == containerName
		})
}

// IsPodContainsTerminatedOtherContainer reports whether any regular container other than
// excludedContainerName has terminated (with any exit code) and will not restart.
func IsPodContainsTerminatedOtherContainer(pod *corev1.Pod, excludedContainerName string) bool {
	return hasNonRestartableTerminatedContainer(pod, func(cs corev1.ContainerStatus) bool {
		return cs.Name != excludedContainerName
	})
}

func hasFailedNonRestartableInitContainer(pod *corev1.Pod) bool {
	if isAllContainersRestarting(pod) {
		return false
	}
	for _, initContainerState := range pod.Status.InitContainerStatuses {
		if IsFailedTermination(initContainerState.State.Terminated) {
			if isContainerRestartableForExit(pod.Spec.InitContainers, initContainerState.Name, pod.Spec.RestartPolicy, initContainerState.State.Terminated.ExitCode) {
				continue
			}
			return true
		}
	}
	return false
}

func IsPodContainsPendingContainer(pod *corev1.Pod) bool {
	for _, containerState := range pod.Status.ContainerStatuses {
		if containerState.State.Waiting != nil {
			return true
		}
	}
	return false
}

func GetDefaultInitContainerResourceRequirements() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			"cpu":    resource.MustParse("100m"),
			"memory": resource.MustParse("100Mi"),
		},
		Requests: corev1.ResourceList{
			"cpu":    resource.MustParse("100m"),
			"memory": resource.MustParse("100Mi"),
		},
	}
}
