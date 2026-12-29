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

package cruisecontrol

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/banzaicloud/koperator/api/v1beta1"
	properties "github.com/banzaicloud/koperator/properties/pkg"
)

func TestConfigMapTopicConfigProvider(t *testing.T) {
	const legacyProvider = "com.linkedin.kafka.cruisecontrol.config.KafkaTopicConfigProvider"
	const adminProvider = "com.linkedin.kafka.cruisecontrol.config.KafkaAdminTopicConfigProvider"
	testCases := []struct {
		name     string
		kraft    bool
		provider string
		want     string
		warn     bool
	}{
		{name: "ZooKeeper migrates removed provider", provider: legacyProvider, want: adminProvider, warn: true},
		{name: "ZooKeeper preserves custom provider", provider: "example.CustomTopicConfigProvider", want: "example.CustomTopicConfigProvider"},
		{name: "ZooKeeper preserves Admin provider", provider: adminProvider, want: adminProvider},
		{name: "KRaft still uses Admin provider", kraft: true, provider: legacyProvider, want: adminProvider, warn: true},
	}

	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			cluster := &v1beta1.KafkaCluster{
				Spec: v1beta1.KafkaClusterSpec{
					KRaftMode: test.kraft,
					ListenersConfig: v1beta1.ListenersConfig{
						InternalListeners: []v1beta1.InternalListenerConfig{
							{ContainerPort: 9092, UsedForInnerBrokerCommunication: true},
						},
					},
					CruiseControlConfig: v1beta1.CruiseControlConfig{
						Config: "topic.config.provider.class=" + test.provider,
					},
				},
			}
			logger, captured := newCapturingLogger()
			config := New(nil, cluster, nil).configMap("", "", logger).(*v1.ConfigMap)
			generated, err := properties.NewFromString(config.Data["cruisecontrol.properties"])
			if err != nil {
				t.Fatal(err)
			}
			provider, found := generated.Get("topic.config.provider.class")
			if !found || provider.Value() != test.want {
				t.Errorf("topic config provider = %q, want %q", provider.Value(), test.want)
			}
			if got := strings.Contains(captured.String(), "WARNING:"); got != test.warn {
				t.Errorf("migration warning = %t, want %t; logs:\n%s", got, test.warn, captured.String())
			}
			if test.warn && (!strings.Contains(captured.String(), legacyProvider) || !strings.Contains(captured.String(), adminProvider)) {
				t.Errorf("migration warning must identify the configured and replacement providers; logs:\n%s", captured.String())
			}
		})
	}
}

func TestConfigMapLog4jCompatibility(t *testing.T) {
	cluster := &v1beta1.KafkaCluster{
		Spec: v1beta1.KafkaClusterSpec{
			ListenersConfig: v1beta1.ListenersConfig{
				InternalListeners: []v1beta1.InternalListenerConfig{
					{ContainerPort: 9092, UsedForInnerBrokerCommunication: true},
				},
			},
		},
	}
	reconciler := New(nil, cluster, nil)
	defaultConfig := reconciler.configMap("", "", logr.Discard()).(*v1.ConfigMap)
	defaultLogging := defaultConfig.Data["log4j2.properties"]
	if defaultLogging == "" {
		t.Fatal("default logging configuration must be mounted as log4j2.properties")
	}
	if defaultConfig.Data["log4j.properties"] != defaultLogging {
		t.Fatal("legacy logging filename must contain the same configuration")
	}

	const customLogging = "rootLogger.level=DEBUG\n"
	cluster.Spec.CruiseControlConfig.Log4jConfig = customLogging
	customConfig := reconciler.configMap("", "", logr.Discard()).(*v1.ConfigMap)
	for _, filename := range []string{"log4j2.properties", "log4j.properties"} {
		if got := customConfig.Data[filename]; got != customLogging {
			t.Errorf("%s = %q, want custom logging configuration", filename, got)
		}
	}
	defaultAnnotations := GeneratePodAnnotations(nil, defaultConfig.Data)
	customAnnotations := GeneratePodAnnotations(nil, customConfig.Data)
	if defaultAnnotations["cruiseControlLogConfig.json"] == customAnnotations["cruiseControlLogConfig.json"] {
		t.Error("changing logging configuration must change the deployment rollout hash")
	}
}

func TestGeneratePodAnnotationsLog4j2Rollout(t *testing.T) {
	const logging = "rootLogger.level=INFO\n"
	legacy := GeneratePodAnnotations(nil, map[string]string{
		"log4j.properties": logging,
	})
	current := GeneratePodAnnotations(nil, map[string]string{
		"log4j.properties":  logging,
		"log4j2.properties": logging,
	})
	if legacy["cruiseControlLogConfig.json"] == current["cruiseControlLogConfig.json"] {
		t.Error("adding the current logging filename must trigger a deployment rollout")
	}
}

// capacityEntry is one broker of a capacity.json. The disk is a map for JBOD, and one number without JBOD.
func capacityEntry(id string, disk any, cpu, networkIn, networkOut string) map[string]any {
	return map[string]any{
		"brokerId": id,
		"capacity": map[string]any{"DISK": disk, "CPU": cpu, "NW_IN": networkIn, "NW_OUT": networkOut},
		"doc":      "Capacity unit used for disk is in MB, cpu is in percentage, network throughput is in KB.",
	}
}

func capacityJSON(t *testing.T, entries ...map[string]any) string {
	t.Helper()
	result, err := json.Marshal(map[string]any{"brokerCapacities": entries})
	require.NoError(t, err)
	return string(result)
}

func capacityConfigMap(t *testing.T, entries ...map[string]any) *v1.ConfigMap {
	t.Helper()
	return &v1.ConfigMap{Data: map[string]string{"capacity.json": capacityJSON(t, entries...)}}
}

func pvcStorage(path, size string) []v1beta1.StorageConfig {
	return []v1beta1.StorageConfig{{
		MountPath: path,
		PvcSpec: &v1.PersistentVolumeClaimSpec{Resources: v1.VolumeResourceRequirements{
			Requests: v1.ResourceList{v1.ResourceStorage: resource.MustParse(size)},
		}},
	}}
}

func twoCPUs() *v1.ResourceRequirements {
	return &v1.ResourceRequirements{Limits: v1.ResourceList{v1.ResourceCPU: resource.MustParse("2")}}
}

// diskRemoval is the state of a broker with a disk that is no longer in the spec.
func diskRemoval(state v1beta1.CruiseControlVolumeState) v1beta1.BrokerState {
	return v1beta1.BrokerState{GracefulActionState: v1beta1.GracefulActionState{
		VolumeStates: map[string]v1beta1.VolumeState{"/kafka-logs3": {CruiseControlVolumeState: state}},
	}}
}

// clusterWithoutDisk3 has a broker 0 with the disk /kafka-logs1. Its disk /kafka-logs3 is only in the status.
func clusterWithoutDisk3(state v1beta1.CruiseControlVolumeState) *v1beta1.KafkaCluster {
	return &v1beta1.KafkaCluster{
		Spec: v1beta1.KafkaClusterSpec{Brokers: []v1beta1.Broker{
			{Id: 0, BrokerConfig: &v1beta1.BrokerConfig{StorageConfigs: pvcStorage("/kafka-logs1", "10Gi")}},
		}},
		Status: v1beta1.KafkaClusterStatus{BrokersState: map[string]v1beta1.BrokerState{"0": diskRemoval(state)}},
	}
}

func TestGenerateCapacityConfig_JBOD(t *testing.T) {
	t.Parallel()
	const group, network = "default", "125000"
	groupDisk := map[string]string{"/path-from-default/kafka": "10737"}
	brokers := func(last ...v1beta1.Broker) []v1beta1.Broker {
		return append([]v1beta1.Broker{
			{Id: 0, BrokerConfigGroup: group, BrokerConfig: &v1beta1.BrokerConfig{Resources: twoCPUs()}},
			{Id: 1, BrokerConfigGroup: group},
		}, last...)
	}
	expected := func(last ...map[string]any) []map[string]any {
		return append([]map[string]any{
			capacityEntry("0", groupDisk, "200", network, network),
			capacityEntry("1", groupDisk, "150", network, network),
		}, last...)
	}

	for _, test := range []struct {
		name      string
		groupSize string
		brokers   []v1beta1.Broker
		status    []string
		expected  []map[string]any
	}{
		{
			name:      "a disk of the group and a disk of the broker",
			groupSize: "10Gi",
			brokers: brokers(v1beta1.Broker{Id: 3, BrokerConfigGroup: group,
				BrokerConfig: &v1beta1.BrokerConfig{StorageConfigs: pvcStorage("/path1", "10Gi")}}),
			status: []string{"0", "1", "3"},
			expected: expected(capacityEntry("3",
				map[string]string{"/path1/kafka": "10737", "/path-from-default/kafka": "10737"}, "150", network, network)),
		},
		{
			name:      "a broker that is only in the status",
			groupSize: "10Gi",
			brokers:   brokers(),
			status:    []string{"0", "1", "4"},
			expected:  expected(capacityEntry("4", map[string]string{"/kafka-logs/kafka": "10737"}, "100", network, network)),
		},
		{
			name:      "the smallest disk",
			groupSize: "1Mi",
			brokers:   []v1beta1.Broker{{Id: 0, BrokerConfigGroup: group}},
			status:    []string{"0"},
			expected: []map[string]any{
				capacityEntry("0", map[string]string{"/path-from-default/kafka": "1"}, "150", network, network)},
		},
		{
			name:      "a disk that is too small",
			groupSize: "500Ki",
			brokers:   []v1beta1.Broker{{Id: 0, BrokerConfigGroup: group}},
			status:    []string{"0"},
		},
		{
			name:      "a broker without a group",
			groupSize: "10Gi",
			brokers: brokers(v1beta1.Broker{Id: 3, BrokerConfig: &v1beta1.BrokerConfig{
				NetworkConfig:  &v1beta1.NetworkConfig{IncomingNetworkThroughPut: "200", OutgoingNetworkThroughPut: "300"},
				StorageConfigs: pvcStorage("/path1", "10Gi"),
			}}),
			status:   []string{"0", "1", "3"},
			expected: expected(capacityEntry("3", map[string]string{"/path1/kafka": "10737"}, "150", "200", "300")),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cluster := &v1beta1.KafkaCluster{
				Spec: v1beta1.KafkaClusterSpec{
					BrokerConfigGroups: map[string]v1beta1.BrokerConfig{
						group: {StorageConfigs: pvcStorage("/path-from-default", test.groupSize)}},
					Brokers: test.brokers,
				},
				Status: v1beta1.KafkaClusterStatus{BrokersState: map[string]v1beta1.BrokerState{}},
			}
			for _, id := range test.status {
				cluster.Status.BrokersState[id] = v1beta1.BrokerState{}
			}
			actual, err := GenerateCapacityConfig(cluster, logr.Discard(), nil, nil)
			if test.expected == nil {
				require.ErrorContains(t, err, "less than the minimum")
				return
			}
			require.NoError(t, err)
			require.JSONEq(t, capacityJSON(t, test.expected...), actual)
		})
	}
}

// Cruise Control needs the capacity of a disk as long as Kafka uses it. Without it, it fails with "Missing disk
// information". So the disk stays until its removal or rebalance has ended, as in kafkautils.KeepRemovedVolume.
func TestGenerateCapacityConfigKeepsDiskPendingRemoval(t *testing.T) {
	for state, keep := range map[v1beta1.CruiseControlVolumeState]bool{
		v1beta1.GracefulDiskRemovalRequired:           true,
		v1beta1.GracefulDiskRemovalRunning:            true,
		v1beta1.GracefulDiskRemovalScheduled:          true,
		v1beta1.GracefulDiskRemovalCompletedWithError: true,
		v1beta1.GracefulDiskRemovalPaused:             true,
		// Kept until the state is deleted together with the PVC.
		v1beta1.GracefulDiskRemovalSucceeded:            true,
		v1beta1.GracefulDiskRebalanceRequired:           true,
		v1beta1.GracefulDiskRebalanceRunning:            true,
		v1beta1.GracefulDiskRebalanceScheduled:          true,
		v1beta1.GracefulDiskRebalanceCompletedWithError: true,
		v1beta1.GracefulDiskRebalancePaused:             true,
		v1beta1.GracefulDiskRebalanceSucceeded:          false,
	} {
		t.Run(string(state), func(t *testing.T) {
			disks := map[string]string{"/kafka-logs1/kafka": "10737", "/kafka-logs3/kafka": "20000"}
			old := capacityConfigMap(t, capacityEntry("0", disks, "100", "125000", "125000"))
			actual, err := GenerateCapacityConfig(clusterWithoutDisk3(state), logr.Discard(), old, nil)
			require.NoError(t, err)
			if !keep {
				delete(disks, "/kafka-logs3/kafka")
			}
			require.JSONEq(t, capacityJSON(t, capacityEntry("0", disks, "150", "125000", "125000")), actual)
		})
	}
}

// An error would block Cruise Control until a person edits the ConfigMap, because nothing else writes the missing size.
// So the disk gets another capacity, and the log says so.
func TestGenerateCapacityConfigFallsBackWhenExactCapacityIsUnavailable(t *testing.T) {
	const state = v1beta1.GracefulDiskRemovalRunning
	withoutDisks := clusterWithoutDisk3(state)
	withoutDisks.Spec.Brokers[0].BrokerConfig.StorageConfigs = nil

	for _, test := range []struct {
		name      string
		cluster   *v1beta1.KafkaCluster
		oldConfig *v1.ConfigMap
		expected  map[string]string
	}{
		{name: "configmap unavailable"},
		{name: "capacity json unavailable", oldConfig: &v1.ConfigMap{}},
		{name: "capacity json malformed", oldConfig: &v1.ConfigMap{Data: map[string]string{"capacity.json": "{"}}},
		{name: "pending disk missing", oldConfig: capacityConfigMap(t,
			capacityEntry("0", map[string]string{"/kafka-logs1/kafka": "10737"}, "100", "125000", "125000"))},
		{name: "no other disk", cluster: withoutDisks, expected: map[string]string{"/kafka-logs3/kafka": "1"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.cluster == nil {
				test.cluster = clusterWithoutDisk3(state)
				test.expected = map[string]string{"/kafka-logs1/kafka": "10737", "/kafka-logs3/kafka": "10737"}
			}
			log, captured := newCapturingLogger()
			actual, err := GenerateCapacityConfig(test.cluster, log, test.oldConfig, nil)
			require.NoError(t, err)
			require.JSONEq(t, capacityJSON(t, capacityEntry("0", test.expected, "150", "125000", "125000")), actual)
			for _, want := range []string{ErrCapacityDegraded.Error(), `"mountPath"="/kafka-logs3"`, string(state),
				`"fallbackCapacityMB"="` + test.expected["/kafka-logs3/kafka"] + `"`} {
				require.Contains(t, captured.String(), want)
			}
		})
	}
}

// Broker 1 leaves the cluster, and keeps its old entry without JBOD. Broker 0 loses a disk: its entry comes from the
// spec, only the size of the disk comes from the old entry. The result must not change at the next reconcile, because
// another ConfigMap restarts Cruise Control during the removal.
func TestGenerateCapacityConfigUsesOldBrokerEntries(t *testing.T) {
	cluster := clusterWithoutDisk3(v1beta1.GracefulDiskRemovalRunning)
	cluster.Spec.Brokers[0].BrokerConfig.Resources = twoCPUs()
	cluster.Status.BrokersState["1"] = v1beta1.BrokerState{
		GracefulActionState: v1beta1.GracefulActionState{CruiseControlState: v1beta1.GracefulDownscaleRunning}}

	disks := map[string]string{"/kafka-logs1/kafka": "10737", "/kafka-logs3/kafka": "20000"}
	leaving := capacityEntry("1", "500000", "300", "250000", "260000")
	leaving["doc"] = "one disk"
	old := capacityConfigMap(t, leaving, capacityEntry("0", disks, "999", "1", "2"))

	first, err := GenerateCapacityConfig(cluster, logr.Discard(), old, nil)
	require.NoError(t, err)
	require.JSONEq(t, capacityJSON(t, capacityEntry("0", disks, "200", "125000", "125000"), leaving), first)

	second, err := GenerateCapacityConfig(cluster, logr.Discard(),
		&v1.ConfigMap{Data: map[string]string{"capacity.json": first}}, nil)
	require.NoError(t, err)
	require.Equal(t, first, second)
}

// newCapturingLogger returns a logger that records everything written to it, so tests can assert that
// a deliberately non-fatal degradation is still reported to the operator.
func newCapturingLogger() (logr.Logger, *strings.Builder) {
	captured := &strings.Builder{}
	logger := funcr.New(func(prefix, args string) {
		captured.WriteString(prefix + args + "\n")
	}, funcr.Options{})
	return logger, captured
}

func TestGenerateCapacityConfigWithUserProvidedInput(t *testing.T) {
	t.Parallel()
	generated := []map[string]any{
		capacityEntry("2", map[string]string{}, "200", "125000", "125000"),
		capacityEntry("4", map[string]string{"/path1/kafka": "100"}, "200", "125000", "125000"),
	}
	cluster := v1beta1.KafkaCluster{
		Spec: v1beta1.KafkaClusterSpec{Brokers: []v1beta1.Broker{
			{Id: 0, BrokerConfig: &v1beta1.BrokerConfig{Resources: twoCPUs()}},
			{Id: 1, BrokerConfig: &v1beta1.BrokerConfig{Resources: twoCPUs()}},
			{Id: 2, BrokerConfig: &v1beta1.BrokerConfig{Resources: twoCPUs()}},
			{Id: 4, BrokerConfig: &v1beta1.BrokerConfig{Resources: twoCPUs(), StorageConfigs: pvcStorage("/path1", "100M")}},
		}},
		Status: v1beta1.KafkaClusterStatus{BrokersState: map[string]v1beta1.BrokerState{"0": {}, "1": {}, "2": {}, "4": {}}},
	}

	for name, disks := range map[string][3]any{
		"JBOD": {
			map[string]string{"/tmp/kafka-logs": "500000"},
			map[string]string{"/tmp/kafka-logs-1": "250000", "/tmp/kafka-logs-2": "250000"},
			map[string]string{"/tmp/kafka-logs-1": "100000", "/tmp/kafka-logs-2": "50000"},
		},
		"without JBOD": {"500000", "250000", "100000"},
	} {
		user := []map[string]any{
			capacityEntry("0", disks[0], "100", "50000", "50000"),
			capacityEntry("1", disks[1], "100", "50000", "50000"),
		}
		user[0]["doc"] = "from the user"
		withDefault := append([]map[string]any{capacityEntry("-1", disks[2], "100", "10000", "10000")}, user...)

		t.Run(name, func(t *testing.T) {
			cluster := cluster.DeepCopy()
			cluster.Spec.CruiseControlConfig.CapacityConfig = capacityJSON(t, user...)
			actual, err := GenerateCapacityConfig(cluster, logr.Discard(), nil, nil)
			require.NoError(t, err)
			require.JSONEq(t, capacityJSON(t, append(user, generated...)...), actual)
		})
		t.Run(name+" and a default for all brokers", func(t *testing.T) {
			cluster := cluster.DeepCopy()
			cluster.Spec.CruiseControlConfig.CapacityConfig = capacityJSON(t, withDefault...)
			actual, err := GenerateCapacityConfig(cluster, logr.Discard(), nil, nil)
			require.NoError(t, err)
			require.Equal(t, cluster.Spec.CruiseControlConfig.CapacityConfig, actual)
		})
	}
}

func TestConfigMapInvalidConfigDoesNotLogConfigValue(t *testing.T) {
	const secretValue = "super-secret-cc-password"
	cluster := &v1beta1.KafkaCluster{
		Spec: v1beta1.KafkaClusterSpec{
			ListenersConfig: v1beta1.ListenersConfig{
				InternalListeners: []v1beta1.InternalListenerConfig{
					{ContainerPort: 9092, UsedForInnerBrokerCommunication: true},
				},
			},
			CruiseControlConfig: v1beta1.CruiseControlConfig{
				Config: "ssl.keystore.password=" + secretValue + "\n=malformed",
			},
		},
	}

	logger, captured := newCapturingLogger()
	_ = New(nil, cluster, nil).configMap("", "", logger)

	logged := captured.String()
	if !strings.Contains(logged, "parsing Cruise Control configuration failed") {
		t.Fatalf("expected parse error log, got: %s", logged)
	}
	if strings.Contains(logged, secretValue) {
		t.Fatalf("log line must not include Cruise Control config value, got: %s", logged)
	}
	if strings.Contains(logged, `"config"`) {
		t.Fatalf("log line must not include config key, got: %s", logged)
	}
}

// The size limit of an emptyDir is optional, but without it nobody knows the capacity of the disk.
func TestGenerateCapacityConfigNeedsSizeOfEmptyDir(t *testing.T) {
	cluster := v1beta1.KafkaCluster{
		Spec: v1beta1.KafkaClusterSpec{Brokers: []v1beta1.Broker{{Id: 0, BrokerConfig: &v1beta1.BrokerConfig{
			StorageConfigs: []v1beta1.StorageConfig{{MountPath: "/kafka-logs", EmptyDir: &v1.EmptyDirVolumeSource{}}},
		}}}},
		Status: v1beta1.KafkaClusterStatus{BrokersState: map[string]v1beta1.BrokerState{"0": {}}},
	}
	_, err := GenerateCapacityConfig(&cluster, logr.Discard(), nil, nil)
	require.ErrorContains(t, err, "emptyDir.sizeLimit")
}
