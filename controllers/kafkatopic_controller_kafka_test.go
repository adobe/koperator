// Copyright © 2023 Cisco Systems, Inc. and/or its affiliates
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
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kerr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	"github.com/banzaicloud/koperator/pkg/webhooks"
)

func TestIsTopicManagedByKoperator(t *testing.T) {
	testCases := []struct {
		testName   string
		kafkaTopic v1alpha1.KafkaTopic
		expected   bool
	}{
		{
			testName: "no managedBy annotation",
			kafkaTopic: v1alpha1.KafkaTopic{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{},
				},
			},
			expected: true,
		},
		{
			testName: "has managedBy annotation with koperator value",
			kafkaTopic: v1alpha1.KafkaTopic{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{webhooks.TopicManagedByAnnotationKey: webhooks.TopicManagedByKoperatorAnnotationValue},
				},
			},
			expected: true,
		},
		{
			testName: "has managedBy annotation with not koperator value",
			kafkaTopic: v1alpha1.KafkaTopic{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{webhooks.TopicManagedByAnnotationKey: "other"},
				},
			},
			expected: false,
		},
	}

	for _, testCase := range testCases {
		testCase := testCase
		t.Run(testCase.testName, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, testCase.expected, isTopicManagedByKoperator(&testCase.kafkaTopic))
		})
	}
}

func TestKafkaTopicTeardownBrokerAccess(t *testing.T) {
	const holdFinalizer = "test.example/hold"
	brokerUnavailable := errors.New("broker unavailable")
	original := newKafkaFromCluster
	t.Cleanup(func() { SetNewKafkaFromCluster(original) })
	SetNewKafkaFromCluster(func(client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
		return nil, nil, brokerUnavailable
	})

	for _, tt := range []struct {
		name        string
		manager     string
		noFinalizer bool
		liveCluster bool
		liveTopic   bool
		zooKeeper   bool
		wantBroker  bool
	}{
		{name: "managed during KRaft teardown"},
		{name: "unmanaged with stale operator finalizer", manager: "other", liveCluster: true},
		{name: "managed without operator finalizer", noFinalizer: true, liveCluster: true},
		{name: "managed on a live KRaft cluster", liveCluster: true, wantBroker: true},
		{name: "managed during ZooKeeper teardown with an unavailable broker", zooKeeper: true, wantBroker: true},
		{name: "waiting for deletion during teardown", liveTopic: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			cluster := deletingSplitCluster()
			cluster.Spec.KRaftMode = !tt.zooKeeper
			if tt.liveCluster {
				cluster.DeletionTimestamp = nil
			}
			now := metav1.Now()
			topic := &v1alpha1.KafkaTopic{
				ObjectMeta: metav1.ObjectMeta{
					Name: "topic", Namespace: cluster.Namespace,
					DeletionTimestamp: &now,
					Finalizers:        []string{holdFinalizer},
				},
				Spec: v1alpha1.KafkaTopicSpec{ClusterRef: v1alpha1.ClusterReference{Name: cluster.Name}},
			}
			if tt.manager != "" {
				topic.Annotations = map[string]string{webhooks.TopicManagedByAnnotationKey: tt.manager}
			}
			if !tt.noFinalizer {
				topic.Finalizers = append(topic.Finalizers, topicFinalizer)
			}
			if tt.liveTopic {
				topic.DeletionTimestamp = nil
			}
			kube := teardownClient(t, cluster, interceptor.Funcs{}, topic)
			cached := kube
			if !tt.liveTopic {
				cached = teardownCacheWithLiveCluster(kube)
			}
			r := &KafkaTopicReconciler{Client: cached, DirectClient: kube, Scheme: kube.Scheme()}

			key := client.ObjectKeyFromObject(topic)
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, kube.Get(ctx, key, topic))
			if tt.wantBroker {
				require.ErrorIs(t, err, brokerUnavailable)
			} else {
				require.NoError(t, err)
			}
			if tt.wantBroker || tt.liveTopic {
				require.Equal(t, []string{holdFinalizer, topicFinalizer}, topic.Finalizers)
			} else {
				require.Equal(t, []string{holdFinalizer}, topic.Finalizers)
			}
			if tt.liveTopic {
				require.Empty(t, topic.Status.ManagedBy)
			}
		})
	}
}

func TestKafkaTopicZooKeeperTeardownWaitsForDeletion(t *testing.T) {
	ctx := t.Context()
	cluster := deletingSplitCluster()
	cluster.Spec.KRaftMode = false
	topic := &v1alpha1.KafkaTopic{
		ObjectMeta: metav1.ObjectMeta{
			Name: "topic", Namespace: cluster.Namespace, Finalizers: []string{topicFinalizer},
			Labels: map[string]string{clusterRefLabel: clusterLabelString(cluster)},
		},
		Spec: v1alpha1.KafkaTopicSpec{
			Name: "topic", Partitions: 1, ReplicationFactor: 1,
			ClusterRef: v1alpha1.ClusterReference{Name: cluster.Name},
		},
	}
	direct := teardownClient(t, cluster, interceptor.Funcs{}, topic)
	cache := interceptor.NewClient(direct, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, topics := list.(*v1alpha1.KafkaTopicList); topics {
				return nil // The cache has not seen the topic yet.
			}
			return c.List(ctx, list, opts...)
		},
	})
	probe := &kafkaclient.CreateTopicOptions{
		Name: topic.Spec.Name, Partitions: 1, ReplicationFactor: 1, Config: map[string]*string{}, ValidateOnly: true,
	}
	var calls []string
	broker := &teardownKafkaClient{
		deleteTopic: func(name string, wait bool) error {
			require.Equal(t, topic.Spec.Name, name)
			require.False(t, wait)
			calls = append(calls, "delete")
			if len(calls) == 1 {
				return nil
			}
			return kerr.UnknownTopicOrPartition
		},
		createTopic: func(opts *kafkaclient.CreateTopicOptions) error {
			require.Equal(t, probe, opts)
			calls = append(calls, "probe")
			if len(calls) == 3 {
				return errorfactory.New(errorfactory.CreateTopicError{}, kerr.TopicAlreadyExists, "failed to create topic")
			}
			return nil
		},
	}
	original := newKafkaFromCluster
	t.Cleanup(func() { SetNewKafkaFromCluster(original) })
	SetNewKafkaFromCluster(func(client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
		return broker, func() {}, nil
	})

	clusterReconciler := KafkaClusterReconciler{Client: cache, DirectClient: direct, Namespaces: []string{cluster.Namespace}}
	topicReconciler := KafkaTopicReconciler{Client: cache, DirectClient: direct}
	clusterRequest := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}
	topicRequest := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(topic)}
	for range 2 {
		result, err := clusterReconciler.Reconcile(ctx, clusterRequest)
		require.NoError(t, err)
		require.Positive(t, result.RequeueAfter, "cluster teardown must wait for topic removal")
		require.NoError(t, direct.Get(ctx, clusterRequest.NamespacedName, cluster))
		require.Contains(t, cluster.Finalizers, clusterUsersFinalizer, "keep user credentials available while Kafka removes the topic")
		result, err = topicReconciler.Reconcile(ctx, topicRequest)
		require.NoError(t, err)
		require.Positive(t, result.RequeueAfter, "a delete response alone does not confirm topic removal")
		require.NoError(t, direct.Get(ctx, topicRequest.NamespacedName, topic))
	}

	_, err := topicReconciler.Reconcile(ctx, topicRequest)
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(direct.Get(ctx, topicRequest.NamespacedName, topic)))
	_, err = clusterReconciler.Reconcile(ctx, clusterRequest)
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(direct.Get(ctx, clusterRequest.NamespacedName, cluster)))
	require.Equal(t, []string{"delete", "delete", "probe", "delete", "probe"}, calls)
}
