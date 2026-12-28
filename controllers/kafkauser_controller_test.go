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
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kmsg"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/banzaicloud/koperator/api/v1alpha1"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	"github.com/banzaicloud/koperator/pkg/util"
)

type kafkaUserTest struct {
	client.Client
	kafka *kfake.Cluster
	user  *v1alpha1.KafkaUser
}

func newKafkaUserTest(t *testing.T, funcs interceptor.Funcs, grants ...v1alpha1.UserTopicGrant) *kafkaUserTest {
	t.Helper()
	kafka := kfake.MustCluster(kfake.NumBrokers(1))
	t.Cleanup(kafka.Close)
	original := newKafkaFromCluster
	t.Cleanup(func() { SetNewKafkaFromCluster(original) })
	SetNewKafkaFromCluster(func(ctx context.Context, _ client.Client, _ *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
		broker := kafkaclient.New(&kafkaclient.KafkaConfig{BrokerURI: kafka.ListenAddrs()[0]})
		return broker, func() { _ = broker.Close() }, broker.Open(ctx)
	})

	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, v1beta1.AddToScheme(scheme))
	user := &v1alpha1.KafkaUser{
		ObjectMeta: metav1.ObjectMeta{Name: "user", Namespace: "kafka", UID: "user"},
		Spec: v1alpha1.KafkaUserSpec{
			ClusterRef: v1alpha1.ClusterReference{Name: "kafka"}, CreateCert: util.BoolPointer(false), TopicGrants: grants,
		},
	}
	cluster := &v1beta1.KafkaCluster{ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka"}}
	return &kafkaUserTest{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, user).WithStatusSubresource(user).
			WithInterceptorFuncs(funcs).Build(),
		kafka: kafka, user: user,
	}
}

func (k *kafkaUserTest) reconcile(t *testing.T) error {
	t.Helper()
	_, err := (&KafkaUserReconciler{Client: k.Client}).Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(k.user)})
	return err
}

func (k *kafkaUserTest) setGrants(t *testing.T, grants ...v1alpha1.UserTopicGrant) {
	t.Helper()
	require.NoError(t, k.Get(t.Context(), client.ObjectKeyFromObject(k.user), k.user))
	k.user.Spec.TopicGrants = grants
	require.NoError(t, k.Update(t.Context(), k.user))
}

// topics returns the topics for which Kafka has ACLs.
func (k *kafkaUserTest) topics(t *testing.T) []string {
	t.Helper()
	broker := kafkaclient.New(&kafkaclient.KafkaConfig{BrokerURI: k.kafka.ListenAddrs()[0]})
	require.NoError(t, broker.Open(t.Context()))
	defer func() { require.NoError(t, broker.Close()) }()
	// The filter of ListUserACLs matches nothing in kfake.
	k.kafka.ControlKey(int16(kmsg.DescribeACLs), func(req kmsg.Request) (kmsg.Response, error, bool) {
		filter := req.(*kmsg.DescribeACLsRequest)
		filter.ResourceType, filter.ResourcePatternType = kmsg.ACLResourceTypeTopic, kmsg.ACLResourcePatternTypeAny
		filter.Operation, filter.PermissionType = kmsg.ACLOperationAny, kmsg.ACLPermissionTypeAny
		return nil, nil, false
	})
	acls, err := broker.ListUserACLs()
	require.NoError(t, err)
	var topics []string
	for _, acl := range acls {
		topics = append(topics, acl.ResourceName)
	}
	slices.Sort(topics)
	return slices.Compact(topics)
}

func readGrant(topic string, pattern v1alpha1.KafkaPatternType) v1alpha1.UserTopicGrant {
	return v1alpha1.UserTopicGrant{TopicName: topic, AccessType: v1alpha1.KafkaAccessTypeRead, PatternType: pattern}
}

func TestKafkaUserRemovedGrantAfterFailedReconcile(t *testing.T) {
	// Kafka refuses the pattern type "any".
	refused := readGrant("refused", v1alpha1.KafkaPatternTypeAny)
	k := newKafkaUserTest(t, interceptor.Funcs{}, readGrant("removed", ""), refused)
	require.ErrorIs(t, k.reconcile(t), kerr.InvalidRequest)
	require.Equal(t, []string{"removed"}, k.topics(t))

	k.setGrants(t, readGrant("kept", ""))
	require.NoError(t, k.reconcile(t))
	require.Equal(t, []string{"kept"}, k.topics(t))
}

func TestKafkaUserRemovedGrantAfterStatusConflict(t *testing.T) {
	conflict := false
	k := newKafkaUserTest(t, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			// The final status write, after the ACLs exist.
			if conflict && obj.(*v1alpha1.KafkaUser).Status.State == v1alpha1.UserStateCreated {
				return apierrors.NewConflict(v1alpha1.GroupVersion.WithResource("kafkausers").GroupResource(), obj.GetName(), errors.New("changed"))
			}
			return c.SubResource(name).Update(ctx, obj, opts...)
		},
	}, readGrant("removed", ""))
	conflict = true
	require.True(t, apierrors.IsConflict(k.reconcile(t)))
	conflict = false

	k.setGrants(t)
	require.NoError(t, k.reconcile(t))
	require.Empty(t, k.topics(t))
}

func TestKafkaUserRefusedGrantDoesNotKeepRemovedGrant(t *testing.T) {
	k := newKafkaUserTest(t, interceptor.Funcs{}, readGrant("removed", ""))
	require.NoError(t, k.reconcile(t))
	require.Equal(t, []string{"removed"}, k.topics(t))

	k.setGrants(t, readGrant("refused", v1alpha1.KafkaPatternTypeAny))
	require.ErrorIs(t, k.reconcile(t), kerr.InvalidRequest)
	require.Empty(t, k.topics(t))
}

func TestKafkaUserWithoutAuthorizer(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*testing.T, *kafkaUserTest)
		check  func(*testing.T, *kafkaUserTest)
	}{
		{
			name:   "delete the user",
			change: func(t *testing.T, k *kafkaUserTest) { require.NoError(t, k.Delete(t.Context(), k.user)) },
			check: func(t *testing.T, k *kafkaUserTest) {
				require.True(t, apierrors.IsNotFound(k.Get(t.Context(), client.ObjectKeyFromObject(k.user), k.user)))
			},
		},
		{
			name:   "remove the grants",
			change: func(t *testing.T, k *kafkaUserTest) { k.setGrants(t) },
			check: func(t *testing.T, k *kafkaUserTest) {
				require.NoError(t, k.Get(t.Context(), client.ObjectKeyFromObject(k.user), k.user))
				require.Equal(t, v1alpha1.KafkaUserStatus{State: v1alpha1.UserStateCreated}, k.user.Status)
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKafkaUserTest(t, interceptor.Funcs{}, readGrant("topic", ""))
			k.kafka.ControlKey(int16(kmsg.CreateACLs), func(req kmsg.Request) (kmsg.Response, error, bool) {
				k.kafka.KeepControl()
				resp := req.ResponseKind().(*kmsg.CreateACLsResponse)
				for range req.(*kmsg.CreateACLsRequest).Creations {
					resp.Results = append(resp.Results, kmsg.CreateACLsResponseResult{ErrorCode: kerr.SecurityDisabled.Code})
				}
				return resp, nil, true
			})
			k.kafka.ControlKey(int16(kmsg.DeleteACLs), func(req kmsg.Request) (kmsg.Response, error, bool) {
				k.kafka.KeepControl()
				resp := req.ResponseKind().(*kmsg.DeleteACLsResponse)
				for range req.(*kmsg.DeleteACLsRequest).Filters {
					resp.Results = append(resp.Results, kmsg.DeleteACLsResponseResult{ErrorCode: kerr.SecurityDisabled.Code})
				}
				return resp, nil, true
			})
			require.ErrorIs(t, k.reconcile(t), kerr.SecurityDisabled)
			tt.change(t, k)
			require.NoError(t, k.reconcile(t))
			tt.check(t, k)
		})
	}
}

func TestKafkaUserWaitsForAClusterThatCannotBeRead(t *testing.T) {
	unreadable := false
	k := newKafkaUserTest(t, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*v1beta1.KafkaCluster); ok && unreadable {
				return errors.New("unknown namespace for the cache")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}, readGrant("topic", ""))
	require.NoError(t, k.reconcile(t))
	require.NoError(t, k.Delete(t.Context(), k.user))

	unreadable = true
	require.Error(t, k.reconcile(t))
	require.NoError(t, k.Get(t.Context(), client.ObjectKeyFromObject(k.user), k.user))
	require.Equal(t, []string{"topic"}, k.topics(t))

	unreadable = false
	require.NoError(t, k.reconcile(t))
	require.True(t, apierrors.IsNotFound(k.Get(t.Context(), client.ObjectKeyFromObject(k.user), k.user)))
	require.Empty(t, k.topics(t))
}

func TestKafkaUserUnreachableKafkaDoesNotBlockDeletion(t *testing.T) {
	k := newKafkaUserTest(t, interceptor.Funcs{}, readGrant("topic", ""))
	unreachable := errors.New("unreachable")
	SetNewKafkaFromCluster(func(context.Context, client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
		return nil, nil, unreachable
	})
	require.ErrorIs(t, k.reconcile(t), unreachable)
	require.NoError(t, k.Delete(t.Context(), k.user))
	// No ACL was created, so no finalizer holds the user.
	require.True(t, apierrors.IsNotFound(k.Get(t.Context(), client.ObjectKeyFromObject(k.user), k.user)))
}
