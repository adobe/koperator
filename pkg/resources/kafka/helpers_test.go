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

package kafka

import (
	"context"
	"fmt"
	"testing"

	"emperror.dev/errors"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/banzaicloud/k8s-objectmatcher/patch"

	"github.com/banzaicloud/koperator/api/v1beta1"
	controllerMocks "github.com/banzaicloud/koperator/internal/testutil/scalemocks"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	"github.com/banzaicloud/koperator/pkg/scale"
)

// newTestClient returns a fake API server with the cluster and the objects. It reads the cluster back, so that the test
// can update it. The test fails if one of these objects is deleted without a requireGone for it.
func newTestClient(t *testing.T, cluster *v1beta1.KafkaCluster, objects ...client.Object) client.WithWatch {
	t.Helper()
	return newInterceptedTestClient(t, interceptor.Funcs{}, cluster, objects...)
}

func newInterceptedTestClient(t *testing.T, funcs interceptor.Funcs, cluster *v1beta1.KafkaCluster, objects ...client.Object) client.WithWatch {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithStatusSubresource(cluster).
		WithObjects(cluster).WithObjects(objects...).Build()
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	guarded := &guardedClient{WithWatch: interceptor.NewClient(c, funcs), expectedGone: map[string]bool{}}
	t.Cleanup(func() {
		for _, object := range objects {
			// The context of the test is already cancelled here.
			err := c.Get(context.Background(), client.ObjectKeyFromObject(object), object.DeepCopyObject().(client.Object))
			if name := typeAndName(object); apierrors.IsNotFound(err) && !guarded.expectedGone[name] {
				t.Errorf("%s was deleted: if this is right, say so with requireGone", name)
			}
		}
	})
	return guarded
}

// guardedClient knows which objects the test expects to be gone.
type guardedClient struct {
	client.WithWatch
	expectedGone map[string]bool
}

func typeAndName(object client.Object) string {
	return fmt.Sprintf("%T %s", object, client.ObjectKeyFromObject(object))
}

// newTestPod returns a pod of a broker of the cluster.
func newTestPod(cluster *v1beta1.KafkaCluster, brokerID, name string, status corev1.PodStatus) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: cluster.Namespace,
			UID:       types.UID("uid-" + name),
			Labels:    brokerTestLabels(cluster.Name, brokerID),
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: "kafka:3.9.0"}}},
		Status: status,
	}
	setClusterControllerOwnerRef(pod, cluster)
	return pod
}

func setLastApplied(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(pod))
}

// makePodCurrent changes the pod to what the operator wants for the broker, so that it needs no restart.
func makePodCurrent(t *testing.T, r *Reconciler, c client.Client, pod *corev1.Pod, broker v1beta1.Broker) {
	t.Helper()
	cluster := r.KafkaCluster
	brokerConfig, err := broker.GetBrokerConfig(cluster.Spec)
	require.NoError(t, err)
	desired, err := r.desiredPodForBroker(t.Context(), broker, brokerConfig, nil, -1, cluster.Spec.HeadlessServiceEnabled, false, logr.Discard())
	require.NoError(t, err)
	setLastApplied(t, desired)
	pod.Spec, pod.Labels, pod.Annotations = desired.Spec, desired.Labels, desired.Annotations
	require.NoError(t, c.Update(t.Context(), pod))
}

// reload returns the cluster as the API server has it now.
func reload(t *testing.T, c client.Reader, cluster *v1beta1.KafkaCluster) *v1beta1.KafkaCluster {
	t.Helper()
	latest := &v1beta1.KafkaCluster{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), latest))
	return latest
}

// failFirst returns an error for the first call, and nil after it.
func failFirst(what string) func() error {
	failed := false
	return func() error {
		if failed {
			return nil
		}
		failed = true
		return errors.New("transient error: " + what)
	}
}

// failFirstStatusUpdate lets the first write of a status fail.
func failFirstStatusUpdate() interceptor.Funcs {
	fail := failFirst("update status")
	return interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if err := fail(); err != nil {
				return err
			}
			return c.SubResource(subResource).Update(ctx, obj, opts...)
		},
	}
}

func pvcVolume(index, claimName string) corev1.Volume {
	return corev1.Volume{Name: kafkaDataVolumeMount + index, VolumeSource: corev1.VolumeSource{
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claimName},
	}}
}

func requireExists(t *testing.T, c client.Reader, object client.Object, msgAndArgs ...any) {
	t.Helper()
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(object), object.DeepCopyObject().(client.Object)), msgAndArgs...)
}

func requireGone(t *testing.T, c client.Reader, object client.Object, msgAndArgs ...any) {
	t.Helper()
	err := c.Get(t.Context(), client.ObjectKeyFromObject(object), object.DeepCopyObject().(client.Object))
	require.True(t, apierrors.IsNotFound(err), msgAndArgs...)
	if guarded, ok := c.(*guardedClient); ok {
		guarded.expectedGone[typeAndName(object)] = true
	}
}

// newTestKafkaProvider returns a provider of a mocked Kafka with the brokers of the cluster.
func newTestKafkaProvider(t *testing.T, c client.Client, cluster *v1beta1.KafkaCluster) *kafkaclient.MockedProvider {
	t.Helper()
	kafkaClient, closeClient, err := kafkaclient.NewMockFromCluster(t.Context(), c, cluster)
	require.NoError(t, err)
	provider := &kafkaclient.MockedProvider{}
	provider.On("NewFromCluster", mock.Anything, mock.Anything).Return(kafkaClient, closeClient, nil)
	return provider
}

// cruiseControlWithBrokers returns a factory for a Cruise Control that knows these brokers.
func cruiseControlWithBrokers(t *testing.T, brokerIDs ...string) func(context.Context, *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
	scaler := controllerMocks.NewMockCruiseControlScaler(gomock.NewController(t))
	scaler.EXPECT().BrokersWithState(gomock.Any(), gomock.Any()).Return(brokerIDs, nil).AnyTimes()
	return controllerMocks.NewMockScaleFactory(scaler)
}

func unreachableCruiseControl(context.Context, *v1beta1.KafkaCluster) (scale.CruiseControlScaler, error) {
	return nil, errors.New("cruise control unreachable")
}
