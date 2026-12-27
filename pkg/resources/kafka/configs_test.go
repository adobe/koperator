// Copyright © 2020 Cisco Systems, Inc. and/or its affiliates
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

package kafka

import (
	"context"
	"maps"
	"slices"
	"testing"

	"emperror.dev/errors"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	"github.com/banzaicloud/koperator/pkg/util/kafka"
	properties "github.com/banzaicloud/koperator/properties/pkg"
)

// configKafka answers each DescribePerBrokerConfig with the next value of the only config that the test sets.
type configKafka struct {
	kafkaclient.KafkaClient
	values []string
}

func (k *configKafka) NewFromCluster(client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
	return k, func() {}, nil
}

func (k *configKafka) DescribePerBrokerConfig(int32, []string) ([]kafkaclient.ConfigEntry, error) {
	value := k.values[0]
	k.values = k.values[1:]
	return []kafkaclient.ConfigEntry{{Name: "config1", Value: value}}, nil
}

func (k *configKafka) AlterPerBrokerConfig(int32, map[string]*string, bool) error { return nil }

func TestReconcilePerBrokerDynamicConfigReturnsStatusWriteFailure(t *testing.T) {
	testCases := []struct {
		name   string
		state  v1beta1.PerBrokerConfigurationState
		values []string
	}{
		{name: "marking out of sync", state: v1beta1.PerBrokerConfigInSync, values: []string{"old"}},
		{name: "marking in sync after an update", state: v1beta1.PerBrokerConfigOutOfSync, values: []string{"old", "new"}},
		{name: "marking in sync without an update", state: v1beta1.PerBrokerConfigOutOfSync, values: []string{"new"}},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			cluster := &v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka"},
				Status: v1beta1.KafkaClusterStatus{BrokersState: map[string]v1beta1.BrokerState{
					"0": {PerBrokerConfigurationState: testCase.state},
				}},
			}
			writeErr := errors.New("status write failed")
			c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithStatusSubresource(cluster).WithObjects(cluster).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
						return writeErr
					},
				}).Build()
			r := New(c, c, cluster, &configKafka{values: testCase.values})

			err := r.reconcilePerBrokerDynamicConfig(0, &v1beta1.BrokerConfig{Config: "config1=new"},
				&corev1.ConfigMap{Data: map[string]string{kafka.ConfigPropertyName: ""}}, logr.Discard())

			require.ErrorIs(t, err, writeErr)
		})
	}
}

// brokerConfigKafka records the per-broker config that is written.
type brokerConfigKafka struct {
	kafkaclient.KafkaClient
	written map[string]*string
}

func (k *brokerConfigKafka) NewFromCluster(client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
	return k, func() {}, nil
}

func (k *brokerConfigKafka) DescribePerBrokerConfig(int32, []string) ([]kafkaclient.ConfigEntry, error) {
	if k.written == nil {
		return []kafkaclient.ConfigEntry{{Name: "max.connections", Value: "1"}}, nil
	}
	return nil, nil
}

func (k *brokerConfigKafka) AlterPerBrokerConfig(_ int32, config map[string]*string, _ bool) error {
	k.written = config
	return nil
}

func TestReconcilePerBrokerDynamicConfigAdvertisedListeners(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		node    string
		written []string
	}{
		{"ZooKeeper", "broker.id=0", []string{"max.connections", "listeners", "advertised.listeners"}},
		{"KRaft", "node.id=0\nprocess.roles=broker", []string{"max.connections", "listeners"}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			cluster := &v1beta1.KafkaCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka"},
				Status: v1beta1.KafkaClusterStatus{BrokersState: map[string]v1beta1.BrokerState{
					"0": {PerBrokerConfigurationState: v1beta1.PerBrokerConfigOutOfSync},
				}},
			}
			c := fake.NewClientBuilder().WithScheme(newKafkaTestScheme(t)).WithStatusSubresource(cluster).WithObjects(cluster).Build()
			kClient := &brokerConfigKafka{}

			err := New(c, c, cluster, kClient).reconcilePerBrokerDynamicConfig(0, &v1beta1.BrokerConfig{Config: "max.connections=2"},
				&corev1.ConfigMap{Data: map[string]string{kafka.ConfigPropertyName: testCase.node +
					"\nlisteners=INTERNAL://:29092\nadvertised.listeners=INTERNAL://kafka-0:29092"}}, logr.Discard())

			require.NoError(t, err)
			require.ElementsMatch(t, testCase.written, slices.Collect(maps.Keys(kClient.written)))
		})
	}
}

// clusterConfigKafka records the cluster-wide config that is written.
type clusterConfigKafka struct {
	kafkaclient.KafkaClient
	current  []kafkaclient.ConfigEntry
	elr      bool
	elrErr   error
	elrCalls int
	written  map[string]string
}

func (k *clusterConfigKafka) NewFromCluster(client.Client, *v1beta1.KafkaCluster) (kafkaclient.KafkaClient, func(), error) {
	return k, func() {}, nil
}

func (k *clusterConfigKafka) DescribeClusterWideConfig() ([]kafkaclient.ConfigEntry, error) {
	return k.current, nil
}

func (k *clusterConfigKafka) IsELREnabled() (bool, error) {
	k.elrCalls++
	return k.elr, k.elrErr
}

func (k *clusterConfigKafka) AlterClusterWideConfig(config map[string]*string, validateOnly bool) error {
	if validateOnly {
		return nil
	}
	k.written = make(map[string]string, len(config))
	for name, value := range config {
		k.written[name] = *value
	}
	return nil
}

func TestReconcileClusterWideDynamicConfigMinInsyncReplicas(t *testing.T) {
	minInsyncReplicas := kafkaclient.ConfigEntry{Name: "min.insync.replicas", Value: "2"}
	maxConnections := kafkaclient.ConfigEntry{Name: "max.connections", Value: "10"}
	elrErr := errors.New("no answer")
	testCases := []struct {
		name     string
		kRaft    bool
		elr      bool
		elrErr   error
		current  []kafkaclient.ConfigEntry
		desired  string
		written  map[string]string // nil means that nothing is written
		elrCalls int
	}{
		{name: "ZooKeeper removes it and does not ask for ELR", current: []kafkaclient.ConfigEntry{minInsyncReplicas},
			written: map[string]string{}},
		{name: "KRaft without ELR removes it", kRaft: true, current: []kafkaclient.ConfigEntry{minInsyncReplicas},
			written: map[string]string{}, elrCalls: 1},
		{name: "ELR keeps it", kRaft: true, elr: true, current: []kafkaclient.ConfigEntry{minInsyncReplicas}, elrCalls: 1},
		{name: "ELR keeps it when another setting changes", kRaft: true, elr: true,
			current: []kafkaclient.ConfigEntry{minInsyncReplicas, maxConnections}, desired: "max.connections=20",
			written: map[string]string{"min.insync.replicas": "2", "max.connections": "20"}, elrCalls: 1},
		{name: "the spec wins over ELR", kRaft: true, elr: true, current: []kafkaclient.ConfigEntry{minInsyncReplicas},
			desired: "min.insync.replicas=1", written: map[string]string{"min.insync.replicas": "1"}},
		{name: "KRaft does not ask for ELR when Kafka does not have it", kRaft: true, elr: true,
			current: []kafkaclient.ConfigEntry{maxConnections}, written: map[string]string{}},
		{name: "nothing is written when ELR is unknown", kRaft: true, elrErr: elrErr,
			current: []kafkaclient.ConfigEntry{minInsyncReplicas}, elrCalls: 1},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			cluster := &v1beta1.KafkaCluster{Spec: v1beta1.KafkaClusterSpec{
				KRaftMode: testCase.kRaft, ClusterWideConfig: testCase.desired,
			}}
			kClient := &clusterConfigKafka{current: testCase.current, elr: testCase.elr, elrErr: testCase.elrErr}

			err := New(nil, nil, cluster, kClient).reconcileClusterWideDynamicConfig()

			require.ErrorIs(t, err, testCase.elrErr)
			require.Equal(t, testCase.written, kClient.written)
			require.Equal(t, testCase.elrCalls, kClient.elrCalls)
		})
	}
}

func TestCollectNonIdenticalConfigsFromResponse(t *testing.T) {
	testCases := []struct {
		Description  string
		Response     []kafkaclient.ConfigEntry
		BrokerConfig string
		Result       bool
	}{
		{
			Description: "matching configs",
			Response: []kafkaclient.ConfigEntry{
				{
					Name:  "config1",
					Value: "value1",
				},
				{
					Name:  "config2",
					Value: "value2",
				},
			},
			BrokerConfig: `config1=value1
config2=value2
`,
			Result: false,
		},
		{
			Description: "if a config is deleted, do not update the broker",
			Response: []kafkaclient.ConfigEntry{
				{
					Name:  "config1",
					Value: "value1",
				},
				{
					Name:  "config2",
					Value: "value2",
				},
				{
					Name:  "config3",
					Value: "value3",
				},
			},
			BrokerConfig: `config1=value1
config2=value2
`,
			Result: false,
		},
		{
			Description: "config value updated",
			Response: []kafkaclient.ConfigEntry{
				{
					Name:  "config1",
					Value: "value1",
				},
				{
					Name:  "config2",
					Value: "value2",
				},
			},
			BrokerConfig: `config1=value1
config2=value3
`,
			Result: true,
		},
	}
	for _, testCase := range testCases {
		brokerConf, err := properties.NewFromString(testCase.BrokerConfig)
		if err != nil {
			t.Errorf("failed parsing Properties from string: %v\n", testCase.BrokerConfig)
		}
		if shouldUpdatePerBrokerConfig(testCase.Response, brokerConf) != testCase.Result {
			t.Errorf("wrong result generated by test case: %s", testCase.Description)
		}
	}
}
