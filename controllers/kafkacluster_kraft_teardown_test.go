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

package controllers

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"emperror.dev/errors"
	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	apiutil "github.com/banzaicloud/koperator/api/util"
	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	pkicommon "github.com/banzaicloud/koperator/pkg/util/pki"
)

func deletingSplitCluster() *v1beta1.KafkaCluster {
	now := metav1.Now()
	return &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: "kafka", Namespace: "test", UID: "cluster-uid", ResourceVersion: "1",
			DeletionTimestamp: &now, Finalizers: []string{clusterFinalizer, clusterTopicsFinalizer, clusterUsersFinalizer},
		},
		Spec: v1beta1.KafkaClusterSpec{KRaftMode: true},
	}
}

func teardownPod(cluster *v1beta1.KafkaCluster, name, role string) *corev1.Pod {
	controller := true
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: cluster.Namespace, UID: types.UID(name), ResourceVersion: "1",
			Finalizers: []string{"test.example/hold"},
			Labels:     apiutil.MergeLabels(apiutil.LabelsForKafka(cluster.Name), map[string]string{v1beta1.ProcessRolesKey: role}),
			OwnerReferences: []metav1.OwnerReference{{
				Kind: "KafkaCluster", APIVersion: v1beta1.GroupVersion.String(), Name: cluster.Name, UID: cluster.UID, Controller: &controller,
			}},
		},
	}
}

func teardownClient(t *testing.T, cluster *v1beta1.KafkaCluster, intercept interceptor.Funcs, objects ...client.Object) client.WithWatch {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, k8sscheme.AddToScheme(scheme))
	require.NoError(t, certv1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, v1beta1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&v1beta1.KafkaCluster{}, &v1alpha1.CruiseControlOperation{}, &v1alpha1.KafkaTopic{}).
		WithObjects(append(objects, cluster)...).WithInterceptorFuncs(intercept).Build()
}

type teardownKafkaClient struct {
	kafkaclient.KafkaClient
	getTopic             func(string) (*kafkaclient.TopicDetail, error)
	createTopic          func(*kafkaclient.CreateTopicOptions) error
	ensurePartitionCount func(string, int32) (bool, error)
	ensureTopicConfig    func(string, map[string]*string) error
	deleteTopic          func(string, bool) error
}

func (c *teardownKafkaClient) GetTopic(_ context.Context, name string) (*kafkaclient.TopicDetail, error) {
	return c.getTopic(name)
}

func (c *teardownKafkaClient) CreateTopic(opts *kafkaclient.CreateTopicOptions) error {
	return c.createTopic(opts)
}

func (c *teardownKafkaClient) EnsurePartitionCount(name string, count int32) (bool, error) {
	return c.ensurePartitionCount(name, count)
}

func (c *teardownKafkaClient) EnsureTopicConfig(name string, config map[string]*string) error {
	return c.ensureTopicConfig(name, config)
}

func (c *teardownKafkaClient) DeleteTopic(name string, wait bool) error {
	return c.deleteTopic(name, wait)
}

func teardownCacheWithLiveCluster(kube client.WithWatch) client.WithWatch {
	return interceptor.NewClient(kube, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if parent, ok := obj.(*v1beta1.KafkaCluster); ok {
				parent.DeletionTimestamp = nil
			}
			return nil
		},
	})
}

func ptrTime(at time.Time) *metav1.Time {
	ts := metav1.NewTime(at)
	return &ts
}

func TestKafkaClusterBrokerFirstTeardownOrder(t *testing.T) {
	ctx := t.Context()
	cluster := deletingSplitCluster()
	cluster.Spec.ListenersConfig.SSLSecrets = &v1beta1.SSLSecrets{Create: true}
	labels := map[string]string{clusterRefLabel: clusterLabelString(cluster)}
	ref := v1alpha1.ClusterReference{Name: cluster.Name, Namespace: cluster.Namespace}
	topic := &v1alpha1.KafkaTopic{
		ObjectMeta: metav1.ObjectMeta{
			Name: "topic", Namespace: "topics-ns", Labels: labels, Finalizers: []string{topicFinalizer},
		},
		Spec: v1alpha1.KafkaTopicSpec{ClusterRef: ref},
	}
	user := &v1alpha1.KafkaUser{
		ObjectMeta: metav1.ObjectMeta{Name: "user", Namespace: cluster.Namespace, Labels: labels},
		Spec:       v1alpha1.KafkaUserSpec{ClusterRef: ref},
	}
	certName := fmt.Sprintf(pkicommon.BrokerControllerTemplate, cluster.Name)
	cert := &certv1.Certificate{ObjectMeta: metav1.ObjectMeta{Name: certName, Namespace: cluster.Namespace}}
	secret := &corev1.Secret{ObjectMeta: cert.ObjectMeta}
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "controller-service", Namespace: cluster.Namespace}}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Name: "data", Namespace: cluster.Namespace,
	}}
	brokerA := teardownPod(cluster, "broker-a", "broker")
	brokerB := teardownPod(cluster, "broker-not-in-spec", "broker")
	controller := teardownPod(cluster, "controller", "controller")
	combined := teardownPod(cluster, "combined", "broker_controller")
	unknown := teardownPod(cluster, "unknown", "unknown")
	var deletedPods []string
	var topicDeletes int
	direct := teardownClient(t, cluster, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Namespace); ok {
				t.Errorf("teardown must not read Namespace %s", key.Name)
				return apiErrors.NewForbidden(corev1.Resource("namespaces"), key.Name, errors.New("namespace access denied"))
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			switch list.(type) {
			case *corev1.NamespaceList:
				t.Errorf("teardown must not list Namespaces")
				return apiErrors.NewForbidden(corev1.Resource("namespaces"), "", errors.New("namespace list denied"))
			case *v1alpha1.KafkaTopicList, *v1alpha1.KafkaUserList:
				namespace := (&client.ListOptions{}).ApplyOptions(opts).Namespace
				require.NotEmpty(t, namespace, "a namespace-scoped operator cannot list cluster children cluster-wide")
			case *corev1.PodList:
				selector := (&client.ListOptions{}).ApplyOptions(opts).LabelSelector
				require.NotNil(t, selector)
				require.True(t, selector.Matches(k8slabels.Set(apiutil.LabelsForKafka(cluster.Name))))
				require.False(t, selector.Matches(k8slabels.Set(apiutil.LabelsForKafka("other-cluster"))))
			}
			return c.List(ctx, list, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			switch deleted := obj.(type) {
			case *corev1.Pod:
				deletedPods = append(deletedPods, deleted.Name)
			case *v1alpha1.KafkaTopic:
				topicDeletes++
			}
			return c.Delete(ctx, obj, opts...)
		},
	}, topic, user, cert, secret, service, pvc, brokerA, brokerB, controller, combined, unknown)
	cache := interceptor.NewClient(direct, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			switch list.(type) {
			case *v1alpha1.KafkaTopicList, *v1alpha1.KafkaUserList:
				return errors.New("KRaft teardown must not list cluster children from the cache")
			}
			return c.List(ctx, list, opts...)
		},
	})
	r := KafkaClusterReconciler{Client: cache, DirectClient: direct, Namespaces: []string{cluster.Namespace, topic.Namespace}}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}
	reconcile := func() ctrl.Result {
		result, err := r.Reconcile(ctx, request)
		require.NoError(t, err)
		return result
	}
	require.Positive(t, reconcile().RequeueAfter, "a topic in another watched namespace must block broker deletion")
	require.Empty(t, deletedPods)
	require.NoError(t, direct.Get(ctx, client.ObjectKeyFromObject(topic), topic))
	require.False(t, topic.DeletionTimestamp.IsZero(), "dispatch topic deletion before waiting")
	require.Positive(t, reconcile().RequeueAfter, "a terminating topic must still block broker deletion")
	require.Empty(t, deletedPods)
	require.Equal(t, 1, topicDeletes, "a terminating child must not receive a second delete request")
	topic.Finalizers = nil
	require.NoError(t, direct.Update(ctx, topic))

	require.Positive(t, reconcile().RequeueAfter, "broker delete request is not an exit")
	require.ElementsMatch(t, []string{brokerA.Name, brokerB.Name}, deletedPods)
	require.Positive(t, reconcile().RequeueAfter, "both terminating brokers still block")
	require.NoError(t, direct.Get(ctx, client.ObjectKeyFromObject(user), user))
	require.NoError(t, direct.Get(ctx, client.ObjectKeyFromObject(secret), secret))
	require.NoError(t, direct.Get(ctx, request.NamespacedName, cluster))
	require.Contains(t, cluster.Finalizers, clusterFinalizer)

	for _, broker := range []*corev1.Pod{brokerA, brokerB} {
		require.NoError(t, direct.Get(ctx, client.ObjectKeyFromObject(broker), broker))
		broker.Finalizers = nil
		require.NoError(t, direct.Update(ctx, broker))
		if broker == brokerA {
			require.Positive(t, reconcile().RequeueAfter, "one remaining broker still blocks")
		}
	}
	require.Zero(t, reconcile().RequeueAfter)
	for _, obj := range []client.Object{cluster, user, cert, secret} {
		require.True(t, apiErrors.IsNotFound(direct.Get(ctx, client.ObjectKeyFromObject(obj), obj)), "%T should be gone", obj)
	}
	for _, obj := range []client.Object{controller, combined, unknown, service, pvc} {
		require.NoError(t, direct.Get(ctx, client.ObjectKeyFromObject(obj), obj))
		require.True(t, obj.GetDeletionTimestamp().IsZero(), "%T is not part of the broker phase", obj)
	}
}

func TestKafkaClusterBrokerFirstTeardownOwnership(t *testing.T) {
	for _, change := range []string{"gone", "replaced"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			cluster := deletingSplitCluster()
			controller := teardownPod(cluster, "controller", "controller")
			broker := teardownPod(cluster, "broker", "broker")
			stale := teardownPod(cluster, "stale-owner", "broker")
			stale.OwnerReferences[0].UID = "other-uid"
			unowned := teardownPod(cluster, "unowned", "broker")
			unowned.OwnerReferences = nil
			otherNS := teardownPod(cluster, "other-namespace", "broker")
			otherNS.Namespace = "other"
			var deletes []string
			kube := teardownClient(t, cluster, interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletes = append(deletes, obj.GetName())
					options := (&client.DeleteOptions{}).ApplyOptions(opts)
					require.Equal(t, &broker.UID, options.Preconditions.UID)
					require.Equal(t, &broker.ResourceVersion, options.Preconditions.ResourceVersion)
					require.Nil(t, options.GracePeriodSeconds)
					obj.SetFinalizers(nil)
					require.NoError(t, c.Update(ctx, obj))
					require.NoError(t, c.Delete(ctx, obj))
					if change == "gone" {
						return apiErrors.NewNotFound(corev1.Resource("pods"), broker.Name)
					}
					obj.SetUID("replacement")
					obj.SetResourceVersion("")
					obj.SetOwnerReferences(nil)
					require.NoError(t, c.Create(ctx, obj))
					return apiErrors.NewConflict(corev1.Resource("pods"), broker.Name, errors.New("precondition failed"))
				},
			}, controller, broker, stale, unowned, otherNS)
			r := KafkaClusterReconciler{Client: kube, DirectClient: kube}
			request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}
			result, err := r.Reconcile(ctx, request)
			if change == "gone" {
				require.NoError(t, err)
				require.Positive(t, result.RequeueAfter, "re-observe broker state after delete")
			} else {
				require.True(t, apiErrors.IsConflict(err), "got %v", err)
			}
			require.NoError(t, kube.Get(ctx, request.NamespacedName, cluster))
			require.Contains(t, cluster.Finalizers, clusterFinalizer)
			require.Equal(t, []string{broker.Name}, deletes)
			_, err = r.Reconcile(ctx, request)
			require.NoError(t, err)
			require.Equal(t, []string{broker.Name}, deletes, "do not re-delete a replacement Pod")
			require.True(t, apiErrors.IsNotFound(kube.Get(ctx, request.NamespacedName, cluster)))
		})
	}
}

func TestKafkaClusterBrokerFirstTeardownStaleParent(t *testing.T) {
	for _, mode := range []string{"gone", "replaced", "finalized"} {
		t.Run(mode, func(t *testing.T) {
			stale := deletingSplitCluster()
			current := stale.DeepCopy()
			switch mode {
			case "gone":
				current.Name = "unrelated"
			case "replaced":
				current.UID, current.DeletionTimestamp = "replacement", nil
			case "finalized":
				current.Finalizers = []string{clusterTopicsFinalizer, clusterUsersFinalizer}
			}
			key := client.ObjectKeyFromObject(stale)
			topic := &v1alpha1.KafkaTopic{
				ObjectMeta: metav1.ObjectMeta{
					Name: "topic", Namespace: stale.Namespace,
					Labels: map[string]string{clusterRefLabel: clusterLabelString(stale)},
				},
				Spec: v1alpha1.KafkaTopicSpec{
					Name:       "topic",
					ClusterRef: v1alpha1.ClusterReference{Name: stale.Name},
				},
			}
			direct := teardownClient(t, current, interceptor.Funcs{
				Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
					t.Errorf("stale cluster triggered cleanup of %T", obj)
					return nil
				},
				DeleteAllOf: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteAllOfOption) error {
					t.Errorf("stale cluster triggered cleanup of %T", obj)
					return nil
				},
			}, topic)
			cache := interceptor.NewClient(direct, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if cluster, ok := obj.(*v1beta1.KafkaCluster); ok && k == key {
						stale.DeepCopyInto(cluster)
						return nil
					}
					return c.Get(ctx, k, obj, opts...)
				},
			})
			r := KafkaClusterReconciler{Client: cache, DirectClient: direct, Namespaces: []string{stale.Namespace}}
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
		})
	}
}

func TestKafkaClusterBrokerFirstTeardownResume(t *testing.T) {
	ctx := t.Context()
	cluster := deletingSplitCluster()
	brokerA := teardownPod(cluster, "broker-a", "broker")
	brokerB := teardownPod(cluster, "broker-b", "broker")
	brokerA.DeletionTimestamp = ptrTime(time.Now().Add(120 * time.Second))
	brokerA.Status = corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{
		Name: "kafka", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}},
	}}}
	var deleted []string
	direct := teardownClient(t, cluster, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			deleted = append(deleted, obj.GetName())
			return c.Delete(ctx, obj, opts...)
		},
	}, brokerA, brokerB, teardownPod(cluster, "controller", "controller"))
	cache := interceptor.NewClient(direct, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, pods := list.(*corev1.PodList); pods {
				return nil
			}
			return c.List(ctx, list, opts...)
		},
	})
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}
	reconcile := func() ctrl.Result {
		r := KafkaClusterReconciler{Client: cache, DirectClient: direct}
		result, err := r.Reconcile(ctx, request)
		require.NoError(t, err)
		return result
	}
	require.Positive(t, reconcile().RequeueAfter)
	require.Equal(t, []string{brokerB.Name}, deleted)

	// Mark brokerB exited so brokerA's running kafka container is tested on its own.
	require.NoError(t, direct.Get(ctx, client.ObjectKeyFromObject(brokerB), brokerB))
	brokerB.Status = corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{
		Name: "kafka", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}},
	}}}
	require.NoError(t, direct.Status().Update(ctx, brokerB))
	require.Positive(t, reconcile().RequeueAfter, "a deleting Pod whose kafka container still runs is not an exit")

	// A terminated sidecar while kafka is still running is not an exit either.
	brokerA.Status.ContainerStatuses = append(brokerA.Status.ContainerStatuses, corev1.ContainerStatus{
		Name: "sidecar", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}},
	})
	require.NoError(t, direct.Status().Update(ctx, brokerA))
	require.Positive(t, reconcile().RequeueAfter, "a terminated sidecar with a running kafka container is not an exit")

	// Mark brokerA exited (with a still-running sidecar) so brokerB's non-exit states are tested on their own.
	brokerA.Status = corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{
		{Name: "kafka", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}},
		{Name: "sidecar", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
	}}
	require.NoError(t, direct.Status().Update(ctx, brokerA))
	for _, tc := range []struct {
		name   string
		status corev1.PodStatus
	}{
		{
			name:   "a failed Pod without Kafka termination evidence",
			status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "NodeLost"},
		},
		{
			name: "a ContainerStatusUnknown kafka container",
			status: corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: []corev1.ContainerStatus{{
				Name: "kafka", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "ContainerStatusUnknown"}},
			}}},
		},
	} {
		brokerB.Status = tc.status
		require.NoError(t, direct.Status().Update(ctx, brokerB))
		require.Positive(t, reconcile().RequeueAfter, "%s must block teardown on its own", tc.name)
	}

	brokerB.Status = corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{
		Name: "kafka", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}},
	}}}
	require.NoError(t, direct.Status().Update(ctx, brokerB))
	require.Zero(t, reconcile().RequeueAfter)
	require.Equal(t, []string{brokerB.Name}, deleted, "do not re-delete terminating or retained terminal Pods")
	require.True(t, apiErrors.IsNotFound(direct.Get(ctx, request.NamespacedName, cluster)))
}

func TestKafkaClusterBrokerFirstTeardownAllPodsTerminating(t *testing.T) {
	ctx := t.Context()
	cluster := deletingSplitCluster()
	broker := teardownPod(cluster, "broker", "broker")
	controller := teardownPod(cluster, "controller", "controller")
	deadline := ptrTime(time.Now().Add(120 * time.Second))
	broker.DeletionTimestamp = deadline
	controller.DeletionTimestamp = deadline
	kube := teardownClient(t, cluster, interceptor.Funcs{
		Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
			t.Errorf("unexpected second delete of %T %s", obj, obj.GetName())
			return nil
		},
	}, broker, controller)
	r := KafkaClusterReconciler{Client: kube, DirectClient: kube, Namespaces: []string{cluster.Namespace}}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}

	result, err := r.Reconcile(ctx, request)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter, "terminating broker must block teardown until it exits")
	require.NoError(t, kube.Get(ctx, request.NamespacedName, cluster))
	require.Contains(t, cluster.Finalizers, clusterFinalizer)

	broker.Status = corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{
		Name: "kafka", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}},
	}}}
	require.NoError(t, kube.Status().Update(ctx, broker))

	result, err = r.Reconcile(ctx, request)
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
	require.True(t, apiErrors.IsNotFound(kube.Get(ctx, request.NamespacedName, cluster)))
}

func TestKafkaClusterBrokerFirstTeardownDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		cluster := deletingSplitCluster()
		brokerA := teardownPod(cluster, "broker-a", "broker")
		brokerB := teardownPod(cluster, "broker-b", "broker")
		brokerA.DeletionTimestamp = ptrTime(time.Now().Add(120 * time.Second))
		brokerB.DeletionTimestamp = ptrTime(time.Now().Add(180 * time.Second))
		kube := teardownClient(t, cluster, interceptor.Funcs{
			Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
				t.Errorf("unexpected delete of terminating Pod %s", obj.GetName())
				return nil
			},
		}, brokerA, brokerB, teardownPod(cluster, "controller", "controller"))
		request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}
		recorder := record.NewFakeRecorder(10)
		r := KafkaClusterReconciler{Client: kube, DirectClient: kube, Recorder: recorder}
		reconcile := func() time.Duration {
			result, err := r.Reconcile(ctx, request)
			require.NoError(t, err)
			return result.RequeueAfter
		}
		time.Sleep(120 * time.Second)
		require.Equal(t, 3*time.Second, reconcile())
		time.Sleep(29 * time.Second)
		require.Equal(t, time.Second, reconcile(), "requeue follows the first broker deadline")
		require.Empty(t, recorder.Events)
		time.Sleep(time.Second)
		require.Equal(t, 3*time.Second, reconcile(), "after the first broker deadline, requeue follows the second broker")
		time.Sleep(time.Second)
		require.Equal(t, 3*time.Second, reconcile(), "requeue does not follow the first broker after its deadline")
		require.Len(t, recorder.Events, 1, "the event is not repeated on every pass")
		require.Contains(t, <-recorder.Events, eventBrokerShutdownExpired)
		time.Sleep(58 * time.Second)
		require.Equal(t, time.Second, reconcile(), "requeue follows the second broker deadline")
		time.Sleep(time.Second)
		require.Zero(t, reconcile())
		require.Len(t, recorder.Events, 1, "the second broker gets its own event")
		for _, broker := range []*corev1.Pod{brokerA, brokerB} {
			require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(broker), broker))
		}
		require.True(t, apiErrors.IsNotFound(kube.Get(ctx, request.NamespacedName, cluster)))
	})
}

func TestKafkaClusterBrokerFirstTeardownPolicies(t *testing.T) {
	for _, mode := range []string{"foreground", "orphan",
		"zookeeper", "kraft with zkAddresses", "brokers only", "combined role", "unknown role"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			cluster := deletingSplitCluster()
			broker := teardownPod(cluster, "broker", "broker")
			controller := teardownPod(cluster, "controller", "controller")
			user := &v1alpha1.KafkaUser{
				ObjectMeta: metav1.ObjectMeta{
					Name: "user", Namespace: cluster.Namespace,
					Labels: map[string]string{clusterRefLabel: clusterLabelString(cluster)},
				},
				Spec: v1alpha1.KafkaUserSpec{
					ClusterRef: v1alpha1.ClusterReference{Name: cluster.Name},
				},
			}
			objects := []client.Object{broker, controller, user}
			var policy string
			var orphanTopic *v1alpha1.KafkaTopic
			switch mode {
			case "foreground":
				policy = metav1.FinalizerDeleteDependents
			case "orphan":
				policy = metav1.FinalizerOrphanDependents
				orphanTopic = &v1alpha1.KafkaTopic{
					ObjectMeta: metav1.ObjectMeta{
						Name: "topic", Namespace: cluster.Namespace,
						Labels: map[string]string{clusterRefLabel: clusterLabelString(cluster)},
					},
					Spec: v1alpha1.KafkaTopicSpec{
						Name:       "topic",
						ClusterRef: v1alpha1.ClusterReference{Name: cluster.Name},
					},
				}
				objects = append(objects, orphanTopic)
			case "zookeeper":
				cluster.Spec.KRaftMode = false
			case "kraft with zkAddresses":
				cluster.Spec.ZKAddresses = []string{"zk:2181"}
			case "brokers only":
				controller.OwnerReferences[0].UID = "wrong-controller-uid"
			case "combined role":
				controller.Labels[v1beta1.ProcessRolesKey] = "broker_controller"
			case "unknown role":
				controller.Labels[v1beta1.ProcessRolesKey] = "unrecognized"
			}
			cached := cluster.DeepCopy()
			if policy != "" {
				cluster.Finalizers = append(cluster.Finalizers, policy)
			}
			var topicDeletes, userDeletes int
			kube := teardownClient(t, cluster, interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if topic, ok := obj.(*v1alpha1.KafkaTopic); ok && orphanTopic != nil &&
						topic.Name == orphanTopic.Name && topic.Namespace == orphanTopic.Namespace {
						topicDeletes++
						return c.Delete(ctx, obj, opts...)
					}
					if deletedUser, ok := obj.(*v1alpha1.KafkaUser); ok &&
						deletedUser.Name == user.Name && deletedUser.Namespace == user.Namespace {
						userDeletes++
						return c.Delete(ctx, obj, opts...)
					}
					t.Errorf("unexpected explicit delete of %s", obj.GetName())
					return nil
				},
			}, objects...)
			cache := interceptor.NewClient(kube, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if got, ok := obj.(*v1beta1.KafkaCluster); ok {
						cached.DeepCopyInto(got)
						return nil
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			r := KafkaClusterReconciler{Client: cache, DirectClient: kube, Namespaces: []string{cluster.Namespace}}
			request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}
			result, err := r.Reconcile(ctx, request)
			require.NoError(t, err)
			if orphanTopic != nil {
				require.Equal(t, 1, topicDeletes)
				require.Positive(t, result.RequeueAfter)
				result, err = r.Reconcile(ctx, request)
				require.NoError(t, err)
			}
			require.Zero(t, result.RequeueAfter)
			require.Equal(t, 1, userDeletes)
			require.True(t, apiErrors.IsNotFound(kube.Get(ctx, client.ObjectKeyFromObject(user), user)))
			err = kube.Get(ctx, request.NamespacedName, cluster)
			if policy == "" {
				require.True(t, apiErrors.IsNotFound(err))
			} else {
				require.NoError(t, err)
				require.Equal(t, []string{policy}, cluster.Finalizers)
			}
		})
	}
}

func TestKafkaClusterTeardownSkipsChildrenOfAnotherCluster(t *testing.T) {
	ctx := t.Context()
	cluster := deletingSplitCluster()
	otherClusterTopic := &v1alpha1.KafkaTopic{
		ObjectMeta: metav1.ObjectMeta{
			Name: "moved-topic", Namespace: cluster.Namespace,
			Labels:     map[string]string{clusterRefLabel: clusterLabelString(cluster)},
			Finalizers: []string{topicFinalizer},
		},
		Spec: v1alpha1.KafkaTopicSpec{
			Name:       "moved-topic",
			ClusterRef: v1alpha1.ClusterReference{Name: "cluster-b"},
		},
	}
	otherClusterUser := &v1alpha1.KafkaUser{
		ObjectMeta: metav1.ObjectMeta{
			Name: "moved-user", Namespace: cluster.Namespace,
			Labels:     map[string]string{clusterRefLabel: clusterLabelString(cluster)},
			Finalizers: []string{userFinalizer},
		},
		Spec: v1alpha1.KafkaUserSpec{
			ClusterRef: v1alpha1.ClusterReference{Name: "cluster-b"},
		},
	}
	sameNameOtherNSTopic := &v1alpha1.KafkaTopic{
		ObjectMeta: metav1.ObjectMeta{
			Name: "other-ns-topic", Namespace: cluster.Namespace,
			Labels:     map[string]string{clusterRefLabel: clusterLabelString(cluster)},
			Finalizers: []string{topicFinalizer},
		},
		Spec: v1alpha1.KafkaTopicSpec{
			Name:       "other-ns-topic",
			ClusterRef: v1alpha1.ClusterReference{Name: cluster.Name, Namespace: "other-ns"},
		},
	}
	sameNameOtherNSUser := &v1alpha1.KafkaUser{
		ObjectMeta: metav1.ObjectMeta{
			Name: "other-ns-user", Namespace: cluster.Namespace,
			Labels:     map[string]string{clusterRefLabel: clusterLabelString(cluster)},
			Finalizers: []string{userFinalizer},
		},
		Spec: v1alpha1.KafkaUserSpec{
			ClusterRef: v1alpha1.ClusterReference{Name: cluster.Name, Namespace: "other-ns"},
		},
	}
	kube := teardownClient(t, cluster, interceptor.Funcs{}, otherClusterTopic, otherClusterUser, sameNameOtherNSTopic, sameNameOtherNSUser)
	r := KafkaClusterReconciler{Client: kube, DirectClient: kube, Namespaces: []string{cluster.Namespace}}
	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
	require.True(t, apiErrors.IsNotFound(kube.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)))

	for _, surviving := range []client.Object{otherClusterTopic, otherClusterUser, sameNameOtherNSTopic, sameNameOtherNSUser} {
		require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(surviving), surviving))
		require.True(t, surviving.GetDeletionTimestamp().IsZero(), "%s belonging to another cluster must survive", surviving.GetName())
	}
}

func TestKafkaClusterTeardownDeletesLateLabeledTopicAndClusterWideChildren(t *testing.T) {
	t.Run("late-labeled topic receives delete request after topics finalizer removal", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			configure func(*v1beta1.KafkaCluster)
			twoPass   bool
		}{
			{
				name:      "KRaft-only",
				configure: func(*v1beta1.KafkaCluster) {},
				twoPass:   true,
			},
			{
				name: "ZooKeeper",
				configure: func(cluster *v1beta1.KafkaCluster) {
					cluster.Spec.KRaftMode = false
				},
			},
			{
				name: "KRaft with zkAddresses",
				configure: func(cluster *v1beta1.KafkaCluster) {
					cluster.Spec.KRaftMode = true
					cluster.Spec.ZKAddresses = []string{"zk:2181"}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx := t.Context()
				cluster := deletingSplitCluster()
				tc.configure(cluster)
				broker := teardownPod(cluster, "broker", "broker")
				controller := teardownPod(cluster, "controller", "controller")
				topic := &v1alpha1.KafkaTopic{
					ObjectMeta: metav1.ObjectMeta{
						Name: "late-topic", Namespace: cluster.Namespace,
						Finalizers: []string{topicFinalizer},
					},
					Spec: v1alpha1.KafkaTopicSpec{
						Name:       "late-topic",
						ClusterRef: v1alpha1.ClusterReference{Name: cluster.Name},
					},
				}
				if !tc.twoPass {
					cluster.Finalizers = []string{clusterFinalizer, clusterUsersFinalizer}
					topic.Labels = map[string]string{clusterRefLabel: clusterLabelString(cluster)}
				}
				kube := teardownClient(t, cluster, interceptor.Funcs{}, broker, controller, topic)
				r := KafkaClusterReconciler{Client: kube, DirectClient: kube, Namespaces: []string{cluster.Namespace}}
				req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}

				if tc.twoPass {
					// Pass 1: no labeled topics exist, so clusterTopicsFinalizer is removed and broker shutdown starts.
					result, err := r.Reconcile(ctx, req)
					require.NoError(t, err)
					require.Positive(t, result.RequeueAfter)
					require.NoError(t, kube.Get(ctx, req.NamespacedName, cluster))
					require.NotContains(t, cluster.Finalizers, clusterTopicsFinalizer)
					require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(broker), broker))
					require.False(t, broker.DeletionTimestamp.IsZero(), "broker shutdown should have started")

					// Now late-topic receives the cluster label while brokers are still shutting down.
					require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(topic), topic))
					topic.Labels = map[string]string{clusterRefLabel: clusterLabelString(cluster)}
					require.NoError(t, kube.Update(ctx, topic))
				}

				result, err := r.Reconcile(ctx, req)
				require.NoError(t, err)
				require.Positive(t, result.RequeueAfter)
				require.NoError(t, kube.Get(ctx, req.NamespacedName, cluster))
				require.Contains(t, cluster.Finalizers, clusterFinalizer)
				require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(topic), topic))
				require.False(t, topic.DeletionTimestamp.IsZero(), "late-labeled topic must be deleted even after clusterTopicsFinalizer was removed")
			})
		}
	})

	t.Run("nil watch namespaces deletes matching children cluster-wide", func(t *testing.T) {
		ctx := t.Context()
		cluster := deletingSplitCluster()
		topic := &v1alpha1.KafkaTopic{
			ObjectMeta: metav1.ObjectMeta{
				Name: "child-topic", Namespace: "other-ns",
				Labels:     map[string]string{clusterRefLabel: clusterLabelString(cluster)},
				Finalizers: []string{topicFinalizer},
			},
			Spec: v1alpha1.KafkaTopicSpec{
				Name:       "child-topic",
				ClusterRef: v1alpha1.ClusterReference{Name: cluster.Name, Namespace: cluster.Namespace},
			},
		}
		user := &v1alpha1.KafkaUser{
			ObjectMeta: metav1.ObjectMeta{
				Name: "child-user", Namespace: "other-ns",
				Labels:     map[string]string{clusterRefLabel: clusterLabelString(cluster)},
				Finalizers: []string{userFinalizer},
			},
			Spec: v1alpha1.KafkaUserSpec{
				ClusterRef: v1alpha1.ClusterReference{Name: cluster.Name, Namespace: cluster.Namespace},
			},
		}
		kube := teardownClient(t, cluster, interceptor.Funcs{}, topic, user)
		r := KafkaClusterReconciler{Client: kube, DirectClient: kube}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}

		result, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.Positive(t, result.RequeueAfter)
		require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(topic), topic))
		require.False(t, topic.DeletionTimestamp.IsZero(), "matching topic must be deleted")

		topic.Finalizers = nil
		require.NoError(t, kube.Update(ctx, topic))
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(user), user))
		require.False(t, user.DeletionTimestamp.IsZero(), "matching user must be deleted")
	})
}

func TestKafkaClusterTeardownChildDeletePreconditions(t *testing.T) {
	for _, kind := range []string{"topic", "user"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			cluster := deletingSplitCluster()
			var child client.Object
			var expectedFinalizer string
			if kind == "topic" {
				expectedFinalizer = clusterTopicsFinalizer
				child = &v1alpha1.KafkaTopic{
					ObjectMeta: metav1.ObjectMeta{
						Name: "child-topic", Namespace: cluster.Namespace,
						UID: "topic-uid", ResourceVersion: "7",
						Labels: map[string]string{clusterRefLabel: clusterLabelString(cluster)},
					},
					Spec: v1alpha1.KafkaTopicSpec{
						Name:       "child-topic",
						ClusterRef: v1alpha1.ClusterReference{Name: cluster.Name},
					},
				}
			} else {
				expectedFinalizer = clusterUsersFinalizer
				child = &v1alpha1.KafkaUser{
					ObjectMeta: metav1.ObjectMeta{
						Name: "child-user", Namespace: cluster.Namespace,
						UID: "user-uid", ResourceVersion: "9",
						Labels: map[string]string{clusterRefLabel: clusterLabelString(cluster)},
					},
					Spec: v1alpha1.KafkaUserSpec{
						ClusterRef: v1alpha1.ClusterReference{Name: cluster.Name},
					},
				}
			}
			var sawDelete bool
			kube := teardownClient(t, cluster, interceptor.Funcs{
				Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					sawDelete = true
					options := (&client.DeleteOptions{}).ApplyOptions(opts)
					require.NotNil(t, options.Preconditions, "child delete must set preconditions")
					uid, rv := child.GetUID(), obj.GetResourceVersion()
					require.Equal(t, &uid, options.Preconditions.UID)
					require.Equal(t, &rv, options.Preconditions.ResourceVersion)
					return apiErrors.NewConflict(v1alpha1.GroupVersion.WithResource(kind+"s").GroupResource(), obj.GetName(), errors.New("precondition failed"))
				},
			}, child)
			r := KafkaClusterReconciler{Client: kube, DirectClient: kube, Namespaces: []string{cluster.Namespace}}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}

			_, err := r.Reconcile(ctx, req)
			require.True(t, sawDelete)
			require.True(t, apiErrors.IsConflict(err), "expected conflict error, got %v", err)
			require.NoError(t, kube.Get(ctx, req.NamespacedName, cluster))
			require.Contains(t, cluster.Finalizers, expectedFinalizer)
		})
	}
}

func TestKafkaClusterBrokerFirstTeardownContinuesAfterDeleteError(t *testing.T) {
	ctx := t.Context()
	cluster := deletingSplitCluster()
	brokerA := teardownPod(cluster, "broker-a", "broker")
	brokerAUID := brokerA.UID
	brokerB := teardownPod(cluster, "broker-b", "broker")
	controller := teardownPod(cluster, "controller", "controller")
	rejectErr := errors.New("delete rejected")
	rejectBrokerA := true
	var attempted []string
	var retryPreconditions *metav1.Preconditions
	kube := teardownClient(t, cluster, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if pod, ok := obj.(*corev1.Pod); ok {
				attempted = append(attempted, pod.Name)
				if pod.Name == brokerA.Name {
					if rejectBrokerA {
						return rejectErr
					}
					retryPreconditions = (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
				}
			}
			return c.Delete(ctx, obj, opts...)
		},
	}, brokerA, brokerB, controller)
	r := KafkaClusterReconciler{Client: kube, DirectClient: kube, Namespaces: []string{cluster.Namespace}}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}

	_, err := r.Reconcile(ctx, req)
	require.ErrorIs(t, err, rejectErr)
	require.ErrorContains(t, err, brokerA.Name)
	require.ElementsMatch(t, []string{brokerA.Name, brokerB.Name}, attempted, "a rejected delete must not skip the remaining brokers")
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(brokerB), brokerB))
	require.False(t, brokerB.DeletionTimestamp.IsZero(), "broker-b must still receive a delete request")
	require.NoError(t, kube.Get(ctx, req.NamespacedName, cluster))
	require.Contains(t, cluster.Finalizers, clusterFinalizer)

	// Pass 2: rejection is still active while the controller-only Pod remains.
	attempted = nil
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(controller), controller))
	require.True(t, controller.DeletionTimestamp.IsZero(), "controller-only Pod must remain while retrying")
	_, err = r.Reconcile(ctx, req)
	require.ErrorIs(t, err, rejectErr)
	require.ErrorContains(t, err, brokerA.Name)
	require.Equal(t, []string{brokerA.Name}, attempted, "a second rejected pass must retry broker-a")
	require.NoError(t, kube.Get(ctx, req.NamespacedName, cluster))
	require.Contains(t, cluster.Finalizers, clusterFinalizer)

	rejectBrokerA = false
	attempted = nil
	result, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.Equal(t, []string{brokerA.Name}, attempted, "only the rejected broker must be retried")
	require.NotNil(t, retryPreconditions)
	require.Equal(t, &brokerAUID, retryPreconditions.UID)
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(brokerA), brokerA))
	require.False(t, brokerA.DeletionTimestamp.IsZero(), "broker-a must be deleted once the rejection ends")
}

func TestKafkaClusterBrokerFirstTeardownReadErrors(t *testing.T) {
	topicListErr := errors.New("topic list failed")
	listErr := errors.New("pod list failed")
	refreshErr := errors.New("cluster refresh failed")
	for _, tc := range []struct {
		name      string
		wantErr   error
		intercept interceptor.Funcs
		direct    interceptor.Funcs
	}{
		{
			name:    "live cluster read error",
			wantErr: refreshErr,
			direct: interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*v1beta1.KafkaCluster); ok {
						return refreshErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
			},
		},
		{
			name:    "topic list error",
			wantErr: topicListErr,
			intercept: interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*v1alpha1.KafkaTopicList); ok {
						return topicListErr
					}
					return c.List(ctx, list, opts...)
				},
			},
		},
		{
			name:    "pod list error",
			wantErr: listErr,
			intercept: interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*corev1.PodList); ok {
						return listErr
					}
					return c.List(ctx, list, opts...)
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cluster := deletingSplitCluster()
			broker := teardownPod(cluster, "broker", "broker")
			controller := teardownPod(cluster, "controller", "controller")
			user := &v1alpha1.KafkaUser{
				ObjectMeta: metav1.ObjectMeta{
					Name: "user", Namespace: cluster.Namespace,
					Finalizers: []string{"test.example/hold"},
					Labels:     map[string]string{clusterRefLabel: clusterLabelString(cluster)},
				},
				Spec: v1alpha1.KafkaUserSpec{
					ClusterRef: v1alpha1.ClusterReference{Name: cluster.Name},
				},
			}
			kube := teardownClient(t, cluster, tc.intercept, broker, controller, user)
			r := KafkaClusterReconciler{Client: kube, DirectClient: interceptor.NewClient(kube, tc.direct), Namespaces: []string{cluster.Namespace}}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}

			_, err := r.Reconcile(ctx, req)
			require.ErrorIs(t, err, tc.wantErr)
			require.NoError(t, kube.Get(ctx, req.NamespacedName, cluster))
			require.Contains(t, cluster.Finalizers, clusterFinalizer)
			require.Contains(t, cluster.Finalizers, clusterUsersFinalizer)
			for _, obj := range []client.Object{broker, controller, user} {
				require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(obj), obj))
				require.True(t, obj.GetDeletionTimestamp().IsZero(), "%T must not be deleted on %s", obj, tc.name)
			}
		})
	}
}

func TestKafkaClusterTeardownDoesNotRecoverFailedOrMissingBrokers(t *testing.T) {
	ctx := t.Context()
	cluster := deletingSplitCluster()
	cluster.Spec.HeadlessServiceEnabled = true
	cluster.Spec.ListenersConfig = v1beta1.ListenersConfig{
		InternalListeners: []v1beta1.InternalListenerConfig{
			{
				CommonListenerSpec: v1beta1.CommonListenerSpec{
					Name:                            "internal",
					Type:                            "plaintext",
					ContainerPort:                   29092,
					UsedForInnerBrokerCommunication: true,
				},
			},
			{
				CommonListenerSpec: v1beta1.CommonListenerSpec{
					Name:          "controller",
					Type:          "plaintext",
					ContainerPort: 29093,
				},
				UsedForControllerCommunication: true,
			},
		},
	}
	cluster.Spec.Brokers = []v1beta1.Broker{
		{Id: 0, BrokerConfig: &v1beta1.BrokerConfig{Image: "kafka:3.9.0", Roles: []string{v1beta1.BrokerNodeProcessRole}}},
		{Id: 1, BrokerConfig: &v1beta1.BrokerConfig{Image: "kafka:3.9.0", Roles: []string{v1beta1.BrokerNodeProcessRole}}},
		{Id: 2, BrokerConfig: &v1beta1.BrokerConfig{Image: "kafka:3.9.0", Roles: []string{v1beta1.ControllerNodeProcessRole}}},
	}
	cluster.Spec.RollingUpgradeConfig = v1beta1.RollingUpgradeConfig{
		FailureThreshold:                    1,
		ConcurrentBrokerRestartCountPerRack: 1,
	}
	cluster.Status = v1beta1.KafkaClusterStatus{
		State: v1beta1.KafkaClusterRunning,
		BrokersState: map[string]v1beta1.BrokerState{
			"0": {ConfigurationState: v1beta1.ConfigInSync, PerBrokerConfigurationState: v1beta1.PerBrokerConfigInSync, Image: "kafka:3.9.0", GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleSucceeded}},
			"1": {ConfigurationState: v1beta1.ConfigInSync, PerBrokerConfigurationState: v1beta1.PerBrokerConfigInSync, Image: "kafka:3.9.0", GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleSucceeded}},
			"2": {ConfigurationState: v1beta1.ConfigInSync, PerBrokerConfigurationState: v1beta1.PerBrokerConfigInSync, Image: "kafka:3.9.0", GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulUpscaleSucceeded}},
		},
	}

	topic := &v1alpha1.KafkaTopic{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "blocking-topic",
			Namespace:  cluster.Namespace,
			Labels:     map[string]string{clusterRefLabel: clusterLabelString(cluster)},
			Finalizers: []string{topicFinalizer},
		},
		Spec: v1alpha1.KafkaTopicSpec{
			Name:       "blocking-topic",
			ClusterRef: v1alpha1.ClusterReference{Name: cluster.Name},
		},
	}
	failedBroker := teardownPod(cluster, "kafka-0", v1beta1.BrokerNodeProcessRole)
	failedBroker.Labels[v1beta1.BrokerIdLabelKey] = "0"
	failedBroker.Status = corev1.PodStatus{
		Phase: corev1.PodFailed,
		ContainerStatuses: []corev1.ContainerStatus{{
			Name:  "kafka",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}},
		}},
	}
	controller := teardownPod(cluster, "kafka-2", v1beta1.ControllerNodeProcessRole)
	controller.Labels[v1beta1.BrokerIdLabelKey] = "2"

	var createdPods []string
	var deletedPods []string
	kube := teardownClient(t, cluster, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if pod, ok := obj.(*corev1.Pod); ok {
				createdPods = append(createdPods, pod.Labels[v1beta1.BrokerIdLabelKey])
			}
			return c.Create(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if pod, ok := obj.(*corev1.Pod); ok {
				deletedPods = append(deletedPods, pod.Name)
			}
			return c.Delete(ctx, obj, opts...)
		},
	}, topic, failedBroker, controller)

	r := KafkaClusterReconciler{
		Client:              kube,
		DirectClient:        kube,
		Namespaces:          []string{cluster.Namespace},
		KafkaClientProvider: kafkaclient.NewMockProvider(),
	}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}

	// While topic cleanup blocks teardown, neither the missing broker (1) nor the failed broker (0) is recovered.
	result, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.Empty(t, createdPods, "missing or failed broker Pods must not be created during cluster deletion")
	require.Empty(t, deletedPods, "Pod recovery must not delete a failed broker Pod before broker-first shutdown")

	// After topic cleanup finishes, broker-first shutdown deletes the failed broker Pod without creating any replacement.
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(topic), topic))
	topic.Finalizers = nil
	require.NoError(t, kube.Update(ctx, topic))

	result, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.Equal(t, []string{failedBroker.Name}, deletedPods)
	require.Empty(t, createdPods, "broker Pods must not be recreated during broker-first teardown")

	// Once the failed broker Pod finishes exiting (its kafka container is already terminated), teardown completes with no Pod creation.
	result, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
	require.Empty(t, createdPods)
	require.True(t, apiErrors.IsNotFound(kube.Get(ctx, req.NamespacedName, cluster)))
}
