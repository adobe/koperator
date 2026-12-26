// Copyright © 2019 Cisco Systems, Inc. and/or its affiliates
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
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kafkautils "github.com/banzaicloud/koperator/pkg/util/kafka"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/resources"
	mocks "github.com/banzaicloud/koperator/pkg/resources/kafka/mocks"
	properties "github.com/banzaicloud/koperator/properties/pkg"
)

func TestGetMountPathsFromBrokerConfigMap(t *testing.T) {
	tests := []struct {
		testName        string
		brokerConfigMap v1.ConfigMap
		expectedLogDirs []string
	}{
		{
			testName: "simple case",
			brokerConfigMap: v1.ConfigMap{
				Data: map[string]string{kafkautils.ConfigPropertyName: `inter.broker.listener.name=INTERNAL\nlistener.security.protocol.map=INTERNAL:PLAINTEXT,CONTROLLER:PLAINTEXT
listeners=INTERNAL://:29092,CONTROLLER://:29093
log.dirs=/kafka-logs3/kafka,/kafka-logs/kafka,/kafka-logs2/kafka,/kafka-logs4/kafka
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter\noffsets.topic.replication.factor=2
zookeeper.connect=zookeeper-server-client.zookeeper:2181/
`},
			},
			expectedLogDirs: []string{"/kafka-logs3/kafka", "/kafka-logs/kafka", "/kafka-logs2/kafka", "/kafka-logs4/kafka"},
		},
		{
			testName: "no old configs",
			brokerConfigMap: v1.ConfigMap{
				Data: map[string]string{},
			},
			expectedLogDirs: []string{},
		},
	}
	for _, test := range tests {
		logDirs, err := getMountPathsFromBrokerConfigMap(&test.brokerConfigMap)
		if err != nil {
			t.Errorf("err should be nil, got: %v", err)
		}
		if len(logDirs) != 0 && len(test.expectedLogDirs) != 0 {
			if !reflect.DeepEqual(logDirs, test.expectedLogDirs) {
				t.Errorf("expected: %s, got: %s", test.expectedLogDirs, logDirs)
			}
		}
	}
}

func TestGetEffectiveLogDirsMountPaths(t *testing.T) {
	tests := []struct {
		testName          string
		mountPathsOld     []string
		mountPathsNew     []string
		brokerID          string
		kafkaCluster      *v1beta1.KafkaCluster
		expectedEffective []string
	}{
		{
			testName:          "no broker state - effective is mountPathsNew only",
			mountPathsOld:     []string{"/kafka-logs/kafka", "/kafka-logs2/kafka"},
			mountPathsNew:     []string{"/kafka-logs/kafka"},
			brokerID:          "0",
			kafkaCluster:      nil,
			expectedEffective: []string{"/kafka-logs/kafka"},
		},
		{
			testName:          "nil VolumeStates - effective is mountPathsNew only",
			mountPathsOld:     []string{"/kafka-logs/kafka", "/kafka-logs2/kafka"},
			mountPathsNew:     []string{"/kafka-logs/kafka"},
			brokerID:          "0",
			kafkaCluster:      &v1beta1.KafkaCluster{Status: v1beta1.KafkaClusterStatus{BrokersState: map[string]v1beta1.BrokerState{"0": {GracefulActionState: v1beta1.GracefulActionState{VolumeStates: nil}}}}},
			expectedEffective: []string{"/kafka-logs/kafka"},
		},
		{
			testName:      "removed path with VolumeState in progress (GracefulDiskRemovalRequired) - path kept in effective",
			mountPathsOld: []string{"/kafka-logs/kafka", "/kafka-logs2/kafka"},
			mountPathsNew: []string{"/kafka-logs/kafka"},
			brokerID:      "0",
			kafkaCluster: &v1beta1.KafkaCluster{
				Status: v1beta1.KafkaClusterStatus{
					BrokersState: map[string]v1beta1.BrokerState{
						"0": {
							GracefulActionState: v1beta1.GracefulActionState{
								VolumeStates: map[string]v1beta1.VolumeState{
									"/kafka-logs2": {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRequired},
								},
							},
						},
					},
				},
			},
			expectedEffective: []string{"/kafka-logs/kafka", "/kafka-logs2/kafka"},
		},
		{
			testName:      "removed path with state not found - path not in effective",
			mountPathsOld: []string{"/kafka-logs/kafka", "/kafka-logs2/kafka"},
			mountPathsNew: []string{"/kafka-logs/kafka"},
			brokerID:      "0",
			kafkaCluster: &v1beta1.KafkaCluster{
				Status: v1beta1.KafkaClusterStatus{
					BrokersState: map[string]v1beta1.BrokerState{
						"0": {
							GracefulActionState: v1beta1.GracefulActionState{
								VolumeStates: map[string]v1beta1.VolumeState{},
							},
						},
					},
				},
			},
			expectedEffective: []string{"/kafka-logs/kafka"},
		},
		{
			testName:      "removed path with IsDiskRemovalSucceeded - kept in effective until the PVC is deleted",
			mountPathsOld: []string{"/kafka-logs/kafka", "/kafka-logs2/kafka"},
			mountPathsNew: []string{"/kafka-logs/kafka"},
			brokerID:      "0",
			kafkaCluster: &v1beta1.KafkaCluster{
				Status: v1beta1.KafkaClusterStatus{
					BrokersState: map[string]v1beta1.BrokerState{
						"0": {
							GracefulActionState: v1beta1.GracefulActionState{
								VolumeStates: map[string]v1beta1.VolumeState{
									"/kafka-logs2": {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalSucceeded},
								},
							},
						},
					},
				},
			},
			expectedEffective: []string{"/kafka-logs/kafka", "/kafka-logs2/kafka"},
		},
		{
			testName:      "removed path with IsDiskRebalance - path kept in effective",
			mountPathsOld: []string{"/kafka-logs/kafka", "/kafka-logs2/kafka"},
			mountPathsNew: []string{"/kafka-logs/kafka"},
			brokerID:      "0",
			kafkaCluster: &v1beta1.KafkaCluster{
				Status: v1beta1.KafkaClusterStatus{
					BrokersState: map[string]v1beta1.BrokerState{
						"0": {
							GracefulActionState: v1beta1.GracefulActionState{
								VolumeStates: map[string]v1beta1.VolumeState{
									"/kafka-logs2": {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceRequired},
								},
							},
						},
					},
				},
			},
			expectedEffective: []string{"/kafka-logs/kafka", "/kafka-logs2/kafka"},
		},
		{
			testName:      "removed path with disk removal completed with error - path kept in effective (unconfirmed success, avoid data loss)",
			mountPathsOld: []string{"/kafka-logs/kafka", "/kafka-logs2/kafka"},
			mountPathsNew: []string{"/kafka-logs/kafka"},
			brokerID:      "0",
			kafkaCluster: &v1beta1.KafkaCluster{
				Status: v1beta1.KafkaClusterStatus{
					BrokersState: map[string]v1beta1.BrokerState{
						"0": {
							GracefulActionState: v1beta1.GracefulActionState{
								VolumeStates: map[string]v1beta1.VolumeState{
									"/kafka-logs2": {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalCompletedWithError},
								},
							},
						},
					},
				},
			},
			expectedEffective: []string{"/kafka-logs/kafka", "/kafka-logs2/kafka"},
		},
		{
			testName:      "removed path with disk rebalance paused - path kept in effective (unconfirmed success, avoid data loss)",
			mountPathsOld: []string{"/kafka-logs/kafka", "/kafka-logs2/kafka"},
			mountPathsNew: []string{"/kafka-logs/kafka"},
			brokerID:      "0",
			kafkaCluster: &v1beta1.KafkaCluster{
				Status: v1beta1.KafkaClusterStatus{
					BrokersState: map[string]v1beta1.BrokerState{
						"0": {
							GracefulActionState: v1beta1.GracefulActionState{
								VolumeStates: map[string]v1beta1.VolumeState{
									"/kafka-logs2": {CruiseControlVolumeState: v1beta1.GracefulDiskRebalancePaused},
								},
							},
						},
					},
				},
			},
			expectedEffective: []string{"/kafka-logs/kafka", "/kafka-logs2/kafka"},
		},
		{
			testName:          "reordering existing paths in storageConfigs does not reorder log.dirs",
			mountPathsOld:     []string{"/kafka-logs/kafka", "/kafka-logs2/kafka", "/kafka-logs3/kafka"},
			mountPathsNew:     []string{"/kafka-logs3/kafka", "/kafka-logs/kafka", "/kafka-logs2/kafka"},
			brokerID:          "0",
			kafkaCluster:      nil,
			expectedEffective: []string{"/kafka-logs/kafka", "/kafka-logs2/kafka", "/kafka-logs3/kafka"},
		},
		{
			testName:          "newly added paths are appended at the end in their declared relative order",
			mountPathsOld:     []string{"/kafka-logs/kafka"},
			mountPathsNew:     []string{"/kafka-logs2/kafka", "/kafka-logs/kafka", "/kafka-logs3/kafka"},
			brokerID:          "0",
			kafkaCluster:      nil,
			expectedEffective: []string{"/kafka-logs/kafka", "/kafka-logs2/kafka", "/kafka-logs3/kafka"},
		},
		{
			testName:          "path with pending disk removal re-declared in a swapped position keeps its original position",
			mountPathsOld:     []string{"/kafka-logs/kafka", "/kafka-logs2/kafka"},
			mountPathsNew:     []string{"/kafka-logs2/kafka", "/kafka-logs/kafka"},
			brokerID:          "0",
			kafkaCluster:      nil,
			expectedEffective: []string{"/kafka-logs/kafka", "/kafka-logs2/kafka"},
		},
		{
			testName:          "path re-added after its removal was already confirmed is appended at the end, ignoring its declared position",
			mountPathsOld:     []string{"/kafka-logs2/kafka"},
			mountPathsNew:     []string{"/kafka-logs/kafka", "/kafka-logs2/kafka"},
			brokerID:          "0",
			kafkaCluster:      nil,
			expectedEffective: []string{"/kafka-logs2/kafka", "/kafka-logs/kafka"},
		},
		{
			testName:      "mixed: pending-removal path keeps its position while a confirmed-removed-then-readded path is appended at the end",
			mountPathsOld: []string{"/kafka-logs2/kafka", "/kafka-logs3/kafka"},
			mountPathsNew: []string{"/kafka-logs/kafka", "/kafka-logs2/kafka"},
			brokerID:      "0",
			kafkaCluster: &v1beta1.KafkaCluster{
				Status: v1beta1.KafkaClusterStatus{
					BrokersState: map[string]v1beta1.BrokerState{
						"0": {
							GracefulActionState: v1beta1.GracefulActionState{
								VolumeStates: map[string]v1beta1.VolumeState{
									"/kafka-logs3": {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRequired},
								},
							},
						},
					},
				},
			},
			expectedEffective: []string{"/kafka-logs2/kafka", "/kafka-logs3/kafka", "/kafka-logs/kafka"},
		},
	}
	for _, test := range tests {
		t.Run(test.testName, func(t *testing.T) {
			got := getEffectiveLogDirsMountPaths(test.mountPathsOld, test.mountPathsNew, test.brokerID, test.kafkaCluster)
			require.Equal(t, test.expectedEffective, got, "effective log dirs")
		})
	}
}

func TestGenerateBrokerConfig(t *testing.T) { //nolint funlen
	tests := []struct {
		testName                  string
		readOnlyConfig            string
		zkAddresses               []string
		zkPath                    string
		kubernetesClusterDomain   string
		clusterWideConfig         string
		perBrokerReadOnlyConfig   string
		perBrokerConfig           string
		advertisedListenerAddress string
		listenerType              string
		sslClientAuth             v1beta1.SSLClientAuthentication
		expectedConfig            string
		perBrokerStorageConfig    []v1beta1.StorageConfig
	}{
		{
			testName:                  "basicConfig",
			readOnlyConfig:            ``,
			zkAddresses:               []string{"example.zk:2181"},
			zkPath:                    ``,
			kubernetesClusterDomain:   ``,
			clusterWideConfig:         ``,
			perBrokerConfig:           ``,
			perBrokerReadOnlyConfig:   ``,
			advertisedListenerAddress: `kafka-0.kafka.svc.cluster.local:9092`,
			listenerType:              "plaintext",
			expectedConfig: `advertised.listeners=INTERNAL://kafka-0.kafka.svc.cluster.local:9092
broker.id=0
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
inter.broker.listener.name=INTERNAL
listener.security.protocol.map=INTERNAL:PLAINTEXT
listeners=INTERNAL://:9092
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
zookeeper.connect=example.zk:2181/`,
		},
		{
			testName:                  "basicConfigWithZKPath",
			readOnlyConfig:            ``,
			zkPath:                    `/kafka`,
			kubernetesClusterDomain:   ``,
			zkAddresses:               []string{"example.zk:2181"},
			clusterWideConfig:         ``,
			perBrokerConfig:           ``,
			perBrokerReadOnlyConfig:   ``,
			advertisedListenerAddress: `kafka-0.kafka.svc.cluster.local:9092`,
			listenerType:              "plaintext",
			expectedConfig: `advertised.listeners=INTERNAL://kafka-0.kafka.svc.cluster.local:9092
broker.id=0
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
inter.broker.listener.name=INTERNAL
listener.security.protocol.map=INTERNAL:PLAINTEXT
listeners=INTERNAL://:9092
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
zookeeper.connect=example.zk:2181/kafka`,
		},
		{
			testName:                  "basicConfigWithSimpleZkPath",
			readOnlyConfig:            ``,
			zkPath:                    `/`,
			kubernetesClusterDomain:   ``,
			zkAddresses:               []string{"example.zk:2181"},
			clusterWideConfig:         ``,
			perBrokerConfig:           ``,
			perBrokerReadOnlyConfig:   ``,
			advertisedListenerAddress: `kafka-0.kafka.svc.cluster.local:9092`,
			listenerType:              "plaintext",
			expectedConfig: `advertised.listeners=INTERNAL://kafka-0.kafka.svc.cluster.local:9092
broker.id=0
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
inter.broker.listener.name=INTERNAL
listener.security.protocol.map=INTERNAL:PLAINTEXT
listeners=INTERNAL://:9092
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
zookeeper.connect=example.zk:2181/`,
		},
		{
			testName:                  "basicConfigWithMultipleZKAddressAndPath",
			readOnlyConfig:            ``,
			zkPath:                    `/kafka`,
			zkAddresses:               []string{"example.zk:2181", "example.zk-1:2181"},
			kubernetesClusterDomain:   ``,
			clusterWideConfig:         ``,
			perBrokerConfig:           ``,
			perBrokerReadOnlyConfig:   ``,
			advertisedListenerAddress: `kafka-0.kafka.svc.cluster.local:9092`,
			listenerType:              "plaintext",
			expectedConfig: `advertised.listeners=INTERNAL://kafka-0.kafka.svc.cluster.local:9092
broker.id=0
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
inter.broker.listener.name=INTERNAL
listener.security.protocol.map=INTERNAL:PLAINTEXT
listeners=INTERNAL://:9092
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
zookeeper.connect=example.zk:2181,example.zk-1:2181/kafka`,
		},
		{
			testName:                "basicConfigWithCustomStorage",
			readOnlyConfig:          ``,
			zkAddresses:             []string{"example.zk:2181"},
			zkPath:                  ``,
			kubernetesClusterDomain: ``,
			clusterWideConfig:       ``,
			perBrokerConfig:         ``,
			perBrokerReadOnlyConfig: ``,
			perBrokerStorageConfig: []v1beta1.StorageConfig{
				{
					MountPath: "/kafka-logs",
				},
			},
			advertisedListenerAddress: `kafka-0.kafka.svc.cluster.local:9092`,
			listenerType:              "plaintext",
			expectedConfig: `advertised.listeners=INTERNAL://kafka-0.kafka.svc.cluster.local:9092
broker.id=0
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
inter.broker.listener.name=INTERNAL
listener.security.protocol.map=INTERNAL:PLAINTEXT
listeners=INTERNAL://:9092
log.dirs=/kafka-logs/kafka
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
zookeeper.connect=example.zk:2181/`,
		},
		{
			testName:                  "basicConfigWithClusterDomain",
			readOnlyConfig:            ``,
			zkAddresses:               []string{"example.zk:2181"},
			zkPath:                    ``,
			kubernetesClusterDomain:   `foo.bar`,
			clusterWideConfig:         ``,
			perBrokerConfig:           ``,
			perBrokerReadOnlyConfig:   ``,
			advertisedListenerAddress: `kafka-0.kafka.svc.foo.bar:9092`,
			listenerType:              "plaintext",
			expectedConfig: `advertised.listeners=INTERNAL://kafka-0.kafka.svc.foo.bar:9092
broker.id=0
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.foo.bar:9092
cruise.control.metrics.reporter.kubernetes.mode=true
inter.broker.listener.name=INTERNAL
listener.security.protocol.map=INTERNAL:PLAINTEXT
listeners=INTERNAL://:9092
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
zookeeper.connect=example.zk:2181/`,
		},
		{
			testName:                "readOnlyRedefinedInOneBroker",
			zkAddresses:             []string{"example.zk:2181"},
			zkPath:                  ``,
			kubernetesClusterDomain: ``,
			readOnlyConfig: `
auto.create.topics.enable=false
control.plane.listener.name=thisisatest
`,
			clusterWideConfig: `
background.threads=20
compression.type=snappy
`,
			perBrokerConfig: ``,
			perBrokerReadOnlyConfig: `
auto.create.topics.enable=true
`,
			advertisedListenerAddress: `kafka-0.kafka.svc.cluster.local:9092`,
			listenerType:              "plaintext",
			expectedConfig: `advertised.listeners=INTERNAL://kafka-0.kafka.svc.cluster.local:9092
auto.create.topics.enable=true
broker.id=0
control.plane.listener.name=thisisatest
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
inter.broker.listener.name=INTERNAL
listener.security.protocol.map=INTERNAL:PLAINTEXT
listeners=INTERNAL://:9092
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
zookeeper.connect=example.zk:2181/`,
		},
		{
			testName:                  "configWithSasl",
			readOnlyConfig:            ``,
			zkAddresses:               []string{"example.zk:2181"},
			zkPath:                    ``,
			kubernetesClusterDomain:   ``,
			clusterWideConfig:         ``,
			perBrokerConfig:           ``,
			perBrokerReadOnlyConfig:   ``,
			advertisedListenerAddress: `kafka-0.kafka.svc.cluster.local:9092`,
			listenerType:              "sasl_plaintext",
			expectedConfig: `advertised.listeners=INTERNAL://kafka-0.kafka.svc.cluster.local:9092
broker.id=0
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
inter.broker.listener.name=INTERNAL
listener.security.protocol.map=INTERNAL:SASL_PLAINTEXT
listeners=INTERNAL://:9092
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
zookeeper.connect=example.zk:2181/`,
		},
		{
			testName:                  "configWithSSL_SSLClientAuth_not_provided",
			readOnlyConfig:            ``,
			zkAddresses:               []string{"example.zk:2181"},
			zkPath:                    ``,
			kubernetesClusterDomain:   ``,
			clusterWideConfig:         ``,
			perBrokerConfig:           ``,
			perBrokerReadOnlyConfig:   ``,
			advertisedListenerAddress: `kafka-0.kafka.svc.cluster.local:9092`,
			listenerType:              "ssl",
			expectedConfig: `advertised.listeners=INTERNAL://kafka-0.kafka.svc.cluster.local:9092
broker.id=0
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
cruise.control.metrics.reporter.security.protocol=SSL
cruise.control.metrics.reporter.ssl.keystore.location=/var/run/secrets/java.io/keystores/client/keystore.jks
cruise.control.metrics.reporter.ssl.keystore.password=keystore_clientpassword123
cruise.control.metrics.reporter.ssl.truststore.location=/var/run/secrets/java.io/keystores/client/truststore.jks
cruise.control.metrics.reporter.ssl.truststore.password=keystore_clientpassword123
inter.broker.listener.name=INTERNAL
listener.name.internal.ssl.client.auth=required
listener.name.internal.ssl.keystore.location=/var/run/secrets/java.io/keystores/server/internal/keystore.jks
listener.name.internal.ssl.keystore.password=keystore_serverpassword123
listener.name.internal.ssl.keystore.type=JKS
listener.name.internal.ssl.truststore.location=/var/run/secrets/java.io/keystores/server/internal/truststore.jks
listener.name.internal.ssl.truststore.password=keystore_serverpassword123
listener.name.internal.ssl.truststore.type=JKS
listener.security.protocol.map=INTERNAL:SSL
listeners=INTERNAL://:9092
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
super.users=User:CN=kafka-headless.kafka.svc.cluster.local
zookeeper.connect=example.zk:2181/`,
		},
		{
			testName:                  "configWithSSL_SSLClientAuth_required",
			readOnlyConfig:            ``,
			zkAddresses:               []string{"example.zk:2181"},
			zkPath:                    ``,
			kubernetesClusterDomain:   ``,
			clusterWideConfig:         ``,
			perBrokerConfig:           ``,
			perBrokerReadOnlyConfig:   ``,
			advertisedListenerAddress: `kafka-0.kafka.svc.cluster.local:9092`,
			listenerType:              "ssl",
			sslClientAuth:             "required",
			expectedConfig: `advertised.listeners=INTERNAL://kafka-0.kafka.svc.cluster.local:9092
broker.id=0
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
cruise.control.metrics.reporter.security.protocol=SSL
cruise.control.metrics.reporter.ssl.keystore.location=/var/run/secrets/java.io/keystores/client/keystore.jks
cruise.control.metrics.reporter.ssl.keystore.password=keystore_clientpassword123
cruise.control.metrics.reporter.ssl.truststore.location=/var/run/secrets/java.io/keystores/client/truststore.jks
cruise.control.metrics.reporter.ssl.truststore.password=keystore_clientpassword123
inter.broker.listener.name=INTERNAL
listener.name.internal.ssl.client.auth=required
listener.name.internal.ssl.keystore.location=/var/run/secrets/java.io/keystores/server/internal/keystore.jks
listener.name.internal.ssl.keystore.password=keystore_serverpassword123
listener.name.internal.ssl.keystore.type=JKS
listener.name.internal.ssl.truststore.location=/var/run/secrets/java.io/keystores/server/internal/truststore.jks
listener.name.internal.ssl.truststore.password=keystore_serverpassword123
listener.name.internal.ssl.truststore.type=JKS
listener.security.protocol.map=INTERNAL:SSL
listeners=INTERNAL://:9092
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
super.users=User:CN=kafka-headless.kafka.svc.cluster.local
zookeeper.connect=example.zk:2181/`,
		},
		{
			testName:                  "configWithSSL_SSLClientAuth_requested",
			readOnlyConfig:            ``,
			zkAddresses:               []string{"example.zk:2181"},
			zkPath:                    ``,
			kubernetesClusterDomain:   ``,
			clusterWideConfig:         ``,
			perBrokerConfig:           ``,
			perBrokerReadOnlyConfig:   ``,
			advertisedListenerAddress: `kafka-0.kafka.svc.cluster.local:9092`,
			listenerType:              "ssl",
			sslClientAuth:             "requested",
			expectedConfig: `advertised.listeners=INTERNAL://kafka-0.kafka.svc.cluster.local:9092
broker.id=0
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
cruise.control.metrics.reporter.security.protocol=SSL
cruise.control.metrics.reporter.ssl.keystore.location=/var/run/secrets/java.io/keystores/client/keystore.jks
cruise.control.metrics.reporter.ssl.keystore.password=keystore_clientpassword123
cruise.control.metrics.reporter.ssl.truststore.location=/var/run/secrets/java.io/keystores/client/truststore.jks
cruise.control.metrics.reporter.ssl.truststore.password=keystore_clientpassword123
inter.broker.listener.name=INTERNAL
listener.name.internal.ssl.client.auth=requested
listener.name.internal.ssl.keystore.location=/var/run/secrets/java.io/keystores/server/internal/keystore.jks
listener.name.internal.ssl.keystore.password=keystore_serverpassword123
listener.name.internal.ssl.keystore.type=JKS
listener.name.internal.ssl.truststore.location=/var/run/secrets/java.io/keystores/server/internal/truststore.jks
listener.name.internal.ssl.truststore.password=keystore_serverpassword123
listener.name.internal.ssl.truststore.type=JKS
listener.security.protocol.map=INTERNAL:SSL
listeners=INTERNAL://:9092
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
super.users=User:CN=kafka-headless.kafka.svc.cluster.local
zookeeper.connect=example.zk:2181/`,
		},
		{
			testName:                  "configWithSSL_SSLClientAuth_none",
			readOnlyConfig:            ``,
			zkAddresses:               []string{"example.zk:2181"},
			zkPath:                    ``,
			kubernetesClusterDomain:   ``,
			clusterWideConfig:         ``,
			perBrokerConfig:           ``,
			perBrokerReadOnlyConfig:   ``,
			advertisedListenerAddress: `kafka-0.kafka.svc.cluster.local:9092`,
			listenerType:              "ssl",
			sslClientAuth:             "none",
			expectedConfig: `advertised.listeners=INTERNAL://kafka-0.kafka.svc.cluster.local:9092
broker.id=0
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
cruise.control.metrics.reporter.security.protocol=SSL
cruise.control.metrics.reporter.ssl.keystore.location=/var/run/secrets/java.io/keystores/client/keystore.jks
cruise.control.metrics.reporter.ssl.keystore.password=keystore_clientpassword123
cruise.control.metrics.reporter.ssl.truststore.location=/var/run/secrets/java.io/keystores/client/truststore.jks
cruise.control.metrics.reporter.ssl.truststore.password=keystore_clientpassword123
inter.broker.listener.name=INTERNAL
listener.name.internal.ssl.client.auth=none
listener.name.internal.ssl.keystore.location=/var/run/secrets/java.io/keystores/server/internal/keystore.jks
listener.name.internal.ssl.keystore.password=keystore_serverpassword123
listener.name.internal.ssl.keystore.type=JKS
listener.name.internal.ssl.truststore.location=/var/run/secrets/java.io/keystores/server/internal/truststore.jks
listener.name.internal.ssl.truststore.password=keystore_serverpassword123
listener.name.internal.ssl.truststore.type=JKS
listener.security.protocol.map=INTERNAL:SSL
listeners=INTERNAL://:9092
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
super.users=User:CN=kafka-headless.kafka.svc.cluster.local
zookeeper.connect=example.zk:2181/`,
		},
		{
			testName:                  "configWithSSL_with_readOnly-superUsers1",
			readOnlyConfig:            `super.users=User:CN=custom-superuser1;User:CN=custom-superuser2`,
			zkAddresses:               []string{"example.zk:2181"},
			zkPath:                    ``,
			kubernetesClusterDomain:   ``,
			clusterWideConfig:         ``,
			perBrokerConfig:           ``,
			perBrokerReadOnlyConfig:   ``,
			advertisedListenerAddress: `kafka-0.kafka.svc.cluster.local:9092`,
			listenerType:              "ssl",
			sslClientAuth:             "none",
			expectedConfig: `advertised.listeners=INTERNAL://kafka-0.kafka.svc.cluster.local:9092
broker.id=0
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
cruise.control.metrics.reporter.security.protocol=SSL
cruise.control.metrics.reporter.ssl.keystore.location=/var/run/secrets/java.io/keystores/client/keystore.jks
cruise.control.metrics.reporter.ssl.keystore.password=keystore_clientpassword123
cruise.control.metrics.reporter.ssl.truststore.location=/var/run/secrets/java.io/keystores/client/truststore.jks
cruise.control.metrics.reporter.ssl.truststore.password=keystore_clientpassword123
inter.broker.listener.name=INTERNAL
listener.name.internal.ssl.client.auth=none
listener.name.internal.ssl.keystore.location=/var/run/secrets/java.io/keystores/server/internal/keystore.jks
listener.name.internal.ssl.keystore.password=keystore_serverpassword123
listener.name.internal.ssl.keystore.type=JKS
listener.name.internal.ssl.truststore.location=/var/run/secrets/java.io/keystores/server/internal/truststore.jks
listener.name.internal.ssl.truststore.password=keystore_serverpassword123
listener.name.internal.ssl.truststore.type=JKS
listener.security.protocol.map=INTERNAL:SSL
listeners=INTERNAL://:9092
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
super.users=User:CN=kafka-headless.kafka.svc.cluster.local;User:CN=custom-superuser1;User:CN=custom-superuser2
zookeeper.connect=example.zk:2181/`,
		},
		{
			testName:                  "configWithSSL_with_readOnly-superUsers2",
			readOnlyConfig:            `super.users=User:CN=kafka-headless.kafka.svc.cluster.local`,
			zkAddresses:               []string{"example.zk:2181"},
			zkPath:                    ``,
			kubernetesClusterDomain:   ``,
			clusterWideConfig:         ``,
			perBrokerConfig:           ``,
			perBrokerReadOnlyConfig:   ``,
			advertisedListenerAddress: `kafka-0.kafka.svc.cluster.local:9092`,
			listenerType:              "ssl",
			sslClientAuth:             "none",
			expectedConfig: `advertised.listeners=INTERNAL://kafka-0.kafka.svc.cluster.local:9092
broker.id=0
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
cruise.control.metrics.reporter.security.protocol=SSL
cruise.control.metrics.reporter.ssl.keystore.location=/var/run/secrets/java.io/keystores/client/keystore.jks
cruise.control.metrics.reporter.ssl.keystore.password=keystore_clientpassword123
cruise.control.metrics.reporter.ssl.truststore.location=/var/run/secrets/java.io/keystores/client/truststore.jks
cruise.control.metrics.reporter.ssl.truststore.password=keystore_clientpassword123
inter.broker.listener.name=INTERNAL
listener.name.internal.ssl.client.auth=none
listener.name.internal.ssl.keystore.location=/var/run/secrets/java.io/keystores/server/internal/keystore.jks
listener.name.internal.ssl.keystore.password=keystore_serverpassword123
listener.name.internal.ssl.keystore.type=JKS
listener.name.internal.ssl.truststore.location=/var/run/secrets/java.io/keystores/server/internal/truststore.jks
listener.name.internal.ssl.truststore.password=keystore_serverpassword123
listener.name.internal.ssl.truststore.type=JKS
listener.security.protocol.map=INTERNAL:SSL
listeners=INTERNAL://:9092
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
super.users=User:CN=kafka-headless.kafka.svc.cluster.local
zookeeper.connect=example.zk:2181/`,
		},
		{
			testName:                  "configWithSSL_with_readOnly-superUsers3",
			readOnlyConfig:            `super.users=User:CN=custom-superuser1;User:CN=custom-superuser2;User:CN=kafka-headless.kafka.svc.cluster.local`,
			zkAddresses:               []string{"example.zk:2181"},
			zkPath:                    ``,
			kubernetesClusterDomain:   ``,
			clusterWideConfig:         ``,
			perBrokerConfig:           ``,
			perBrokerReadOnlyConfig:   ``,
			advertisedListenerAddress: `kafka-0.kafka.svc.cluster.local:9092`,
			listenerType:              "ssl",
			sslClientAuth:             "none",
			expectedConfig: `advertised.listeners=INTERNAL://kafka-0.kafka.svc.cluster.local:9092
broker.id=0
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
cruise.control.metrics.reporter.security.protocol=SSL
cruise.control.metrics.reporter.ssl.keystore.location=/var/run/secrets/java.io/keystores/client/keystore.jks
cruise.control.metrics.reporter.ssl.keystore.password=keystore_clientpassword123
cruise.control.metrics.reporter.ssl.truststore.location=/var/run/secrets/java.io/keystores/client/truststore.jks
cruise.control.metrics.reporter.ssl.truststore.password=keystore_clientpassword123
inter.broker.listener.name=INTERNAL
listener.name.internal.ssl.client.auth=none
listener.name.internal.ssl.keystore.location=/var/run/secrets/java.io/keystores/server/internal/keystore.jks
listener.name.internal.ssl.keystore.password=keystore_serverpassword123
listener.name.internal.ssl.keystore.type=JKS
listener.name.internal.ssl.truststore.location=/var/run/secrets/java.io/keystores/server/internal/truststore.jks
listener.name.internal.ssl.truststore.password=keystore_serverpassword123
listener.name.internal.ssl.truststore.type=JKS
listener.security.protocol.map=INTERNAL:SSL
listeners=INTERNAL://:9092
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
super.users=User:CN=kafka-headless.kafka.svc.cluster.local;User:CN=custom-superuser1;User:CN=custom-superuser2
zookeeper.connect=example.zk:2181/`,
		},
		{
			testName:                  "configWithSSL_with_readOnly-superUsers4",
			readOnlyConfig:            `super.users=`,
			zkAddresses:               []string{"example.zk:2181"},
			zkPath:                    ``,
			kubernetesClusterDomain:   ``,
			clusterWideConfig:         ``,
			perBrokerConfig:           ``,
			perBrokerReadOnlyConfig:   ``,
			advertisedListenerAddress: `kafka-0.kafka.svc.cluster.local:9092`,
			listenerType:              "ssl",
			sslClientAuth:             "none",
			expectedConfig: `advertised.listeners=INTERNAL://kafka-0.kafka.svc.cluster.local:9092
broker.id=0
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
cruise.control.metrics.reporter.security.protocol=SSL
cruise.control.metrics.reporter.ssl.keystore.location=/var/run/secrets/java.io/keystores/client/keystore.jks
cruise.control.metrics.reporter.ssl.keystore.password=keystore_clientpassword123
cruise.control.metrics.reporter.ssl.truststore.location=/var/run/secrets/java.io/keystores/client/truststore.jks
cruise.control.metrics.reporter.ssl.truststore.password=keystore_clientpassword123
inter.broker.listener.name=INTERNAL
listener.name.internal.ssl.client.auth=none
listener.name.internal.ssl.keystore.location=/var/run/secrets/java.io/keystores/server/internal/keystore.jks
listener.name.internal.ssl.keystore.password=keystore_serverpassword123
listener.name.internal.ssl.keystore.type=JKS
listener.name.internal.ssl.truststore.location=/var/run/secrets/java.io/keystores/server/internal/truststore.jks
listener.name.internal.ssl.truststore.password=keystore_serverpassword123
listener.name.internal.ssl.truststore.type=JKS
listener.security.protocol.map=INTERNAL:SSL
listeners=INTERNAL://:9092
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
super.users=User:CN=kafka-headless.kafka.svc.cluster.local
zookeeper.connect=example.zk:2181/`,
		},
		{
			testName:                  "security_inter_broker_protocol_Set",
			readOnlyConfig:            `security.inter.broker.protocol=SASL_SSL`,
			zkAddresses:               []string{"example.zk:2181"},
			zkPath:                    ``,
			kubernetesClusterDomain:   ``,
			clusterWideConfig:         ``,
			perBrokerConfig:           ``,
			perBrokerReadOnlyConfig:   ``,
			advertisedListenerAddress: `kafka-0.kafka.svc.cluster.local:9092`,
			listenerType:              "plaintext",
			expectedConfig: `advertised.listeners=INTERNAL://kafka-0.kafka.svc.cluster.local:9092
broker.id=0
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
listener.security.protocol.map=INTERNAL:PLAINTEXT
listeners=INTERNAL://:9092
security.inter.broker.protocol=SASL_SSL
zookeeper.connect=example.zk:2181/`,
		},
	}

	t.Parallel()
	mockCtrl := gomock.NewController(t)

	for _, test := range tests {
		test := test

		t.Run(test.testName, func(t *testing.T) {
			mockClient := mocks.NewMockClient(mockCtrl)
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			r := Reconciler{
				Reconciler: resources.Reconciler{
					Client: mockClient,
					KafkaCluster: &v1beta1.KafkaCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "kafka",
							Namespace: "kafka",
						},
						Spec: v1beta1.KafkaClusterSpec{
							ZKAddresses: test.zkAddresses,
							ZKPath:      test.zkPath,
							ClientSSLCertSecret: &v1.LocalObjectReference{
								Name: "client-secret",
							},
							ListenersConfig: v1beta1.ListenersConfig{
								InternalListeners: []v1beta1.InternalListenerConfig{
									{
										CommonListenerSpec: v1beta1.CommonListenerSpec{
											Type:          v1beta1.SecurityProtocol(test.listenerType),
											Name:          "internal",
											ContainerPort: 9092,
											ServerSSLCertSecret: &v1.LocalObjectReference{
												Name: "server-secret",
											},
											SSLClientAuth:                   test.sslClientAuth,
											UsedForInnerBrokerCommunication: true,
										},
									},
								},
							},
							ReadOnlyConfig:          test.readOnlyConfig,
							KubernetesClusterDomain: test.kubernetesClusterDomain,
							ClusterWideConfig:       test.clusterWideConfig,
							Brokers: []v1beta1.Broker{{
								Id:             0,
								ReadOnlyConfig: test.perBrokerReadOnlyConfig,
								BrokerConfig: &v1beta1.BrokerConfig{
									Config:         test.perBrokerConfig,
									StorageConfigs: test.perBrokerStorageConfig,
								},
							},
							},
						},
					},
				},
			}

			controllerListenerStatus := map[string]v1beta1.ListenerStatusList{
				"internal": {
					{
						Name:    "broker-0",
						Address: test.advertisedListenerAddress,
					},
				},
			}
			var (
				serverPasses map[string]string
				clientPass   string
				superUsers   []string
			)

			if strings.Contains(test.testName, "configWithSSL") {
				serverPasses = map[string]string{"internal": "keystore_serverpassword123"}
				clientPass = "keystore_clientpassword123"
				superUsers = []string{"CN=kafka-headless.kafka.svc.cluster.local"}
			}

			generatedConfig, err := r.generateBrokerConfig(r.KafkaCluster.Spec.Brokers[0], r.KafkaCluster.Spec.Brokers[0].BrokerConfig, nil, nil, map[string]v1beta1.ListenerStatusList{},
				map[string]v1beta1.ListenerStatusList{}, controllerListenerStatus, serverPasses, clientPass, superUsers, logr.Discard())
			require.NoError(t, err)

			generated, err := properties.NewFromString(generatedConfig)
			if err != nil {
				t.Fatalf("failed parsing generated configuration as Properties: %s", generatedConfig)
			}

			expected, err := properties.NewFromString(test.expectedConfig)
			if err != nil {
				t.Fatalf("failed parsing expected configuration as Properties: %s", expected)
			}

			require.Equal(t, expected, generated)
		})
	}
}

// TestGenerateBrokerConfigKRaftMode serves as an aggregated test on top of TestGenerateBrokerConfig to verify basic broker configurations under KRaft mode
// Note: most of the test cases under TestGenerateBrokerConfig are not replicated here since running KRaft mode doesn't affect things like SSL and storage configurations
func TestGenerateBrokerConfigKRaftMode(t *testing.T) { //nolint funlen
	testCases := []struct {
		testName                 string
		brokers                  []v1beta1.Broker
		listenersConfig          v1beta1.ListenersConfig
		internalListenerStatuses map[string]v1beta1.ListenerStatusList
		controllerListenerStatus map[string]v1beta1.ListenerStatusList
		zkAddresses              []string
		zkPath                   string
		expectedBrokerConfigs    []string
	}{
		{
			testName: "a Kafka cluster with a mix of broker-only and controller-only nodes; broker-only nodes with multiple mount paths",
			brokers: []v1beta1.Broker{
				{
					Id: 0,
					BrokerConfig: &v1beta1.BrokerConfig{
						Roles: []string{"broker"},
						StorageConfigs: []v1beta1.StorageConfig{
							{
								MountPath: "/test-kafka-logs",
							},
							{
								MountPath: "/test-kafka-logs-0",
							},
						},
					},
				},
				{
					Id: 500,
					BrokerConfig: &v1beta1.BrokerConfig{
						Roles: []string{"controller"},
						StorageConfigs: []v1beta1.StorageConfig{
							{
								MountPath: "/test-kafka-logs",
							},
						},
					},
				},
				{
					Id: 200,
					BrokerConfig: &v1beta1.BrokerConfig{
						Roles: []string{"broker"},
						StorageConfigs: []v1beta1.StorageConfig{
							{
								MountPath: "/test-kafka-logs",
							},
						},
					},
				},
			},
			listenersConfig: v1beta1.ListenersConfig{
				InternalListeners: []v1beta1.InternalListenerConfig{
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{
							Type:                            v1beta1.SecurityProtocol("PLAINTEXT"),
							Name:                            "internal",
							ContainerPort:                   9092,
							UsedForInnerBrokerCommunication: true,
						},
					},
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{
							Type:          v1beta1.SecurityProtocol("PLAINTEXT"),
							Name:          "controller",
							ContainerPort: 9093,
						},
						UsedForControllerCommunication: true,
					},
				},
			},
			internalListenerStatuses: map[string]v1beta1.ListenerStatusList{
				"internal": {
					{
						Name:    "broker-0",
						Address: "kafka-0.kafka.svc.cluster.local:9092",
					},
					{
						Name:    "broker-500",
						Address: "kafka-500.kafka.svc.cluster.local:9092",
					},
					{
						Name:    "broker-200",
						Address: "kafka-200.kafka.svc.cluster.local:9092",
					},
				},
			},
			controllerListenerStatus: map[string]v1beta1.ListenerStatusList{
				"controller": {
					{
						Name:    "broker-0",
						Address: "kafka-0.kafka.svc.cluster.local:9093",
					},
					{
						Name:    "broker-500",
						Address: "kafka-500.kafka.svc.cluster.local:9093",
					},
					{
						Name:    "broker-200",
						Address: "kafka-200.kafka.svc.cluster.local:9093",
					},
				},
			},
			expectedBrokerConfigs: []string{
				`advertised.listeners=INTERNAL://kafka-0.kafka.svc.cluster.local:9092
controller.listener.names=CONTROLLER
controller.quorum.voters=500@kafka-500.kafka.svc.cluster.local:9093
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
inter.broker.listener.name=INTERNAL
listener.security.protocol.map=INTERNAL:PLAINTEXT,CONTROLLER:PLAINTEXT
listeners=INTERNAL://:9092
log.dirs=/test-kafka-logs/kafka,/test-kafka-logs-0/kafka
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
node.id=0
process.roles=broker
`,
				`controller.listener.names=CONTROLLER
controller.quorum.voters=500@kafka-500.kafka.svc.cluster.local:9093
inter.broker.listener.name=INTERNAL
listener.security.protocol.map=INTERNAL:PLAINTEXT,CONTROLLER:PLAINTEXT
listeners=CONTROLLER://:9093
log.dirs=/test-kafka-logs/kafka
node.id=500
process.roles=controller
`,
				`advertised.listeners=INTERNAL://kafka-200.kafka.svc.cluster.local:9092
controller.listener.names=CONTROLLER
controller.quorum.voters=500@kafka-500.kafka.svc.cluster.local:9093
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
inter.broker.listener.name=INTERNAL
listener.security.protocol.map=INTERNAL:PLAINTEXT,CONTROLLER:PLAINTEXT
listeners=INTERNAL://:9092
log.dirs=/test-kafka-logs/kafka
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
node.id=200
process.roles=broker
`},
		},
		{
			testName: "a Kafka cluster with a mix of broker-only, controller-only, and combined roles; controller nodes with multiple mount paths",
			brokers: []v1beta1.Broker{
				{
					Id: 0,
					BrokerConfig: &v1beta1.BrokerConfig{
						Roles: []string{"broker"},
						StorageConfigs: []v1beta1.StorageConfig{
							{
								MountPath: "/test-kafka-logs",
							},
						},
					},
				},
				{
					Id: 50,
					BrokerConfig: &v1beta1.BrokerConfig{
						Roles: []string{"controller"},
						StorageConfigs: []v1beta1.StorageConfig{
							{
								MountPath: "/test-kafka-logs",
							},
							{
								MountPath: "/test-kafka-logs-50",
							},
						},
					},
				},
				{
					Id: 100,
					BrokerConfig: &v1beta1.BrokerConfig{
						Roles: []string{"broker", "controller"},
						StorageConfigs: []v1beta1.StorageConfig{
							{
								MountPath: "/test-kafka-logs",
							},
							{
								MountPath: "/test-kafka-logs-50",
							},
							{
								MountPath: "/test-kafka-logs-100",
							},
						},
					},
				},
			},
			listenersConfig: v1beta1.ListenersConfig{
				InternalListeners: []v1beta1.InternalListenerConfig{
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{
							Type:                            v1beta1.SecurityProtocol("PLAINTEXT"),
							Name:                            "internal",
							ContainerPort:                   9092,
							UsedForInnerBrokerCommunication: true,
						},
					},
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{
							Type:          v1beta1.SecurityProtocol("PLAINTEXT"),
							Name:          "controller",
							ContainerPort: 9093,
						},
						UsedForControllerCommunication: true,
					},
				},
			},
			internalListenerStatuses: map[string]v1beta1.ListenerStatusList{
				"internal": {
					{
						Name:    "broker-0",
						Address: "kafka-0.kafka.svc.cluster.local:9092",
					},
					{
						Name:    "broker-50",
						Address: "kafka-50.kafka.svc.cluster.local:9092",
					},
					{
						Name:    "broker-100",
						Address: "kafka-100.kafka.svc.cluster.local:9092",
					},
				},
			},
			controllerListenerStatus: map[string]v1beta1.ListenerStatusList{
				"controller": {
					{
						Name:    "broker-0",
						Address: "kafka-0.kafka.svc.cluster.local:9093",
					},
					{
						Name:    "broker-50",
						Address: "kafka-50.kafka.svc.cluster.local:9093",
					},
					{
						Name:    "broker-100",
						Address: "kafka-100.kafka.svc.cluster.local:9093",
					},
				},
			},
			expectedBrokerConfigs: []string{
				`advertised.listeners=INTERNAL://kafka-0.kafka.svc.cluster.local:9092
controller.listener.names=CONTROLLER
controller.quorum.voters=50@kafka-50.kafka.svc.cluster.local:9093,100@kafka-100.kafka.svc.cluster.local:9093
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
inter.broker.listener.name=INTERNAL
listener.security.protocol.map=INTERNAL:PLAINTEXT,CONTROLLER:PLAINTEXT
listeners=INTERNAL://:9092
log.dirs=/test-kafka-logs/kafka
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
node.id=0
process.roles=broker
`,
				`controller.listener.names=CONTROLLER
controller.quorum.voters=50@kafka-50.kafka.svc.cluster.local:9093,100@kafka-100.kafka.svc.cluster.local:9093
inter.broker.listener.name=INTERNAL
listener.security.protocol.map=INTERNAL:PLAINTEXT,CONTROLLER:PLAINTEXT
listeners=CONTROLLER://:9093
log.dirs=/test-kafka-logs/kafka,/test-kafka-logs-50/kafka
node.id=50
process.roles=controller
`,
				`advertised.listeners=INTERNAL://kafka-100.kafka.svc.cluster.local:9092
controller.listener.names=CONTROLLER
controller.quorum.voters=50@kafka-50.kafka.svc.cluster.local:9093,100@kafka-100.kafka.svc.cluster.local:9093
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
inter.broker.listener.name=INTERNAL
listener.security.protocol.map=INTERNAL:PLAINTEXT,CONTROLLER:PLAINTEXT
listeners=INTERNAL://:9092,CONTROLLER://:9093
log.dirs=/test-kafka-logs/kafka,/test-kafka-logs-50/kafka,/test-kafka-logs-100/kafka
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
node.id=100
process.roles=broker,controller
`},
		},
		{
			testName: "a Kafka cluster with a mix of broker-only, controller-only, and combined roles; and various migration configs set on each brokers",
			brokers: []v1beta1.Broker{
				{
					Id: 0,
					BrokerConfig: &v1beta1.BrokerConfig{
						Roles: []string{"broker"},
						StorageConfigs: []v1beta1.StorageConfig{
							{
								MountPath: "/test-kafka-logs",
							},
						},
					},
					ReadOnlyConfig: `migration.broker.controllerQuorumConfigEnabled=true
migration.broker.nodeIdEnabled=true
migration.broker.processRolesEnabled=true
migration.broker.zkConnectEnabled=false`,
				},
				{
					Id: 50,
					BrokerConfig: &v1beta1.BrokerConfig{
						Roles: []string{"controller"},
						StorageConfigs: []v1beta1.StorageConfig{
							{
								MountPath: "/test-kafka-logs",
							},
							{
								MountPath: "/test-kafka-logs-50",
							},
						},
					},
				},
				{
					Id: 100,
					BrokerConfig: &v1beta1.BrokerConfig{
						Roles: []string{"broker", "controller"},
						StorageConfigs: []v1beta1.StorageConfig{
							{
								MountPath: "/test-kafka-logs",
							},
							{
								MountPath: "/test-kafka-logs-50",
							},
							{
								MountPath: "/test-kafka-logs-100",
							},
						},
					},
					ReadOnlyConfig: `migration.broker.controllerQuorumConfigEnabled=false
migration.broker.nodeIdEnabled=false
migration.broker.processRolesEnabled=false
migration.broker.zkConnectEnabled=true`,
				},
				{
					Id: 200,
					BrokerConfig: &v1beta1.BrokerConfig{
						Roles: []string{"broker"},
						StorageConfigs: []v1beta1.StorageConfig{
							{
								MountPath: "/test-kafka-logs",
							},
						},
					},
					ReadOnlyConfig: `migration.broker.controllerQuorumConfigEnabled=true
migration.broker.nodeIdEnabled=false
migration.broker.processRolesEnabled=false
migration.broker.zkConnectEnabled=true`,
				},
				{
					Id: 300,
					BrokerConfig: &v1beta1.BrokerConfig{
						Roles: []string{"broker"},
						StorageConfigs: []v1beta1.StorageConfig{
							{
								MountPath: "/test-kafka-logs",
							},
						},
					},
					ReadOnlyConfig: `migration.broker.controllerQuorumConfigEnabled=false
migration.broker.nodeIdEnabled=true
migration.broker.processRolesEnabled=true
migration.broker.zkConnectEnabled=false`,
				},
			},
			listenersConfig: v1beta1.ListenersConfig{
				InternalListeners: []v1beta1.InternalListenerConfig{
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{
							Type:                            v1beta1.SecurityProtocol("PLAINTEXT"),
							Name:                            "internal",
							ContainerPort:                   9092,
							UsedForInnerBrokerCommunication: true,
						},
					},
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{
							Type:          v1beta1.SecurityProtocol("PLAINTEXT"),
							Name:          "controller",
							ContainerPort: 9093,
						},
						UsedForControllerCommunication: true,
					},
				},
			},
			internalListenerStatuses: map[string]v1beta1.ListenerStatusList{
				"internal": {
					{
						Name:    "broker-0",
						Address: "kafka-0.kafka.svc.cluster.local:9092",
					},
					{
						Name:    "broker-50",
						Address: "kafka-50.kafka.svc.cluster.local:9092",
					},
					{
						Name:    "broker-100",
						Address: "kafka-100.kafka.svc.cluster.local:9092",
					},
					{
						Name:    "broker-200",
						Address: "kafka-200.kafka.svc.cluster.local:9092",
					},
					{
						Name:    "broker-300",
						Address: "kafka-300.kafka.svc.cluster.local:9092",
					},
				},
			},
			controllerListenerStatus: map[string]v1beta1.ListenerStatusList{
				"controller": {
					{
						Name:    "broker-0",
						Address: "kafka-0.kafka.svc.cluster.local:9093",
					},
					{
						Name:    "broker-50",
						Address: "kafka-50.kafka.svc.cluster.local:9093",
					},
					{
						Name:    "broker-100",
						Address: "kafka-100.kafka.svc.cluster.local:9093",
					},
					{
						Name:    "broker-200",
						Address: "kafka-200.kafka.svc.cluster.local:9093",
					},
					{
						Name:    "broker-300",
						Address: "kafka-300.kafka.svc.cluster.local:9093",
					},
				},
			},
			zkAddresses: []string{"example.zk:2181"},
			zkPath:      "/kafka",
			expectedBrokerConfigs: []string{
				`advertised.listeners=INTERNAL://kafka-0.kafka.svc.cluster.local:9092
controller.listener.names=CONTROLLER
controller.quorum.voters=50@kafka-50.kafka.svc.cluster.local:9093,100@kafka-100.kafka.svc.cluster.local:9093
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
inter.broker.listener.name=INTERNAL
listener.security.protocol.map=INTERNAL:PLAINTEXT,CONTROLLER:PLAINTEXT
listeners=INTERNAL://:9092
log.dirs=/test-kafka-logs/kafka
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
node.id=0
process.roles=broker
`,
				`controller.listener.names=CONTROLLER
controller.quorum.voters=50@kafka-50.kafka.svc.cluster.local:9093,100@kafka-100.kafka.svc.cluster.local:9093
inter.broker.listener.name=INTERNAL
listener.security.protocol.map=INTERNAL:PLAINTEXT,CONTROLLER:PLAINTEXT
listeners=CONTROLLER://:9093
log.dirs=/test-kafka-logs/kafka,/test-kafka-logs-50/kafka
node.id=50
process.roles=controller
`,
				`advertised.listeners=INTERNAL://kafka-100.kafka.svc.cluster.local:9092
broker.id=100
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
inter.broker.listener.name=INTERNAL
listener.security.protocol.map=INTERNAL:PLAINTEXT,CONTROLLER:PLAINTEXT
listeners=INTERNAL://:9092,CONTROLLER://:9093
log.dirs=/test-kafka-logs/kafka,/test-kafka-logs-50/kafka,/test-kafka-logs-100/kafka
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
zookeeper.connect=example.zk:2181/kafka
`,
				`advertised.listeners=INTERNAL://kafka-200.kafka.svc.cluster.local:9092
broker.id=200
controller.listener.names=CONTROLLER
controller.quorum.voters=50@kafka-50.kafka.svc.cluster.local:9093,100@kafka-100.kafka.svc.cluster.local:9093
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
inter.broker.listener.name=INTERNAL
listener.security.protocol.map=INTERNAL:PLAINTEXT,CONTROLLER:PLAINTEXT
listeners=INTERNAL://:9092
log.dirs=/test-kafka-logs/kafka
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
zookeeper.connect=example.zk:2181/kafka
`,
				`advertised.listeners=INTERNAL://kafka-300.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
inter.broker.listener.name=INTERNAL
listener.security.protocol.map=INTERNAL:PLAINTEXT,CONTROLLER:PLAINTEXT
listeners=INTERNAL://:9092
log.dirs=/test-kafka-logs/kafka
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
node.id=300
process.roles=broker
`},
		},
		{
			testName: "a Kafka cluster with dynamic KRaft controller quorum enabled renders controller.quorum.bootstrap.servers instead of controller.quorum.voters",
			brokers: []v1beta1.Broker{
				{
					Id: 0,
					BrokerConfig: &v1beta1.BrokerConfig{
						Roles:          []string{"broker"},
						StorageConfigs: []v1beta1.StorageConfig{{MountPath: "/test-kafka-logs"}},
					},
					ReadOnlyConfig: "kraft.dynamicControllerQuorum.enabled=true",
				},
				{
					Id: 50,
					BrokerConfig: &v1beta1.BrokerConfig{
						Roles:          []string{"controller"},
						StorageConfigs: []v1beta1.StorageConfig{{MountPath: "/test-kafka-logs"}},
					},
					ReadOnlyConfig: "kraft.dynamicControllerQuorum.enabled=true",
				},
			},
			listenersConfig: v1beta1.ListenersConfig{
				InternalListeners: []v1beta1.InternalListenerConfig{
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{
							Type:                            v1beta1.SecurityProtocol("PLAINTEXT"),
							Name:                            "internal",
							ContainerPort:                   9092,
							UsedForInnerBrokerCommunication: true,
						},
					},
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{
							Type:          v1beta1.SecurityProtocol("PLAINTEXT"),
							Name:          "controller",
							ContainerPort: 9093,
						},
						UsedForControllerCommunication: true,
					},
				},
			},
			internalListenerStatuses: map[string]v1beta1.ListenerStatusList{
				"internal": {
					{Name: "broker-0", Address: "kafka-0.kafka.svc.cluster.local:9092"},
					{Name: "broker-50", Address: "kafka-50.kafka.svc.cluster.local:9092"},
				},
			},
			controllerListenerStatus: map[string]v1beta1.ListenerStatusList{
				"controller": {
					{Name: "broker-0", Address: "kafka-0.kafka.svc.cluster.local:9093"},
					{Name: "broker-50", Address: "kafka-50.kafka.svc.cluster.local:9093"},
				},
			},
			expectedBrokerConfigs: []string{
				`advertised.listeners=INTERNAL://kafka-0.kafka.svc.cluster.local:9092
controller.listener.names=CONTROLLER
controller.quorum.bootstrap.servers=kafka-50.kafka.svc.cluster.local:9093
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
inter.broker.listener.name=INTERNAL
listener.security.protocol.map=INTERNAL:PLAINTEXT,CONTROLLER:PLAINTEXT
listeners=INTERNAL://:9092
log.dirs=/test-kafka-logs/kafka
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
node.id=0
process.roles=broker
`,
				`controller.listener.names=CONTROLLER
controller.quorum.bootstrap.servers=kafka-50.kafka.svc.cluster.local:9093
inter.broker.listener.name=INTERNAL
listener.security.protocol.map=INTERNAL:PLAINTEXT,CONTROLLER:PLAINTEXT
listeners=CONTROLLER://:9093
log.dirs=/test-kafka-logs/kafka
node.id=50
process.roles=controller
`},
		},
		{
			testName: "dynamic KRaft controller quorum flag composes with the ZK-migration bridge flags (broker still bridging to ZK, controller fully on dynamic quorum)",
			brokers: []v1beta1.Broker{
				{
					Id: 0,
					BrokerConfig: &v1beta1.BrokerConfig{
						Roles:          []string{"broker"},
						StorageConfigs: []v1beta1.StorageConfig{{MountPath: "/test-kafka-logs"}},
					},
					ReadOnlyConfig: `kraft.dynamicControllerQuorum.enabled=true
migration.broker.nodeIdEnabled=false
migration.broker.processRolesEnabled=false
migration.broker.zkConnectEnabled=true`,
				},
				{
					Id: 50,
					BrokerConfig: &v1beta1.BrokerConfig{
						Roles:          []string{"controller"},
						StorageConfigs: []v1beta1.StorageConfig{{MountPath: "/test-kafka-logs"}},
					},
					ReadOnlyConfig: "kraft.dynamicControllerQuorum.enabled=true",
				},
			},
			listenersConfig: v1beta1.ListenersConfig{
				InternalListeners: []v1beta1.InternalListenerConfig{
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{
							Type:                            v1beta1.SecurityProtocol("PLAINTEXT"),
							Name:                            "internal",
							ContainerPort:                   9092,
							UsedForInnerBrokerCommunication: true,
						},
					},
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{
							Type:          v1beta1.SecurityProtocol("PLAINTEXT"),
							Name:          "controller",
							ContainerPort: 9093,
						},
						UsedForControllerCommunication: true,
					},
				},
			},
			internalListenerStatuses: map[string]v1beta1.ListenerStatusList{
				"internal": {
					{Name: "broker-0", Address: "kafka-0.kafka.svc.cluster.local:9092"},
					{Name: "broker-50", Address: "kafka-50.kafka.svc.cluster.local:9092"},
				},
			},
			controllerListenerStatus: map[string]v1beta1.ListenerStatusList{
				"controller": {
					{Name: "broker-0", Address: "kafka-0.kafka.svc.cluster.local:9093"},
					{Name: "broker-50", Address: "kafka-50.kafka.svc.cluster.local:9093"},
				},
			},
			zkAddresses: []string{"example.zk:2181"},
			zkPath:      "/kafka",
			expectedBrokerConfigs: []string{
				`advertised.listeners=INTERNAL://kafka-0.kafka.svc.cluster.local:9092
broker.id=0
controller.listener.names=CONTROLLER
controller.quorum.bootstrap.servers=kafka-50.kafka.svc.cluster.local:9093
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
inter.broker.listener.name=INTERNAL
listener.security.protocol.map=INTERNAL:PLAINTEXT,CONTROLLER:PLAINTEXT
listeners=INTERNAL://:9092
log.dirs=/test-kafka-logs/kafka
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
zookeeper.connect=example.zk:2181/kafka
`,
				`controller.listener.names=CONTROLLER
controller.quorum.bootstrap.servers=kafka-50.kafka.svc.cluster.local:9093
inter.broker.listener.name=INTERNAL
listener.security.protocol.map=INTERNAL:PLAINTEXT,CONTROLLER:PLAINTEXT
listeners=CONTROLLER://:9093
log.dirs=/test-kafka-logs/kafka
node.id=50
process.roles=controller
`},
		},
	}

	t.Parallel()
	mockClient := mocks.NewMockClient(gomock.NewController(t))
	mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	for _, test := range testCases {
		test := test

		t.Run(test.testName, func(t *testing.T) {
			r := Reconciler{
				Reconciler: resources.Reconciler{
					Client: mockClient,
					KafkaCluster: &v1beta1.KafkaCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "kafka",
							Namespace: "kafka",
						},
						Spec: v1beta1.KafkaClusterSpec{
							KRaftMode:       true,
							ListenersConfig: test.listenersConfig,
							Brokers:         test.brokers,
							ZKAddresses:     test.zkAddresses,
							ZKPath:          test.zkPath,
						},
					},
				},
			}

			for i, b := range test.brokers {
				quorumVoters, err := generateQuorumVoters(r.KafkaCluster, test.controllerListenerStatus)
				if err != nil {
					t.Error(err)
				}
				quorumBootstrapServers, err := generateQuorumBootstrapServers(r.KafkaCluster, test.controllerListenerStatus)
				if err != nil {
					t.Error(err)
				}

				generatedConfig, err := r.generateBrokerConfig(b, b.BrokerConfig, quorumVoters, quorumBootstrapServers, map[string]v1beta1.ListenerStatusList{},
					test.internalListenerStatuses, test.controllerListenerStatus, nil, "", nil, logr.Discard())
				require.NoError(t, err)

				require.Equal(t, test.expectedBrokerConfigs[i], generatedConfig)
			}
		})
	}
}

func TestGenerateBrokerConfigKRaftMigrationFlags(t *testing.T) {
	t.Parallel()

	mockClient := mocks.NewMockClient(gomock.NewController(t))
	mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	states := []string{"default", "true", "false"}
	for _, nodeID := range states {
		for _, processRoles := range states {
			for _, zkConnect := range states {
				t.Run(strings.Join([]string{"nodeID", nodeID, "processRoles", processRoles, "zkConnect", zkConnect}, "_"), func(t *testing.T) {
					flags := map[string]string{
						kafkautils.MigrationBrokerNodeIdEnabled:       nodeID,
						kafkautils.MigrationBrokerProcessRolesEnabled: processRoles,
						kafkautils.MigrationBrokerZkConnectEnabled:    zkConnect,
					}
					readOnlyConfig := properties.NewProperties()
					for key, value := range flags {
						if value != "default" {
							require.NoError(t, readOnlyConfig.Set(key, value))
						}
					}
					broker := v1beta1.Broker{
						Id:             7,
						ReadOnlyConfig: readOnlyConfig.String(),
						BrokerConfig:   &v1beta1.BrokerConfig{Roles: []string{"broker"}},
					}
					r := Reconciler{
						Reconciler: resources.Reconciler{
							Client: mockClient,
							KafkaCluster: &v1beta1.KafkaCluster{
								ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka"},
								Spec: v1beta1.KafkaClusterSpec{
									KRaftMode:   true,
									Brokers:     []v1beta1.Broker{broker},
									ZKAddresses: []string{"example.zk:2181"},
									ZKPath:      "/kafka",
									ListenersConfig: v1beta1.ListenersConfig{
										InternalListeners: []v1beta1.InternalListenerConfig{
											{
												CommonListenerSpec: v1beta1.CommonListenerSpec{
													Name:                            "internal",
													ContainerPort:                   9092,
													Type:                            v1beta1.SecurityProtocolPlaintext,
													UsedForInnerBrokerCommunication: true,
												},
											},
										},
									},
								},
							},
						},
					}

					generated, err := r.generateBrokerConfig(broker, broker.BrokerConfig, nil, nil, nil, nil, nil, nil, "", nil, logr.Discard())
					require.NoError(t, err)
					config, err := properties.NewFromString(generated)
					require.NoError(t, err)

					for _, expected := range []struct {
						key     string
						value   string
						present bool
					}{
						{kafkautils.KafkaConfigNodeID, "7", nodeID != "false"},
						{kafkautils.KafkaConfigBrokerID, "7", nodeID == "false"},
						{kafkautils.KafkaConfigProcessRoles, "broker", processRoles != "false"},
						{kafkautils.KafkaConfigZooKeeperConnect, "example.zk:2181/kafka", zkConnect == "true"},
					} {
						property, found := config.Get(expected.key)
						require.Equal(t, expected.present, found, expected.key)
						if expected.present {
							require.Equal(t, expected.value, property.Value(), expected.key)
						}
					}
					for key := range flags {
						_, found := config.Get(key)
						require.False(t, found, "operator-only flag %s must not reach Kafka", key)
					}
				})
			}
		}
	}
}

func TestGenerateBrokerConfigKRaftModeSSL(t *testing.T) {
	testCases := []struct {
		testName                 string
		brokers                  []v1beta1.Broker
		listenersConfig          v1beta1.ListenersConfig
		internalListenerStatuses map[string]v1beta1.ListenerStatusList
		controllerListenerStatus map[string]v1beta1.ListenerStatusList
		expectedBrokerConfigs    []string
	}{
		{
			testName: "a Kafka cluster with a mix of broker-only and controller-only nodes; broker-only nodes with multiple mount paths; two internal ssl listeners",
			brokers: []v1beta1.Broker{
				{
					Id: 0,
					BrokerConfig: &v1beta1.BrokerConfig{
						Roles: []string{"broker"},
						StorageConfigs: []v1beta1.StorageConfig{
							{
								MountPath: "/test-kafka-logs",
							},
							{
								MountPath: "/test-kafka-logs-0",
							},
						},
					},
				},
				{
					Id: 500,
					BrokerConfig: &v1beta1.BrokerConfig{
						Roles: []string{"controller"},
						StorageConfigs: []v1beta1.StorageConfig{
							{
								MountPath: "/test-kafka-logs",
							},
						},
					},
				},
			},
			listenersConfig: v1beta1.ListenersConfig{
				InternalListeners: []v1beta1.InternalListenerConfig{
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{
							Type:          v1beta1.SecurityProtocolSSL,
							Name:          "internal",
							ContainerPort: 9092,
							ServerSSLCertSecret: &v1.LocalObjectReference{
								Name: "server-secret",
							},
							SSLClientAuth:                   "none",
							UsedForInnerBrokerCommunication: true,
						},
					},
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{
							Type:          v1beta1.SecurityProtocolSSL,
							Name:          "controller",
							ContainerPort: 9093,
							ServerSSLCertSecret: &v1.LocalObjectReference{
								Name: "server-secret",
							},
							SSLClientAuth: "none",
						},
						UsedForControllerCommunication: true,
					},
				},
			},
			internalListenerStatuses: map[string]v1beta1.ListenerStatusList{
				"internal": {
					{
						Name:    "broker-0",
						Address: "kafka-0.kafka.svc.cluster.local:9092",
					},
					{
						Name:    "broker-500",
						Address: "kafka-500.kafka.svc.cluster.local:9092",
					},
				},
			},
			controllerListenerStatus: map[string]v1beta1.ListenerStatusList{
				"controller": {
					{
						Name:    "broker-0",
						Address: "kafka-0.kafka.svc.cluster.local:9093",
					},
					{
						Name:    "broker-500",
						Address: "kafka-500.kafka.svc.cluster.local:9093",
					},
				},
			},
			expectedBrokerConfigs: []string{
				`advertised.listeners=INTERNAL://kafka-0.kafka.svc.cluster.local:9092
controller.listener.names=CONTROLLER
controller.quorum.voters=500@kafka-500.kafka.svc.cluster.local:9093
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
cruise.control.metrics.reporter.security.protocol=SSL
cruise.control.metrics.reporter.ssl.keystore.location=/var/run/secrets/java.io/keystores/client/keystore.jks
cruise.control.metrics.reporter.ssl.keystore.password=
cruise.control.metrics.reporter.ssl.truststore.location=/var/run/secrets/java.io/keystores/client/truststore.jks
cruise.control.metrics.reporter.ssl.truststore.password=
inter.broker.listener.name=INTERNAL
listener.name.controller.ssl.client.auth=none
listener.name.controller.ssl.keystore.location=/var/run/secrets/java.io/keystores/server/controller/keystore.jks
listener.name.controller.ssl.keystore.password=
listener.name.controller.ssl.keystore.type=JKS
listener.name.controller.ssl.truststore.location=/var/run/secrets/java.io/keystores/server/controller/truststore.jks
listener.name.controller.ssl.truststore.password=
listener.name.controller.ssl.truststore.type=JKS
listener.name.internal.ssl.client.auth=none
listener.name.internal.ssl.keystore.location=/var/run/secrets/java.io/keystores/server/internal/keystore.jks
listener.name.internal.ssl.keystore.password=
listener.name.internal.ssl.keystore.type=JKS
listener.name.internal.ssl.truststore.location=/var/run/secrets/java.io/keystores/server/internal/truststore.jks
listener.name.internal.ssl.truststore.password=
listener.name.internal.ssl.truststore.type=JKS
listener.security.protocol.map=INTERNAL:SSL,CONTROLLER:SSL
listeners=INTERNAL://:9092
log.dirs=/test-kafka-logs/kafka,/test-kafka-logs-0/kafka
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
node.id=0
process.roles=broker
`,
				`controller.listener.names=CONTROLLER
controller.quorum.voters=500@kafka-500.kafka.svc.cluster.local:9093
inter.broker.listener.name=INTERNAL
listener.name.controller.ssl.client.auth=none
listener.name.controller.ssl.keystore.location=/var/run/secrets/java.io/keystores/server/controller/keystore.jks
listener.name.controller.ssl.keystore.password=
listener.name.controller.ssl.keystore.type=JKS
listener.name.controller.ssl.truststore.location=/var/run/secrets/java.io/keystores/server/controller/truststore.jks
listener.name.controller.ssl.truststore.password=
listener.name.controller.ssl.truststore.type=JKS
listener.name.internal.ssl.client.auth=none
listener.name.internal.ssl.keystore.location=/var/run/secrets/java.io/keystores/server/internal/keystore.jks
listener.name.internal.ssl.keystore.password=
listener.name.internal.ssl.keystore.type=JKS
listener.name.internal.ssl.truststore.location=/var/run/secrets/java.io/keystores/server/internal/truststore.jks
listener.name.internal.ssl.truststore.password=
listener.name.internal.ssl.truststore.type=JKS
listener.security.protocol.map=INTERNAL:SSL,CONTROLLER:SSL
listeners=CONTROLLER://:9093
log.dirs=/test-kafka-logs/kafka
node.id=500
process.roles=controller
`},
		},
		{
			testName: "a Kafka cluster with a mix of broker-only and controller-only nodes; broker-only nodes with multiple mount paths; two external ssl listeners",
			brokers: []v1beta1.Broker{
				{
					Id: 0,
					BrokerConfig: &v1beta1.BrokerConfig{
						Roles: []string{"broker"},
						StorageConfigs: []v1beta1.StorageConfig{
							{
								MountPath: "/test-kafka-logs",
							},
							{
								MountPath: "/test-kafka-logs-0",
							},
						},
					},
				},
				{
					Id: 500,
					BrokerConfig: &v1beta1.BrokerConfig{
						Roles: []string{"controller"},
						StorageConfigs: []v1beta1.StorageConfig{
							{
								MountPath: "/test-kafka-logs",
							},
						},
					},
				},
			},
			listenersConfig: v1beta1.ListenersConfig{
				ExternalListeners: []v1beta1.ExternalListenerConfig{
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{
							Type:          v1beta1.SecurityProtocolSSL,
							Name:          "external",
							ContainerPort: 9092,
							ServerSSLCertSecret: &v1.LocalObjectReference{
								Name: "server-secret",
							},
							SSLClientAuth:                   "none",
							UsedForInnerBrokerCommunication: true,
						},
					},
					{
						CommonListenerSpec: v1beta1.CommonListenerSpec{
							Type:          v1beta1.SecurityProtocolSSL,
							Name:          "controller",
							ContainerPort: 9093,
							ServerSSLCertSecret: &v1.LocalObjectReference{
								Name: "server-secret",
							},
							SSLClientAuth: "none",
						},
					},
				},
			},
			internalListenerStatuses: map[string]v1beta1.ListenerStatusList{
				"internal": {
					{
						Name:    "broker-0",
						Address: "kafka-0.kafka.svc.cluster.local:9092",
					},
					{
						Name:    "broker-500",
						Address: "kafka-500.kafka.svc.cluster.local:9092",
					},
				},
			},
			controllerListenerStatus: map[string]v1beta1.ListenerStatusList{
				"controller": {
					{
						Name:    "broker-0",
						Address: "kafka-0.kafka.svc.cluster.local:9093",
					},
					{
						Name:    "broker-500",
						Address: "kafka-500.kafka.svc.cluster.local:9093",
					},
				},
			},
			expectedBrokerConfigs: []string{
				`advertised.listeners=INTERNAL://kafka-0.kafka.svc.cluster.local:9092
controller.quorum.voters=500@kafka-500.kafka.svc.cluster.local:9093
cruise.control.metrics.reporter.bootstrap.servers=kafka-all-broker.kafka.svc.cluster.local:9092
cruise.control.metrics.reporter.kubernetes.mode=true
inter.broker.listener.name=
listener.name.controller.ssl.client.auth=none
listener.name.controller.ssl.keystore.location=/var/run/secrets/java.io/keystores/server/controller/keystore.jks
listener.name.controller.ssl.keystore.password=
listener.name.controller.ssl.keystore.type=JKS
listener.name.controller.ssl.truststore.location=/var/run/secrets/java.io/keystores/server/controller/truststore.jks
listener.name.controller.ssl.truststore.password=
listener.name.controller.ssl.truststore.type=JKS
listener.name.external.ssl.client.auth=none
listener.name.external.ssl.keystore.location=/var/run/secrets/java.io/keystores/server/external/keystore.jks
listener.name.external.ssl.keystore.password=
listener.name.external.ssl.keystore.type=JKS
listener.name.external.ssl.truststore.location=/var/run/secrets/java.io/keystores/server/external/truststore.jks
listener.name.external.ssl.truststore.password=
listener.name.external.ssl.truststore.type=JKS
listener.security.protocol.map=EXTERNAL:SSL,CONTROLLER:SSL
listeners=EXTERNAL://:9092,CONTROLLER://:9093
log.dirs=/test-kafka-logs/kafka,/test-kafka-logs-0/kafka
metric.reporters=com.linkedin.kafka.cruisecontrol.metricsreporter.CruiseControlMetricsReporter
node.id=0
process.roles=broker
`,
				`controller.quorum.voters=500@kafka-500.kafka.svc.cluster.local:9093
inter.broker.listener.name=
listener.name.controller.ssl.client.auth=none
listener.name.controller.ssl.keystore.location=/var/run/secrets/java.io/keystores/server/controller/keystore.jks
listener.name.controller.ssl.keystore.password=
listener.name.controller.ssl.keystore.type=JKS
listener.name.controller.ssl.truststore.location=/var/run/secrets/java.io/keystores/server/controller/truststore.jks
listener.name.controller.ssl.truststore.password=
listener.name.controller.ssl.truststore.type=JKS
listener.name.external.ssl.client.auth=none
listener.name.external.ssl.keystore.location=/var/run/secrets/java.io/keystores/server/external/keystore.jks
listener.name.external.ssl.keystore.password=
listener.name.external.ssl.keystore.type=JKS
listener.name.external.ssl.truststore.location=/var/run/secrets/java.io/keystores/server/external/truststore.jks
listener.name.external.ssl.truststore.password=
listener.name.external.ssl.truststore.type=JKS
listener.security.protocol.map=EXTERNAL:SSL,CONTROLLER:SSL
listeners=EXTERNAL://:9092,CONTROLLER://:9093
log.dirs=/test-kafka-logs/kafka
node.id=500
process.roles=controller
`},
		},
	}
	t.Parallel()
	mockClient := mocks.NewMockClient(gomock.NewController(t))
	mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	for _, test := range testCases {
		test := test
		t.Run(test.testName, func(t *testing.T) {
			r := Reconciler{
				Reconciler: resources.Reconciler{
					Client: mockClient,
					KafkaCluster: &v1beta1.KafkaCluster{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "kafka",
							Namespace: "kafka",
						},
						Spec: v1beta1.KafkaClusterSpec{
							KRaftMode:       true,
							ListenersConfig: test.listenersConfig,
							Brokers:         test.brokers,
						},
					},
				},
			}
			for i, b := range test.brokers {
				quorumVoters, err := generateQuorumVoters(r.KafkaCluster, test.controllerListenerStatus)
				if err != nil {
					t.Error(err)
				}
				quorumBootstrapServers, err := generateQuorumBootstrapServers(r.KafkaCluster, test.controllerListenerStatus)
				if err != nil {
					t.Error(err)
				}
				generatedConfig, err := r.generateBrokerConfig(b, b.BrokerConfig, quorumVoters, quorumBootstrapServers, map[string]v1beta1.ListenerStatusList{},
					test.internalListenerStatuses, test.controllerListenerStatus, nil, "", nil, logr.Discard())
				require.NoError(t, err)

				require.Equal(t, test.expectedBrokerConfigs[i], generatedConfig)
			}
		})
	}
}

func TestIsControllerListenerEntry(t *testing.T) {
	tests := []struct {
		testName               string
		listenerEntry          string
		controllerListenerName string
		expected               bool
	}{
		{
			testName:               "exact controller listener match",
			listenerEntry:          "CONTROLLER://:9093",
			controllerListenerName: "CONTROLLER",
			expected:               true,
		},
		{
			testName:               "case-insensitive match",
			listenerEntry:          "CONTROLLER://:9093",
			controllerListenerName: "controller",
			expected:               true,
		},
		{
			testName:               "prefix collision must not match (CONTROLLER vs CONTROLLER-EXTERNAL)",
			listenerEntry:          "CONTROLLER-EXTERNAL://:9094",
			controllerListenerName: "CONTROLLER",
			expected:               false,
		},
		{
			testName:               "non-controller listener does not match",
			listenerEntry:          "INTERNAL://:9092",
			controllerListenerName: "CONTROLLER",
			expected:               false,
		},
		{
			testName:               "empty controller listener name never matches",
			listenerEntry:          "INTERNAL://:9092",
			controllerListenerName: "",
			expected:               false,
		},
		{
			testName:               "controller name longer than the listener entry does not panic and does not match",
			listenerEntry:          "IB://:9092",
			controllerListenerName: "CONTROLLERLISTENERWITHAVERYLONGNAME",
			expected:               false,
		},
	}

	for _, test := range tests {
		t.Run(test.testName, func(t *testing.T) {
			require.Equal(t, test.expected, isControllerListenerEntry(test.listenerEntry, test.controllerListenerName))
		})
	}
}

func buildLogDirsTestCluster(desiredPaths []string, volumeStates map[string]v1beta1.VolumeState) *v1beta1.KafkaCluster {
	storageConfigs := make([]v1beta1.StorageConfig, 0, len(desiredPaths))
	for _, p := range desiredPaths {
		storageConfigs = append(storageConfigs, v1beta1.StorageConfig{MountPath: p})
	}
	return &v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "kafka", Namespace: "kafka", UID: "cluster-uid"},
		Spec: v1beta1.KafkaClusterSpec{
			ZKAddresses: []string{"example.zk:2181"},
			ListenersConfig: v1beta1.ListenersConfig{
				InternalListeners: []v1beta1.InternalListenerConfig{{
					CommonListenerSpec: v1beta1.CommonListenerSpec{
						Type:                            v1beta1.SecurityProtocolPlaintext,
						Name:                            "internal",
						ContainerPort:                   9092,
						UsedForInnerBrokerCommunication: true,
					},
				}},
			},
			Brokers: []v1beta1.Broker{{
				Id: 0,
				BrokerConfig: &v1beta1.BrokerConfig{
					StorageConfigs: storageConfigs,
				},
			}},
		},
		Status: v1beta1.KafkaClusterStatus{
			BrokersState: map[string]v1beta1.BrokerState{
				"0": {
					GracefulActionState: v1beta1.GracefulActionState{
						VolumeStates: volumeStates,
					},
				},
			},
		},
	}
}

func TestGenerateBrokerConfigRebuildsLogDirsFromPVCsWhenConfigMapMissing(t *testing.T) {
	t.Parallel()

	makePVC := func(cluster *v1beta1.KafkaCluster, name, mountPath string) *v1.PersistentVolumeClaim {
		return makeBoundTestPVC(t, cluster, name, "0", mountPath)
	}
	buildCluster := buildLogDirsTestCluster

	t.Run("draining disk first with numeric PVC storage index ordering (10 after 2)", func(t *testing.T) {
		t.Parallel()
		scheme := runtime.NewScheme()
		require.NoError(t, v1.AddToScheme(scheme))
		require.NoError(t, v1beta1.AddToScheme(scheme))

		cluster := buildCluster(
			[]string{"/kafka-logs-1", "/kafka-logs-2", "/kafka-logs-10"},
			map[string]v1beta1.VolumeState{
				"/kafka-logs-0":  {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRunning},
				"/kafka-logs-1":  {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded},
				"/kafka-logs-2":  {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded},
				"/kafka-logs-10": {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded},
			},
		)
		// Deliberately create PVCs in non-sorted order with random suffixes; index 10 must come after 2.
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			cluster,
			makePVC(cluster, "kafka-0-storage-10-aaa", "/kafka-logs-10"),
			makePVC(cluster, "kafka-0-storage-2-zzz", "/kafka-logs-2"),
			makePVC(cluster, "kafka-0-storage-0-mmm", "/kafka-logs-0"),
			makePVC(cluster, "kafka-0-storage-1-bbb", "/kafka-logs-1"),
		).Build()

		r := Reconciler{Reconciler: resources.Reconciler{Client: c, KafkaCluster: cluster}}
		got, err := r.generateBrokerConfig(
			cluster.Spec.Brokers[0], cluster.Spec.Brokers[0].BrokerConfig,
			nil, nil, nil, nil, nil, nil, "", nil, logr.Discard(),
		)
		require.NoError(t, err)
		props, err := properties.NewFromString(got)
		require.NoError(t, err)
		logDirs, found := props.Get("log.dirs")
		require.True(t, found)
		require.Equal(t, "/kafka-logs-0/kafka,/kafka-logs-1/kafka,/kafka-logs-2/kafka,/kafka-logs-10/kafka", logDirs.Value())
	})

	t.Run("draining disk last with numeric PVC storage index ordering", func(t *testing.T) {
		t.Parallel()
		scheme := runtime.NewScheme()
		require.NoError(t, v1.AddToScheme(scheme))
		require.NoError(t, v1beta1.AddToScheme(scheme))

		cluster := buildCluster(
			[]string{"/kafka-logs-0", "/kafka-logs-2"},
			map[string]v1beta1.VolumeState{
				"/kafka-logs-0":  {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded},
				"/kafka-logs-2":  {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded},
				"/kafka-logs-10": {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRequired},
			},
		)
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			cluster,
			makePVC(cluster, "kafka-0-storage-10-aaa", "/kafka-logs-10"),
			makePVC(cluster, "kafka-0-storage-2-zzz", "/kafka-logs-2"),
			makePVC(cluster, "kafka-0-storage-0-bbb", "/kafka-logs-0"),
		).Build()

		r := Reconciler{Reconciler: resources.Reconciler{Client: c, KafkaCluster: cluster}}
		got, err := r.generateBrokerConfig(
			cluster.Spec.Brokers[0], cluster.Spec.Brokers[0].BrokerConfig,
			nil, nil, nil, nil, nil, nil, "", nil, logr.Discard(),
		)
		require.NoError(t, err)
		props, err := properties.NewFromString(got)
		require.NoError(t, err)
		logDirs, found := props.Get("log.dirs")
		require.True(t, found)
		require.Equal(t, "/kafka-logs-0/kafka,/kafka-logs-2/kafka,/kafka-logs-10/kafka", logDirs.Value())
	})

	t.Run("no draining disk keeps desired storage order unchanged without listing PVCs", func(t *testing.T) {
		t.Parallel()
		scheme := runtime.NewScheme()
		require.NoError(t, v1.AddToScheme(scheme))
		require.NoError(t, v1beta1.AddToScheme(scheme))

		cluster := buildCluster(
			[]string{"/kafka-logs-b", "/kafka-logs-a"},
			map[string]v1beta1.VolumeState{
				"/kafka-logs-b": {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded},
				"/kafka-logs-a": {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded},
			},
		)
		listCalled := false
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			cluster,
			makePVC(cluster, "kafka-0-storage-0-aaa", "/kafka-logs-a"),
			makePVC(cluster, "kafka-0-storage-1-bbb", "/kafka-logs-b"),
		).WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				listCalled = true
				return cl.List(ctx, list, opts...)
			},
		}).Build()

		r := Reconciler{Reconciler: resources.Reconciler{Client: c, KafkaCluster: cluster}}
		got, err := r.generateBrokerConfig(
			cluster.Spec.Brokers[0], cluster.Spec.Brokers[0].BrokerConfig,
			nil, nil, nil, nil, nil, nil, "", nil, logr.Discard(),
		)
		require.NoError(t, err)
		require.False(t, listCalled, "must not list PVCs when no removed disk is retained")
		props, err := properties.NewFromString(got)
		require.NoError(t, err)
		logDirs, found := props.Get("log.dirs")
		require.True(t, found)
		require.Equal(t, "/kafka-logs-b/kafka,/kafka-logs-a/kafka", logDirs.Value())
	})

	t.Run("non-NotFound ConfigMap Get error is returned instead of dropping draining disk", func(t *testing.T) {
		t.Parallel()
		scheme := runtime.NewScheme()
		require.NoError(t, v1.AddToScheme(scheme))
		require.NoError(t, v1beta1.AddToScheme(scheme))

		cluster := buildCluster(
			[]string{"/kafka-logs-0"},
			map[string]v1beta1.VolumeState{
				"/kafka-logs-0": {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded},
				"/kafka-logs-1": {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRunning},
			},
		)
		apiErr := errors.New("simulated apiserver timeout")
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*v1.ConfigMap); ok {
						return apiErr
					}
					return cl.Get(ctx, key, obj, opts...)
				},
			}).Build()

		r := Reconciler{Reconciler: resources.Reconciler{Client: c, KafkaCluster: cluster}}
		_, err := r.generateBrokerConfig(
			cluster.Spec.Brokers[0], cluster.Spec.Brokers[0].BrokerConfig,
			nil, nil, nil, nil, nil, nil, "", nil, logr.Discard(),
		)
		require.ErrorIs(t, err, apiErr)
	})

	t.Run("reused storage index keeps older PVC first in log.dirs", func(t *testing.T) {
		t.Parallel()
		scheme := runtime.NewScheme()
		require.NoError(t, v1.AddToScheme(scheme))
		require.NoError(t, v1beta1.AddToScheme(scheme))

		cluster := buildCluster(
			[]string{"/kafka-logs-old", "/kafka-logs-new"},
			map[string]v1beta1.VolumeState{
				"/kafka-logs-old":   {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded},
				"/kafka-logs-new":   {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded},
				"/kafka-logs-drain": {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRunning},
			},
		)
		t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		oldPVC := makePVC(cluster, "kafka-0-storage-1-zzz", "/kafka-logs-old")
		oldPVC.CreationTimestamp = metav1.NewTime(t0)
		newPVC := makePVC(cluster, "kafka-0-storage-1-aaa", "/kafka-logs-new")
		newPVC.CreationTimestamp = metav1.NewTime(t0.Add(24 * time.Hour))
		drainPVC := makePVC(cluster, "kafka-0-storage-2-bbb", "/kafka-logs-drain")
		drainPVC.CreationTimestamp = metav1.NewTime(t0.Add(48 * time.Hour))

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, drainPVC, newPVC, oldPVC).Build()
		r := Reconciler{Reconciler: resources.Reconciler{Client: c, KafkaCluster: cluster}}
		got, err := r.generateBrokerConfig(
			cluster.Spec.Brokers[0], cluster.Spec.Brokers[0].BrokerConfig,
			nil, nil, nil, nil, nil, nil, "", nil, logr.Discard(),
		)
		require.NoError(t, err)
		props, err := properties.NewFromString(got)
		require.NoError(t, err)
		logDirs, found := props.Get("log.dirs")
		require.True(t, found)
		require.Equal(t, "/kafka-logs-old/kafka,/kafka-logs-new/kafka,/kafka-logs-drain/kafka", logDirs.Value())
	})

	t.Run("older higher-index PVC precedes newer lower-index PVC and unparseable PVC sorts last on same timestamp", func(t *testing.T) {
		t.Parallel()
		scheme := runtime.NewScheme()
		require.NoError(t, v1.AddToScheme(scheme))
		require.NoError(t, v1beta1.AddToScheme(scheme))

		cluster := buildCluster(
			[]string{"/kafka-logs-a", "/kafka-logs-b", "/kafka-logs-c"},
			map[string]v1beta1.VolumeState{
				"/kafka-logs-a":     {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded},
				"/kafka-logs-b":     {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded},
				"/kafka-logs-c":     {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded},
				"/kafka-logs-drain": {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRunning},
			},
		)
		t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		olderHighIdx := makePVC(cluster, "kafka-0-storage-2-old", "/kafka-logs-a")
		olderHighIdx.CreationTimestamp = metav1.NewTime(t0)
		newerLowIdx := makePVC(cluster, "kafka-0-storage-0-new", "/kafka-logs-b")
		newerLowIdx.CreationTimestamp = metav1.NewTime(t0.Add(time.Hour))
		sameTsCustom := makePVC(cluster, "custom-pvc-0", "/kafka-logs-c")
		sameTsCustom.CreationTimestamp = metav1.NewTime(t0.Add(time.Hour))
		drainPVC := makePVC(cluster, "kafka-0-storage-1-drain", "/kafka-logs-drain")
		drainPVC.CreationTimestamp = metav1.NewTime(t0.Add(time.Hour))

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			cluster, sameTsCustom, drainPVC, newerLowIdx, olderHighIdx,
		).Build()
		r := Reconciler{Reconciler: resources.Reconciler{Client: c, KafkaCluster: cluster}}
		got, err := r.generateBrokerConfig(
			cluster.Spec.Brokers[0], cluster.Spec.Brokers[0].BrokerConfig,
			nil, nil, nil, nil, nil, nil, "", nil, logr.Discard(),
		)
		require.NoError(t, err)
		props, err := properties.NewFromString(got)
		require.NoError(t, err)
		logDirs, found := props.Get("log.dirs")
		require.True(t, found)
		require.Equal(t, "/kafka-logs-a/kafka,/kafka-logs-b/kafka,/kafka-logs-drain/kafka,/kafka-logs-c/kafka", logDirs.Value())
	})

	t.Run("PVC list error while rebuilding log.dirs is returned", func(t *testing.T) {
		t.Parallel()
		scheme := runtime.NewScheme()
		require.NoError(t, v1.AddToScheme(scheme))
		require.NoError(t, v1beta1.AddToScheme(scheme))

		cluster := buildCluster(
			[]string{"/kafka-logs-0"},
			map[string]v1beta1.VolumeState{
				"/kafka-logs-0": {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded},
				"/kafka-logs-1": {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRunning},
			},
		)
		listErr := errors.New("simulated pvc list failure")
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*v1.PersistentVolumeClaimList); ok {
						return listErr
					}
					return cl.List(ctx, list, opts...)
				},
			}).Build()

		r := Reconciler{Reconciler: resources.Reconciler{Client: c, KafkaCluster: cluster}}
		_, err := r.generateBrokerConfig(
			cluster.Spec.Brokers[0], cluster.Spec.Brokers[0].BrokerConfig,
			nil, nil, nil, nil, nil, nil, "", nil, logr.Discard(),
		)
		require.ErrorIs(t, err, listErr)
	})
}

func TestGenerateBrokerConfigRepairsStaleLogDirsMissingRetainedRemovedVolume(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	require.NoError(t, v1beta1.AddToScheme(scheme))

	cluster := buildLogDirsTestCluster(
		[]string{"/a", "/c"},
		map[string]v1beta1.VolumeState{
			"/a": {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded},
			"/b": {CruiseControlVolumeState: v1beta1.GracefulDiskRemovalRunning},
			"/c": {CruiseControlVolumeState: v1beta1.GracefulDiskRebalanceSucceeded},
		},
	)
	existingCM := &v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kafka-config-0",
			Namespace: cluster.Namespace,
		},
		Data: map[string]string{
			"broker-config": "log.dirs=/a/kafka,/c/kafka\n",
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		cluster,
		existingCM,
		makeBoundTestPVC(t, cluster, "kafka-0-storage-0-a", "0", "/a"),
		makeBoundTestPVC(t, cluster, "kafka-0-storage-1-b", "0", "/b"),
		makeBoundTestPVC(t, cluster, "kafka-0-storage-2-c", "0", "/c"),
	).Build()

	r := Reconciler{Reconciler: resources.Reconciler{Client: c, KafkaCluster: cluster}}
	got, err := r.generateBrokerConfig(
		cluster.Spec.Brokers[0], cluster.Spec.Brokers[0].BrokerConfig,
		nil, nil, nil, nil, nil, nil, "", nil, logr.Discard(),
	)
	require.NoError(t, err)
	props, err := properties.NewFromString(got)
	require.NoError(t, err)
	logDirs, found := props.Get("log.dirs")
	require.True(t, found)
	require.Equal(t, "/a/kafka,/c/kafka,/b/kafka", logDirs.Value())
}
