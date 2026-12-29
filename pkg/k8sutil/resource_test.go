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
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/banzaicloud/k8s-objectmatcher/patch"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/util/kafka"
)

func TestGenerateBrokerStatePreservesVolumeStatesOnGracefulActionUpdate(t *testing.T) {
	t.Parallel()
	cluster := &v1beta1.KafkaCluster{
		Status: v1beta1.KafkaClusterStatus{
			BrokersState: map[string]v1beta1.BrokerState{
				"0": {
					GracefulActionState: v1beta1.GracefulActionState{
						CruiseControlState: v1beta1.GracefulUpscaleRequired,
						VolumeStates: map[string]v1beta1.VolumeState{
							"/kafka-logs-1": {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRequired},
						},
					},
				},
			},
		},
	}

	generateBrokerState([]string{"0"}, cluster, SetGracefulActionState(v1beta1.GracefulActionState{
		CruiseControlState: v1beta1.GracefulUpscaleSucceeded,
	}))

	state := cluster.Status.BrokersState["0"].GracefulActionState
	require.Equal(t, v1beta1.GracefulUpscaleSucceeded, state.CruiseControlState)
	require.Contains(t, state.VolumeStates, "/kafka-logs-1")
	require.Equal(t, v1beta1.GracefulDiskRemovalRequired, state.VolumeStates["/kafka-logs-1"].CruiseControlVolumeState)

	// Entering downscale must keep pending VolumeStates so a leaving broker's draining disk
	// stays mounted and in log.dirs if its Pod is replaced during downscale.
	generateBrokerState([]string{"0"}, cluster, SetGracefulActionState(v1beta1.GracefulActionState{
		CruiseControlState: v1beta1.GracefulDownscaleRequired,
	}))
	state = cluster.Status.BrokersState["0"].GracefulActionState
	require.Equal(t, v1beta1.GracefulDownscaleRequired, state.CruiseControlState)
	require.Contains(t, state.VolumeStates, "/kafka-logs-1")
	require.Equal(t, v1beta1.GracefulDiskRemovalRequired, state.VolumeStates["/kafka-logs-1"].CruiseControlVolumeState)
}

func TestUpdateBrokerStatusConflictRetryPreservesNewerVolumeStates(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, v1beta1.AddToScheme(scheme))

	serverCluster := &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "kafka"},
		Status: v1beta1.KafkaClusterStatus{
			BrokersState: map[string]v1beta1.BrokerState{
				"0": {
					GracefulActionState: v1beta1.GracefulActionState{
						CruiseControlState: v1beta1.GracefulUpscaleRequired,
						VolumeStates: map[string]v1beta1.VolumeState{
							"/kafka-logs-1": {
								CruiseControlVolumeState: v1beta1.GracefulDiskRemovalSucceeded,
								CruiseControlOperationReference: &corev1.LocalObjectReference{
									Name: "cc-op-newer",
								},
							},
						},
					},
				},
			},
		},
	}

	// Simulate a stale in-memory snapshot from before Cruise Control updated the disk task.
	staleCluster := serverCluster.DeepCopy()
	staleCluster.Status.BrokersState["0"] = v1beta1.BrokerState{
		GracefulActionState: v1beta1.GracefulActionState{
			CruiseControlState: v1beta1.GracefulUpscaleRequired,
			VolumeStates: map[string]v1beta1.VolumeState{
				"/kafka-logs-1": {
					CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRunning,
				},
			},
		},
	}

	var statusUpdateAttempts int
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(serverCluster).
		WithObjects(serverCluster).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				statusUpdateAttempts++
				if statusUpdateAttempts == 1 {
					return apierrors.NewConflict(schema.GroupResource{Group: "kafka.banzaicloud.io", Resource: "kafkaclusters"}, obj.GetName(), nil)
				}
				return cl.Status().Update(ctx, obj, opts...)
			},
		}).Build()

	err := UpdateBrokerStatus(c, []string{"0"}, staleCluster, SetGracefulActionState(v1beta1.GracefulActionState{
		CruiseControlState: v1beta1.GracefulUpscaleSucceeded,
	}), logr.Discard())
	require.NoError(t, err)
	require.Equal(t, 2, statusUpdateAttempts)

	stored := &v1beta1.KafkaCluster{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(serverCluster), stored))
	got := stored.Status.BrokersState["0"].GracefulActionState
	require.Equal(t, v1beta1.GracefulUpscaleSucceeded, got.CruiseControlState)
	require.Equal(t, v1beta1.GracefulDiskRemovalSucceeded, got.VolumeStates["/kafka-logs-1"].CruiseControlVolumeState)
	require.NotNil(t, got.VolumeStates["/kafka-logs-1"].CruiseControlOperationReference)
	require.Equal(t, "cc-op-newer", got.VolumeStates["/kafka-logs-1"].CruiseControlOperationReference.Name)
}

func TestIsPodContainsTerminatedContainerByNameAndTerminatedOtherContainer(t *testing.T) {
	t.Parallel()

	always := corev1.ContainerRestartPolicyAlways
	onFailure := corev1.ContainerRestartPolicyOnFailure
	never := corev1.ContainerRestartPolicyNever

	cases := []struct {
		name                string
		pod                 *corev1.Pod
		wantKafkaTerm       bool
		wantTerminatedOther bool
	}{
		{
			name: "running pod with completed init container",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					InitContainerStatuses: []corev1.ContainerStatus{{
						Name:  "init",
						State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"}},
					}},
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:  "kafka",
						State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
					}},
				},
			},
			wantKafkaTerm:       false,
			wantTerminatedOther: false,
		},
		{
			name: "restartable init sidecar terminated while kafka is running",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					InitContainers: []corev1.Container{{
						Name:          "istio-proxy",
						RestartPolicy: &always,
					}},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					InitContainerStatuses: []corev1.ContainerStatus{{
						Name:  "istio-proxy",
						State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled"}},
					}},
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:  "kafka",
						State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
					}},
				},
			},
			wantKafkaTerm:       false,
			wantTerminatedOther: false,
		},
		{
			name: "restartable app sidecar terminated with OnFailure while kafka is running",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers: []corev1.Container{
						{Name: "kafka"},
						{Name: "exporter", RestartPolicy: &onFailure},
					},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "kafka", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
						{Name: "exporter", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}}},
					},
				},
			},
			wantKafkaTerm:       false,
			wantTerminatedOther: false,
		},
		{
			name: "init container OOMKilled",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					InitContainerStatuses: []corev1.ContainerStatus{{
						Name:  "init",
						State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled"}},
					}},
				},
			},
			wantKafkaTerm:       true,
			wantTerminatedOther: false,
		},
		{
			name: "init container error with zero exit code",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					InitContainerStatuses: []corev1.ContainerStatus{{
						Name:  "init",
						State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "StartError"}},
					}},
				},
			},
			wantKafkaTerm:       true,
			wantTerminatedOther: false,
		},
		{
			name: "init container with matching restartPolicyRule In Restart is retried by kubelet",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					InitContainers: []corev1.Container{{
						Name:          "init",
						RestartPolicy: &never,
						RestartPolicyRules: []corev1.ContainerRestartRule{{
							Action: corev1.ContainerRestartRuleActionRestart,
							ExitCodes: &corev1.ContainerRestartRuleOnExitCodes{
								Operator: corev1.ContainerRestartRuleOnExitCodesOpIn,
								Values:   []int32{42},
							},
						}},
					}},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
					InitContainerStatuses: []corev1.ContainerStatus{{
						Name:  "init",
						State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 42, Reason: "Error"}},
					}},
				},
			},
			wantKafkaTerm:       false,
			wantTerminatedOther: false,
		},
		{
			name: "init container with non-matching restartPolicyRule falls back to Never",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					InitContainers: []corev1.Container{{
						Name:          "init",
						RestartPolicy: &never,
						RestartPolicyRules: []corev1.ContainerRestartRule{{
							Action: corev1.ContainerRestartRuleActionRestart,
							ExitCodes: &corev1.ContainerRestartRuleOnExitCodes{
								Operator: corev1.ContainerRestartRuleOnExitCodesOpIn,
								Values:   []int32{42},
							},
						}},
					}},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodFailed,
					InitContainerStatuses: []corev1.ContainerStatus{{
						Name:  "init",
						State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}},
					}},
				},
			},
			wantKafkaTerm:       true,
			wantTerminatedOther: false,
		},
		{
			name: "init container with matching restartPolicyRule NotIn RestartAllContainers is retried by kubelet",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					InitContainers: []corev1.Container{{
						Name:          "init",
						RestartPolicy: &never,
						RestartPolicyRules: []corev1.ContainerRestartRule{{
							Action: corev1.ContainerRestartRuleActionRestartAllContainers,
							ExitCodes: &corev1.ContainerRestartRuleOnExitCodes{
								Operator: corev1.ContainerRestartRuleOnExitCodesOpNotIn,
								Values:   []int32{0},
							},
						}},
					}},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
					InitContainerStatuses: []corev1.ContainerStatus{{
						Name:  "init",
						State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 7, Reason: "Error"}},
					}},
				},
			},
			wantKafkaTerm:       false,
			wantTerminatedOther: false,
		},
		{
			name: "init container with excluded restartPolicyRule NotIn exit code falls back to Never",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					InitContainers: []corev1.Container{{
						Name:          "init",
						RestartPolicy: &never,
						RestartPolicyRules: []corev1.ContainerRestartRule{{
							Action: corev1.ContainerRestartRuleActionRestart,
							ExitCodes: &corev1.ContainerRestartRuleOnExitCodes{
								Operator: corev1.ContainerRestartRuleOnExitCodesOpNotIn,
								Values:   []int32{42},
							},
						}},
					}},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodFailed,
					InitContainerStatuses: []corev1.ContainerStatus{{
						Name:  "init",
						State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 42, Reason: "Error"}},
					}},
				},
			},
			wantKafkaTerm:       true,
			wantTerminatedOther: false,
		},
		{
			name: "helper exited 0 while kafka runs",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers:    []corev1.Container{{Name: "kafka"}, {Name: "helper"}},
				},
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "kafka", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
						{Name: "helper", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"}}},
					},
				},
			},
			wantKafkaTerm:       false,
			wantTerminatedOther: true,
		},
		{
			name: "helper exited 1 while kafka runs",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers:    []corev1.Container{{Name: "kafka"}, {Name: "helper"}},
				},
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "kafka", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
						{Name: "helper", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}}},
					},
				},
			},
			wantKafkaTerm:       false,
			wantTerminatedOther: true,
		},
		{
			name: "restartable helper exited 1 while kafka runs",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers: []corev1.Container{
						{Name: "kafka"},
						{Name: "helper", RestartPolicy: &always},
					},
				},
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "kafka", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
						{Name: "helper", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}}},
					},
				},
			},
			wantKafkaTerm:       false,
			wantTerminatedOther: false,
		},
		{
			name: "kafka exited 0 with RestartPolicy Never",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers:    []corev1.Container{{Name: "kafka"}},
				},
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "kafka", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"}}},
					},
				},
			},
			wantKafkaTerm:       true,
			wantTerminatedOther: false,
		},
		{
			name: "failed non-restartable init container",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					RestartPolicy:  corev1.RestartPolicyNever,
					InitContainers: []corev1.Container{{Name: "init"}},
					Containers:     []corev1.Container{{Name: "kafka"}},
				},
				Status: corev1.PodStatus{
					InitContainerStatuses: []corev1.ContainerStatus{
						{Name: "init", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}}},
					},
				},
			},
			wantKafkaTerm:       true,
			wantTerminatedOther: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.wantKafkaTerm, IsPodContainsTerminatedContainerByName(tc.pod, "kafka"))
			require.Equal(t, tc.wantTerminatedOther, IsPodContainsTerminatedOtherContainer(tc.pod, "kafka"))
		})
	}
}

func TestIsPodContainsTerminatedRespectsAllContainersRestarting(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name                string
		pod                 *corev1.Pod
		wantKafkaTerm       bool
		wantTerminatedOther bool
	}{
		{
			name: "AllContainersRestarting True suppresses terminated kafka, helper, and failed init containers",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					RestartPolicy:  corev1.RestartPolicyNever,
					InitContainers: []corev1.Container{{Name: "init"}},
					Containers:     []corev1.Container{{Name: "kafka"}, {Name: "helper"}},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{{
						Type:   corev1.AllContainersRestarting,
						Status: corev1.ConditionTrue,
					}},
					InitContainerStatuses: []corev1.ContainerStatus{
						{Name: "init", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}}},
					},
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "kafka", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}}},
						{Name: "helper", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"}}},
					},
				},
			},
			wantKafkaTerm:       false,
			wantTerminatedOther: false,
		},
		{
			name: "AllContainersRestarting False does not suppress terminated containers",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers:    []corev1.Container{{Name: "kafka"}, {Name: "helper"}},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{{
						Type:   corev1.AllContainersRestarting,
						Status: corev1.ConditionFalse,
					}},
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "kafka", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}}},
						{Name: "helper", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}}},
					},
				},
			},
			wantKafkaTerm:       true,
			wantTerminatedOther: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.wantKafkaTerm, IsPodContainsTerminatedContainerByName(tc.pod, "kafka"))
			require.Equal(t, tc.wantTerminatedOther, IsPodContainsTerminatedOtherContainer(tc.pod, "kafka"))
		})
	}
}

func TestIsPodContainsTerminatedOtherContainerHelperExitPolicies(t *testing.T) {
	t.Parallel()

	always := corev1.ContainerRestartPolicyAlways
	onFailure := corev1.ContainerRestartPolicyOnFailure

	cases := []struct {
		name                string
		helperRestartPolicy *corev1.ContainerRestartPolicy
		wantTerminatedOther bool
	}{
		{
			name:                "restartable helper with Always exited 0 while kafka runs",
			helperRestartPolicy: &always,
			wantTerminatedOther: false,
		},
		{
			name:                "restartable helper with OnFailure exited 0 will not restart",
			helperRestartPolicy: &onFailure,
			wantTerminatedOther: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pod := &corev1.Pod{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers: []corev1.Container{
						{Name: "kafka"},
						{Name: "helper", RestartPolicy: tc.helperRestartPolicy},
					},
				},
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "kafka", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
						{Name: "helper", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"}}},
					},
				},
			}
			require.False(t, IsPodContainsTerminatedContainerByName(pod, "kafka"))
			require.Equal(t, tc.wantTerminatedOther, IsPodContainsTerminatedOtherContainer(pod, "kafka"))
		})
	}
}

func TestCheckIfObjectUpdatedDebugLogRedactsConfigMapAndSecret(t *testing.T) {
	t.Parallel()

	captureJSONLog := func() (logr.Logger, *[]string) {
		var lines []string
		logger := funcr.NewJSON(func(obj string) {
			lines = append(lines, obj)
		}, funcr.Options{Verbosity: 1})
		return logger, &lines
	}

	assertOnlyKindAndName := func(t *testing.T, lines []string, expectedName, expectedKind string) {
		t.Helper()
		require.Len(t, lines, 1)
		var fields map[string]any
		require.NoError(t, json.Unmarshal([]byte(lines[0]), &fields))
		require.Equal(t, map[string]any{
			"logger": "",
			"level":  float64(1),
			"msg":    "resource diffs",
			"kind":   expectedKind,
			"name":   expectedName,
		}, fields, "log line must contain only kind and name")
	}

	t.Run("ConfigMap logs only kind and name", func(t *testing.T) {
		t.Parallel()
		log, lines := captureJSONLog()
		current := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "broker-cm-0", Namespace: "kafka"},
			Data:       map[string]string{"broker-config": "ssl.keystore.password=super-secret-old"},
		}
		desired := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "broker-cm-0", Namespace: "kafka"},
			Data:       map[string]string{"broker-config": "ssl.keystore.password=super-secret-new"},
		}
		require.True(t, CheckIfObjectUpdated(log, reflect.TypeOf(desired), current, desired))
		assertOnlyKindAndName(t, *lines, "broker-cm-0", "*v1.ConfigMap")
		require.NotContains(t, (*lines)[0], "super-secret-old")
		require.NotContains(t, (*lines)[0], "super-secret-new")
	})

	t.Run("Secret logs only kind and name", func(t *testing.T) {
		t.Parallel()
		log, lines := captureJSONLog()
		oldVal := []byte("private-key-old")
		newVal := []byte("private-key-new")
		current := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "broker-tls-0", Namespace: "kafka"},
			Data:       map[string][]byte{"tls.key": oldVal},
		}
		desired := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "broker-tls-0", Namespace: "kafka"},
			Data:       map[string][]byte{"tls.key": newVal},
		}
		require.True(t, CheckIfObjectUpdated(log, reflect.TypeOf(desired), current, desired))
		assertOnlyKindAndName(t, *lines, "broker-tls-0", "*v1.Secret")
		require.NotContains(t, (*lines)[0], string(oldVal))
		require.NotContains(t, (*lines)[0], string(newVal))
		require.NotContains(t, (*lines)[0], base64.StdEncoding.EncodeToString(oldVal))
		require.NotContains(t, (*lines)[0], base64.StdEncoding.EncodeToString(newVal))
	})

	t.Run("other kinds still log diff patch", func(t *testing.T) {
		t.Parallel()
		log, lines := captureJSONLog()
		current := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "broker-svc-0", Namespace: "kafka"},
			Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "tcp-internal", Port: 29092}}},
		}
		desired := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "broker-svc-0", Namespace: "kafka"},
			Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "tcp-internal", Port: 29093}}},
		}
		require.True(t, CheckIfObjectUpdated(log, reflect.TypeOf(desired), current, desired))
		require.Len(t, *lines, 1)
		require.Contains(t, (*lines)[0], `"patch"`)
		require.Contains(t, (*lines)[0], "29093")
	})
}

// An object that only the API server or another controller completed must not count as changed: for a broker pod it would
// be a restart.
func TestObjectUpdatedOnlyByOurOwnChanges(t *testing.T) {
	t.Parallel()
	newPod := func() *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "kafka-0", Namespace: "kafka", Labels: map[string]string{"app": "kafka", "team": "a"}},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: "kafka", Image: "kafka:1",
					Ports:          []corev1.ContainerPort{{Name: "internal", ContainerPort: 29092}},
					ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(29092)}}},
				}},
				Volumes: []corev1.Volume{{Name: "config"}},
			},
		}
	}
	for _, tc := range []struct {
		name    string
		server  func(*corev1.Pod) // what others change in the pod after its creation
		desired func(*corev1.Pod) // what the operator wants now
		want    bool
	}{
		{name: "nothing changed"},
		{name: "defaults of the API server", server: func(pod *corev1.Pod) {
			pod.UID, pod.ResourceVersion, pod.CreationTimestamp = "uid", "7", metav1.Now()
			pod.Spec.NodeName, pod.Spec.RestartPolicy = "node", corev1.RestartPolicyAlways
			pod.Spec.TerminationGracePeriodSeconds = new(int64(30))
			pod.Spec.Containers[0].Ports[0].Protocol = corev1.ProtocolTCP
			pod.Spec.Containers[0].ReadinessProbe.PeriodSeconds = 10
			pod.Status.Phase = corev1.PodRunning
		}},
		{name: "a sidecar, a volume and a label of another controller", server: func(pod *corev1.Pod) {
			pod.Labels["injected"] = "true"
			pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: "sidecar"})
			pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: "token"})
		}},
		{name: "empty values in the desired pod", desired: func(pod *corev1.Pod) {
			pod.Annotations, pod.Spec.NodeSelector = map[string]string{}, map[string]string{}
			pod.Spec.Tolerations = []corev1.Toleration{}
		}},
		{name: "a new image", desired: func(pod *corev1.Pod) { pod.Spec.Containers[0].Image = "kafka:2" }, want: true},
		{name: "another probe port", desired: func(pod *corev1.Pod) {
			pod.Spec.Containers[0].ReadinessProbe.TCPSocket.Port = intstr.FromInt32(29093)
		}, want: true},
		{name: "a named probe port", desired: func(pod *corev1.Pod) {
			pod.Spec.Containers[0].ReadinessProbe.TCPSocket.Port = intstr.FromString("internal")
		}, want: true},
		{name: "a label that the operator set before and no longer wants", desired: func(pod *corev1.Pod) { delete(pod.Labels, "team") }, want: true},
		{name: "a value that somebody changed back", server: func(pod *corev1.Pod) { pod.Labels["team"] = "b" }, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			current, desired := newPod(), newPod()
			require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(current))
			if tc.server != nil {
				tc.server(current)
			}
			if tc.desired != nil {
				tc.desired(desired)
			}
			require.Equal(t, tc.want, CheckIfObjectUpdated(logr.Discard(), reflect.TypeOf(desired), current, desired))
		})
	}
}

func newBrokerConfigMap(config string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kafka-config-1",
			Namespace: "kafka",
			Labels:    map[string]string{v1beta1.BrokerIdLabelKey: "1"},
		},
		Data: map[string]string{kafka.ConfigPropertyName: config},
	}
}

// A broker must end up ConfigOutOfSync even if one of the two writes (broker status, ConfigMap) fails once.
// Otherwise the broker keeps running with the old configuration and is never restarted.
func TestReconcileBrokerConfigMapMarksConfigOutOfSyncAfterFailedWrite(t *testing.T) {
	t.Parallel()

	errWrite := errors.New("api server unavailable")
	testCases := []struct {
		name            string
		currentConfig   string
		failStatusWrite bool
		failConfigWrite bool
	}{
		{name: "status write fails once", currentConfig: "log.dirs=/a\n", failStatusWrite: true},
		{name: "configmap write fails once", currentConfig: "log.dirs=/a\n", failConfigWrite: true},
		{name: "current configuration cannot be parsed", currentConfig: "=invalid\n"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()

			scheme := runtime.NewScheme()
			require.NoError(t, v1beta1.AddToScheme(scheme))
			require.NoError(t, corev1.AddToScheme(scheme))

			cluster := &v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka"},
				Status: v1beta1.KafkaClusterStatus{
					BrokersState: map[string]v1beta1.BrokerState{"1": {ConfigurationState: v1beta1.ConfigInSync}},
				},
			}

			failStatusWrite, failConfigWrite := tc.failStatusWrite, tc.failConfigWrite
			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(cluster).
				WithStatusSubresource(cluster).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						if failStatusWrite {
							failStatusWrite = false
							return errWrite
						}
						return c.SubResource(subResource).Update(ctx, obj, opts...)
					},
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						if _, ok := obj.(*corev1.ConfigMap); ok && failConfigWrite {
							failConfigWrite = false
							return errWrite
						}
						return c.Update(ctx, obj, opts...)
					},
				}).
				Build()

			reconcile := func(config string) error {
				// Every reconcile reads the cluster again, like the controller does.
				fresh := &v1beta1.KafkaCluster{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), fresh))
				return Reconcile(logr.Discard(), c, newBrokerConfigMap(config), fresh)
			}

			const desiredConfig = "log.dirs=/b\n"
			require.NoError(t, reconcile(tc.currentConfig))
			if tc.failStatusWrite || tc.failConfigWrite {
				require.ErrorIs(t, reconcile(desiredConfig), errWrite)
			}
			require.NoError(t, reconcile(desiredConfig))

			got := &v1beta1.KafkaCluster{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), got))
			require.Equal(t, v1beta1.ConfigOutOfSync, got.Status.BrokersState["1"].ConfigurationState)

			configMap := &corev1.ConfigMap{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(newBrokerConfigMap("")), configMap))
			require.Equal(t, desiredConfig, configMap.Data[kafka.ConfigPropertyName])
		})
	}
}
