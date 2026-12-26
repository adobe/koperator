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

package resources_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/k8sutil"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	"github.com/banzaicloud/koperator/pkg/resources/cruisecontrol"
	"github.com/banzaicloud/koperator/pkg/resources/kafka"
)

// outputDir is where TestGeneratedObjects writes the objects, for scripts/compare-generated.sh.
const outputDir = "GENERATED_OBJECTS_DIR"

// TestGeneratedObjects runs the Kafka and Cruise Control reconcilers over each sample cluster, twice: the second pass
// runs over unchanged objects, so it must not delete a pod. Nothing is stored to compare the objects with. To see what a
// change does to them, run `make compare-generated BASE=<commit or tag>`.
func TestGeneratedObjects(t *testing.T) {
	inputs, err := filepath.Glob("testdata/sample-clusters/*.yaml")
	require.NoError(t, err)
	require.NotEmpty(t, inputs)

	for _, input := range inputs {
		name := strings.TrimSuffix(filepath.Base(input), ".yaml")
		t.Run(name, func(t *testing.T) {
			files := generate(t, input)
			dir := os.Getenv(outputDir)
			if dir == "" {
				return
			}
			dir = filepath.Join(dir, name)
			require.NoError(t, os.MkdirAll(dir, 0o750))
			for file, content := range files {
				require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600))
			}
		})
	}
}

// generate returns the result of the passes and each object, by the name of the file to write it to.
func generate(t *testing.T, input string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(input)
	require.NoError(t, err)
	cluster := &v1beta1.KafkaCluster{}
	require.NoError(t, yaml.UnmarshalStrict(raw, cluster))
	// The samples set no image, so that a new default shows up. The brokers already run it: the operator does not ask them
	// for their version.
	for id, state := range cluster.Status.BrokersState {
		state.Image = cluster.Spec.GetClusterImage()
		cluster.Status.BrokersState[id] = state
	}

	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme, policyv1.AddToScheme,
		v1alpha1.AddToScheme, v1beta1.AddToScheme} {
		require.NoError(t, add(scheme))
	}

	var podWrites []string
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(cluster).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				// Names with random suffixes would differ between runs.
				if obj.GetName() == "" {
					obj.SetName(obj.GetGenerateName() + strings.ReplaceAll(strings.Trim(obj.GetAnnotations()["mountPath"], "/"), "/", "-"))
				}
				if pvc, ok := obj.(*corev1.PersistentVolumeClaim); ok {
					pvc.Status.Phase = corev1.ClaimBound
				}
				if pod, ok := obj.(*corev1.Pod); ok {
					pod.Status.Phase = corev1.PodRunning
					pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
				}
				return c.Create(ctx, obj, opts...)
			},
			// The second pass runs over unchanged objects, so it must not replace a pod.
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if pod, ok := obj.(*corev1.Pod); ok {
					podWrites = append(podWrites, "delete "+pod.Name)
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()

	ctx := context.Background()
	var out strings.Builder
	// A running cluster already has the backups of its broker configs in its status. Write them before the passes: the
	// write clears the TypeMeta of the object, which the owner references need, and each pass sets it again.
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.NoError(t, k8sutil.UpdateBrokerConfigurationBackup(c, cluster))
	// The first pass creates the objects, the second one compares them.
	for pass := 1; pass <= 2; pass++ {
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		cluster.SetGroupVersionKind(v1beta1.GroupVersion.WithKind("KafkaCluster"))
		err := kafka.New(c, c, cluster, kafkaclient.NewMockProvider()).Reconcile(logr.Discard())
		fmt.Fprintf(&out, "# pass %d kafka: %v\n", pass, err)
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		cluster.SetGroupVersionKind(v1beta1.GroupVersion.WithKind("KafkaCluster"))
		err = cruisecontrol.New(c, cluster, kafkaclient.NewMockProvider()).Reconcile(logr.Discard())
		fmt.Fprintf(&out, "# pass %d cruisecontrol: %v\n", pass, err)
	}
	require.Empty(t, podWrites)

	lists := []client.ObjectList{
		&corev1.ConfigMapList{}, &corev1.PodList{}, &corev1.ServiceList{}, &corev1.PersistentVolumeClaimList{},
		&appsv1.DeploymentList{}, &policyv1.PodDisruptionBudgetList{}, &v1alpha1.KafkaTopicList{}, &v1beta1.KafkaClusterList{},
	}
	files := map[string]string{"passes.txt": out.String()}
	for _, list := range lists {
		require.NoError(t, c.List(ctx, list))
		require.NoError(t, eachItem(list, func(o client.Object) {
			o.SetResourceVersion("")
			// The annotation is an encoded copy of the object itself.
			annotations := o.GetAnnotations()
			delete(annotations, "banzaicloud.com/last-applied")
			o.SetAnnotations(annotations)
			encoded, err := yaml.Marshal(o)
			require.NoError(t, err)
			kind := fmt.Sprintf("%T", o)
			files[kind[strings.LastIndex(kind, ".")+1:]+"_"+o.GetName()+".yaml"] = string(encoded)
		}))
	}
	return files
}

func eachItem(list client.ObjectList, f func(client.Object)) error {
	return meta.EachListItem(list, func(o runtime.Object) error {
		f(o.(client.Object))
		return nil
	})
}
