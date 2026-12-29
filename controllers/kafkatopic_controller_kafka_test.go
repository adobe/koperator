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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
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

	for _, tt := range []struct {
		name        string
		manager     string
		noFinalizer bool
		liveCluster bool
		liveTopic   bool
		zooKeeper   bool
		orphan      bool
		brokerReady bool
		wantBroker  bool
	}{
		{name: "managed during KRaft teardown"},
		{name: "managed during KRaft orphan teardown", orphan: true},
		{name: "unmanaged with stale operator finalizer", manager: "other", liveCluster: true},
		{name: "managed without operator finalizer", noFinalizer: true, liveCluster: true},
		{name: "managed on a live KRaft cluster", liveCluster: true, wantBroker: true},
		{name: "managed during ZooKeeper teardown with an unavailable broker", zooKeeper: true, wantBroker: true},
		{name: "waiting for deletion during teardown", liveTopic: true},
		{name: "unmanaged waiting for deletion during teardown", manager: "other", liveTopic: true},
		{name: "managed on live cluster with unreachable broker", liveCluster: true, liveTopic: true, wantBroker: true},
		{name: "unmanaged on live cluster with unreachable broker", manager: "other", liveCluster: true, liveTopic: true, wantBroker: true},
		{name: "new managed on live cluster with unreachable broker", noFinalizer: true, liveCluster: true, liveTopic: true, wantBroker: true},
		{name: "new managed on live ZooKeeper cluster with unreachable broker", noFinalizer: true, liveCluster: true, liveTopic: true, zooKeeper: true, wantBroker: true},
		{name: "new managed waiting for deletion during teardown", noFinalizer: true, liveTopic: true},
		{name: "live managed during ZooKeeper teardown", noFinalizer: true, liveTopic: true, zooKeeper: true, wantBroker: true},
		{name: "new unmanaged on live cluster", manager: "other", noFinalizer: true, liveCluster: true, liveTopic: true, brokerReady: true, wantBroker: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			var connected bool
			SetNewKafkaFromCluster(func(context.Context, client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
				connected = true
				if tt.brokerReady {
					return &teardownKafkaClient{}, func() {}, nil
				}
				return nil, nil, brokerUnavailable
			})

			cluster := deletingSplitCluster()
			cluster.Spec.KRaftMode = !tt.zooKeeper
			if tt.liveCluster {
				cluster.DeletionTimestamp = nil
			}
			if tt.orphan {
				cluster.Finalizers = append(cluster.Finalizers, metav1.FinalizerOrphanDependents)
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
			r := &KafkaTopicReconciler{Client: cached, DirectClient: kube}

			key := client.ObjectKeyFromObject(topic)
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, kube.Get(ctx, key, topic))
			require.Equal(t, tt.wantBroker, connected)
			if tt.wantBroker && !tt.brokerReady {
				require.ErrorIs(t, err, brokerUnavailable)
			} else {
				require.NoError(t, err)
			}
			if !tt.noFinalizer && (tt.wantBroker || tt.liveTopic) {
				require.Equal(t, []string{holdFinalizer, topicFinalizer}, topic.Finalizers)
			} else {
				require.Equal(t, []string{holdFinalizer}, topic.Finalizers)
			}
			if tt.liveTopic {
				if !tt.liveCluster && !tt.zooKeeper {
					require.Empty(t, topic.Status.ManagedBy)
				}
				if tt.manager == "" && !tt.zooKeeper {
					require.Equal(t, clusterLabelString(cluster), topic.Labels[clusterRefLabel])
				} else {
					require.NotContains(t, topic.Labels, clusterRefLabel)
				}
			}
		})
	}
}

func TestKafkaTopicZooKeeperTeardownDeletesTopicThroughKafka(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*v1beta1.KafkaCluster)
	}{
		{
			name: "zookeeper mode",
			configure: func(cluster *v1beta1.KafkaCluster) {
				cluster.Spec.KRaftMode = false
			},
		},
		{
			name: "kraft mode with zkAddresses",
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
			now := metav1.Now()
			topic := &v1alpha1.KafkaTopic{
				ObjectMeta: metav1.ObjectMeta{
					Name: "topic", Namespace: cluster.Namespace,
					DeletionTimestamp: &now,
					Finalizers:        []string{topicFinalizer, "test.example/hold"},
					Labels:            map[string]string{clusterRefLabel: clusterLabelString(cluster)},
				},
				Spec: v1alpha1.KafkaTopicSpec{
					Name: "topic", Partitions: 1, ReplicationFactor: 1,
					ClusterRef: v1alpha1.ClusterReference{Name: cluster.Name},
				},
			}
			direct := teardownClient(t, cluster, interceptor.Funcs{}, topic)
			deleteErr := errors.New("kafka rejected topic delete")
			var calls []string
			var deleteAttempts int
			broker := &teardownKafkaClient{
				getTopic: func(name string) (*kafkaclient.TopicDetail, error) {
					require.Equal(t, topic.Spec.Name, name)
					calls = append(calls, "get")
					return &kafkaclient.TopicDetail{NumPartitions: 1, ReplicationFactor: 1}, nil
				},
				deleteTopic: func(name string) error {
					require.Equal(t, topic.Spec.Name, name)
					calls = append(calls, "delete")
					deleteAttempts++
					if deleteAttempts == 1 {
						return deleteErr
					}
					return nil
				},
			}
			original := newKafkaFromCluster
			t.Cleanup(func() { SetNewKafkaFromCluster(original) })
			SetNewKafkaFromCluster(func(context.Context, client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
				return broker, func() {}, nil
			})

			r := KafkaTopicReconciler{Client: teardownCacheWithLiveCluster(direct), DirectClient: direct}
			key := client.ObjectKeyFromObject(topic)
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.ErrorIs(t, err, deleteErr)
			require.NoError(t, direct.Get(ctx, key, topic))
			require.Equal(t, []string{topicFinalizer, "test.example/hold"}, topic.Finalizers)
			require.Equal(t, []string{"get", "delete"}, calls)

			_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			require.NoError(t, direct.Get(ctx, key, topic))
			require.Equal(t, []string{"test.example/hold"}, topic.Finalizers)
			require.Equal(t, []string{"get", "delete", "get", "delete"}, calls)
		})
	}
}

func liveClusterWithTopic() (*v1beta1.KafkaCluster, *v1alpha1.KafkaTopic) {
	cluster := deletingSplitCluster()
	cluster.DeletionTimestamp, cluster.Finalizers = nil, nil
	return cluster, &v1alpha1.KafkaTopic{
		ObjectMeta: metav1.ObjectMeta{Name: "topic", Namespace: cluster.Namespace},
		Spec: v1alpha1.KafkaTopicSpec{
			Name: "topic", Partitions: 1, ReplicationFactor: 1,
			ClusterRef: v1alpha1.ClusterReference{Name: cluster.Name},
		},
	}
}

// The operator does not touch the topic, but the status says who manages it.
func TestKafkaTopicOfAnotherManager(t *testing.T) {
	original := newKafkaFromCluster
	t.Cleanup(func() { SetNewKafkaFromCluster(original) })
	cluster, topic := liveClusterWithTopic()
	topic.Annotations = map[string]string{webhooks.TopicManagedByAnnotationKey: "other"}
	kube := teardownClient(t, cluster, interceptor.Funcs{}, topic)
	SetNewKafkaFromCluster(func(context.Context, client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
		return &teardownKafkaClient{getTopic: func(string) (*kafkaclient.TopicDetail, error) {
			t.Error("the topic was read from Kafka")
			return nil, nil
		}}, func() {}, nil
	})

	r := KafkaTopicReconciler{Client: kube, DirectClient: kube}
	key := client.ObjectKeyFromObject(topic)
	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	require.NoError(t, kube.Get(t.Context(), key, topic))
	require.Equal(t, "other", topic.Status.ManagedBy)
	require.Empty(t, topic.Status.State)
	require.Empty(t, topic.Finalizers)
}

func TestKafkaTopicMetadataOrderOnCreate(t *testing.T) {
	original := newKafkaFromCluster
	t.Cleanup(func() { SetNewKafkaFromCluster(original) })
	for _, tc := range []struct {
		name              string
		configure         func(*v1beta1.KafkaCluster)
		wantLabelOnCreate bool
	}{
		{
			name:              "KRaft-only",
			configure:         func(*v1beta1.KafkaCluster) {},
			wantLabelOnCreate: true,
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
			cluster, topic := liveClusterWithTopic()
			tc.configure(cluster)
			kube := teardownClient(t, cluster, interceptor.Funcs{}, topic)

			key := client.ObjectKeyFromObject(topic)
			var sawCreate bool
			broker := &teardownKafkaClient{
				getTopic: func(string) (*kafkaclient.TopicDetail, error) {
					return nil, nil
				},
				createTopic: func(*kafkaclient.CreateTopicOptions) error {
					sawCreate = true
					stored := &v1alpha1.KafkaTopic{}
					require.NoError(t, kube.Get(ctx, key, stored))
					if tc.wantLabelOnCreate {
						require.Equal(t, clusterLabelString(cluster), stored.Labels[clusterRefLabel])
					} else {
						require.NotContains(t, stored.Labels, clusterRefLabel)
					}
					require.NotContains(t, stored.Finalizers, topicFinalizer)
					return nil
				},
			}
			SetNewKafkaFromCluster(func(context.Context, client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
				return broker, func() {}, nil
			})

			r := KafkaTopicReconciler{Client: kube, DirectClient: kube}
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			require.True(t, sawCreate)
			require.NoError(t, kube.Get(ctx, key, topic))
			require.Equal(t, clusterLabelString(cluster), topic.Labels[clusterRefLabel])
			require.Contains(t, topic.Finalizers, topicFinalizer)
			require.Equal(t, v1alpha1.TopicStateCreated, topic.Status.State)
			require.Equal(t, webhooks.TopicManagedByKoperatorAnnotationValue, topic.Status.ManagedBy)
		})
	}
}

func TestKafkaTopicFailedSetupLeavesNoFinalizer(t *testing.T) {
	original := newKafkaFromCluster
	t.Cleanup(func() { SetNewKafkaFromCluster(original) })
	setupErr := errors.New("kafka rejected setup")
	for _, tc := range []struct {
		name   string
		broker *teardownKafkaClient
	}{
		{
			name: "CreateTopic fails",
			broker: &teardownKafkaClient{
				getTopic: func(string) (*kafkaclient.TopicDetail, error) { return nil, nil },
				createTopic: func(*kafkaclient.CreateTopicOptions) error {
					return setupErr
				},
			},
		},
		{
			name: "EnsurePartitionCount fails",
			broker: &teardownKafkaClient{
				getTopic: func(string) (*kafkaclient.TopicDetail, error) {
					return &kafkaclient.TopicDetail{NumPartitions: 1, ReplicationFactor: 1}, nil
				},
				ensurePartitionCount: func(string, int32) (bool, error) {
					return false, setupErr
				},
			},
		},
		{
			name: "EnsureTopicConfig fails",
			broker: &teardownKafkaClient{
				getTopic: func(string) (*kafkaclient.TopicDetail, error) {
					return &kafkaclient.TopicDetail{NumPartitions: 1, ReplicationFactor: 1}, nil
				},
				ensurePartitionCount: func(string, int32) (bool, error) {
					return false, nil
				},
				ensureTopicConfig: func(string, map[string]*string) error {
					return setupErr
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cluster, topic := liveClusterWithTopic()
			kube := teardownClient(t, cluster, interceptor.Funcs{}, topic)
			SetNewKafkaFromCluster(func(context.Context, client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
				return tc.broker, func() {}, nil
			})

			r := KafkaTopicReconciler{Client: kube, DirectClient: kube}
			key := client.ObjectKeyFromObject(topic)
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.ErrorIs(t, err, setupErr)
			require.NoError(t, kube.Get(ctx, key, topic))
			require.NotContains(t, topic.Finalizers, topicFinalizer)
		})
	}
}

func TestKafkaTopicDeletionHandlesMissingOrUnreadableCluster(t *testing.T) {
	for _, lookupErr := range []error{nil, assert.AnError} {
		name := "cluster not found"
		if lookupErr != nil {
			name = "cluster lookup error"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			cluster := deletingSplitCluster()
			now := metav1.Now()
			topic := &v1alpha1.KafkaTopic{
				ObjectMeta: metav1.ObjectMeta{
					Name: "topic", Namespace: cluster.Namespace,
					DeletionTimestamp: &now,
					Finalizers:        []string{topicFinalizer, "test.example/hold"},
				},
				Spec: v1alpha1.KafkaTopicSpec{
					Name: "topic", Partitions: 1, ReplicationFactor: 1,
					ClusterRef: v1alpha1.ClusterReference{Name: "missing-cluster"},
				},
			}
			direct := teardownClient(t, cluster, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*v1beta1.KafkaCluster); ok && lookupErr != nil {
						return lookupErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}, topic)

			r := KafkaTopicReconciler{Client: direct, DirectClient: direct}
			key := client.ObjectKeyFromObject(topic)
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, direct.Get(ctx, key, topic))
			if lookupErr != nil {
				require.ErrorIs(t, err, lookupErr)
				require.Contains(t, topic.Finalizers, topicFinalizer)
			} else {
				require.NoError(t, err)
				require.Equal(t, []string{"test.example/hold"}, topic.Finalizers)
			}
		})
	}
}

func TestKafkaTopicDeletionRespectsWatchedNamespaces(t *testing.T) {
	brokerUnavailable := errors.New("broker unavailable")
	original := newKafkaFromCluster
	t.Cleanup(func() { SetNewKafkaFromCluster(original) })
	SetNewKafkaFromCluster(func(context.Context, client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
		return nil, nil, brokerUnavailable
	})

	for _, tc := range []struct {
		name       string
		namespaces []string
		wantBroker bool
	}{
		{name: "cluster outside watched namespaces skips Kafka", namespaces: []string{"watched"}, wantBroker: false},
		{name: "empty watched namespaces watches all namespaces", namespaces: nil, wantBroker: true},
		{name: "a blank watched namespace watches all namespaces", namespaces: []string{"watched", ""}, wantBroker: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cluster := deletingSplitCluster()
			cluster.Namespace = "unwatched"
			cluster.DeletionTimestamp = nil
			now := metav1.Now()
			topic := &v1alpha1.KafkaTopic{
				ObjectMeta: metav1.ObjectMeta{
					Name: "topic", Namespace: "watched",
					DeletionTimestamp: &now,
					Finalizers:        []string{topicFinalizer, "test.example/hold"},
				},
				Spec: v1alpha1.KafkaTopicSpec{
					Name:       "topic",
					ClusterRef: v1alpha1.ClusterReference{Name: cluster.Name, Namespace: cluster.Namespace},
				},
			}
			var clusterReads int
			kube := teardownClient(t, cluster, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*v1beta1.KafkaCluster); ok && key == client.ObjectKeyFromObject(cluster) {
						clusterReads++
						if !tc.wantBroker {
							return apiErrors.NewForbidden(v1beta1.GroupVersion.WithResource("kafkaclusters").GroupResource(), key.Name, errors.New("cluster read forbidden"))
						}
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}, topic)
			r := KafkaTopicReconciler{Client: kube, DirectClient: kube, Namespaces: tc.namespaces}
			key := client.ObjectKeyFromObject(topic)
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, kube.Get(ctx, key, topic))
			if tc.wantBroker {
				require.Equal(t, 1, clusterReads)
				require.ErrorIs(t, err, brokerUnavailable)
				require.Contains(t, topic.Finalizers, topicFinalizer)
			} else {
				require.Zero(t, clusterReads)
				require.NoError(t, err)
				require.Equal(t, []string{"test.example/hold"}, topic.Finalizers)
			}
		})
	}
}

func TestKafkaTopicRequeuesDuringKRaftTeardownAndCreatesOnReplacement(t *testing.T) {
	ctx := t.Context()
	original := newKafkaFromCluster
	t.Cleanup(func() { SetNewKafkaFromCluster(original) })

	var connected, created int
	broker := &teardownKafkaClient{
		getTopic: func(string) (*kafkaclient.TopicDetail, error) { return nil, nil },
		createTopic: func(opts *kafkaclient.CreateTopicOptions) error {
			created++
			require.Equal(t, "topic", opts.Name)
			return nil
		},
	}
	SetNewKafkaFromCluster(func(context.Context, client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
		connected++
		return broker, func() {}, nil
	})

	cluster := deletingSplitCluster()
	topic := &v1alpha1.KafkaTopic{
		ObjectMeta: metav1.ObjectMeta{
			Name: "topic", Namespace: cluster.Namespace,
		},
		Spec: v1alpha1.KafkaTopicSpec{
			Name: "topic", Partitions: 1, ReplicationFactor: 1,
			ClusterRef: v1alpha1.ClusterReference{Name: cluster.Name},
		},
	}
	kube := teardownClient(t, cluster, interceptor.Funcs{}, topic)
	r := KafkaTopicReconciler{Client: kube, DirectClient: kube}
	key := client.ObjectKeyFromObject(topic)

	// Pass 1: deleting KRaft-only cluster requeues without contacting Kafka.
	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter)
	require.Zero(t, connected)

	// Replace the deleting cluster with a live cluster of the same name.
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	cluster.Finalizers = nil
	require.NoError(t, kube.Update(ctx, cluster))
	replacement := &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: cluster.Name, Namespace: cluster.Namespace, UID: "replacement-uid",
		},
		Spec: v1beta1.KafkaClusterSpec{KRaftMode: true},
	}
	require.NoError(t, kube.Create(ctx, replacement))

	// Pass 2: reconciles against the replacement cluster and creates the topic.
	result, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
	require.Equal(t, 1, connected)
	require.Equal(t, 1, created)
	require.NoError(t, kube.Get(ctx, key, topic))
	require.Contains(t, topic.Finalizers, topicFinalizer)
	require.Equal(t, v1alpha1.TopicStateCreated, topic.Status.State)
}
