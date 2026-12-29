// Copyright © 2020 Cisco Systems, Inc. and/or its affiliates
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
	"reflect"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"gotest.tools/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/resources"
)

func TestGetAffinity(t *testing.T) {
	defaultPodAntiAffinity := &corev1.Affinity{
		NodeAffinity: nil,
		PodAffinity:  nil,
		PodAntiAffinity: &corev1.PodAntiAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{
				{
					LabelSelector: &metav1.LabelSelector{
						MatchLabels:      map[string]string{v1beta1.AppLabelKey: "kafka", v1beta1.KafkaCRLabelKey: "name"},
						MatchExpressions: nil,
					},
					Namespaces:  nil,
					TopologyKey: "kubernetes.io/hostname",
				},
			},
			PreferredDuringSchedulingIgnoredDuringExecution: nil,
		},
	}

	cluster := v1beta1.KafkaCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: "name",
		},
		Spec: v1beta1.KafkaClusterSpec{
			BrokerConfigGroups: map[string]v1beta1.BrokerConfig{
				"test": {},
			},
		},
		Status: v1beta1.KafkaClusterStatus{},
	}

	// no affinity defined
	nilAffinityBrokerConfig := v1beta1.BrokerConfig{}

	cluster.Spec.OneBrokerPerNode = true
	// expecting old behavior
	affinity := getAffinity(&nilAffinityBrokerConfig, &cluster)
	assert.DeepEqual(t, affinity.PodAntiAffinity, defaultPodAntiAffinity.PodAntiAffinity)

	broker := v1beta1.Broker{
		BrokerConfig: &nilAffinityBrokerConfig,
	}

	mergedAffinityBrokerConfig, _ := broker.GetBrokerConfig(cluster.Spec)

	// expecting old behavior
	affinity = getAffinity(mergedAffinityBrokerConfig, &cluster)
	assert.DeepEqual(t, affinity.PodAntiAffinity, defaultPodAntiAffinity.PodAntiAffinity)

	broker = v1beta1.Broker{
		BrokerConfigGroup: "test",
		BrokerConfig:      &nilAffinityBrokerConfig,
	}

	mergedAffinityBrokerConfig2, _ := broker.GetBrokerConfig(cluster.Spec)

	// expecting old behavior
	affinity = getAffinity(mergedAffinityBrokerConfig2, &cluster)
	assert.DeepEqual(t, affinity.PodAntiAffinity, defaultPodAntiAffinity.PodAntiAffinity)

	nonNilAffinityBrokerConfig := v1beta1.BrokerConfig{Affinity: &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{}}}

	cluster.Spec.OneBrokerPerNode = false
	// still expecting old behavior but with only a preferred anti-affinity
	affinity = getAffinity(&nilAffinityBrokerConfig, &cluster)
	if affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].Weight != int32(100) ||
		len(affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution) != 0 {
		t.Error("Given affinity does not match expectations")
	}

	// should just return what was given as an input
	affinity = getAffinity(&nonNilAffinityBrokerConfig, &cluster)
	assert.DeepEqual(t, affinity, nonNilAffinityBrokerConfig.Affinity.DeepCopy())
}

func Test_generateEnvConfig(t *testing.T) {
	expected := []corev1.EnvVar{
		{Name: "KAFKA_HEAP_OPTS", Value: "-Xmx2G -Xms2G"},
		{Name: "KAFKA_JVM_PERFORMANCE_OPTS", Value: "-server -XX:+UseG1GC -XX:MaxGCPauseMillis=20 -XX:InitiatingHeapOccupancyPercent=35 -XX:+ExplicitGCInvokesConcurrent -Djava.awt.headless=true -Dsun.net.inetaddr.ttl=5"},
		{Name: "a", Value: "global"},
		{Name: "b", Value: "group"},
		{Name: "c", Value: "broker"},
		{Name: "d", Value: "global"},
		{Name: "e", Value: "codegroup"},
		{Name: "f", Value: "broker"},
		{Name: "g", Value: "group"},
		{Name: "h", Value: "broker"},
		{Name: "i", Value: "groupbroker"},
		{Name: "j", Value: "broker"},
		{Name: "k", Value: "brokerglobal group"},
		{Name: "l", Value: "broker group"},
		{Name: "m", Value: "globalgroupbroker"},
		{Name: "n", Value: ""},
		{Name: "o", Value: "brokergroupglobal"},
	}

	broker := v1beta1.Broker{
		Id:                0,
		BrokerConfigGroup: "default",
		BrokerConfig: &v1beta1.BrokerConfig{
			Envs: []corev1.EnvVar{
				{Name: "c", Value: "broker"},
				{Name: "f+ ", Value: "broker"},
				{Name: " h", Value: "broker"},
				{Name: "i+", Value: "broker"},
				{Name: "j", Value: "broker"},
				{Name: " +k", Value: "broker"},
				{Name: "+l", Value: "broker"},
				{Name: "m+ ", Value: "broker"},
				{Name: " +o", Value: "broker"},
			},
		},
	}

	spec := v1beta1.KafkaClusterSpec{
		Envs: []corev1.EnvVar{
			{Name: "a", Value: "global"},
			{Name: "d+", Value: "global"},
			{Name: "g", Value: "global"},
			{Name: "i+", Value: "global"},
			{Name: "j", Value: "global"},
			{Name: "k", Value: "global"},
			{Name: "m+", Value: "global"},
			{Name: "n", Value: ""},
			{Name: " +o ", Value: "global"},
		},
		BrokerConfigGroups: map[string]v1beta1.BrokerConfig{
			"default": {
				Envs: []corev1.EnvVar{
					{Name: "b", Value: "group"},
					{Name: "e+", Value: "group"},
					{Name: "g", Value: "group"},
					{Name: "h", Value: "group"},
					{Name: "i", Value: "group"},
					{Name: "j+ ", Value: "group"},
					{Name: "k+", Value: " group"},
					{Name: "l+ ", Value: " group"},
					{Name: "m+", Value: "group"},
					{Name: "+o ", Value: "group"},
				},
			},
		},
	}

	brokerConfig, err := broker.GetBrokerConfig(spec)
	if err != nil {
		t.Error("GetBrokerConfig failed")
	}

	result := generateEnvConfig(brokerConfig, []corev1.EnvVar{
		{Name: "b", Value: "code"},
		{Name: "e", Value: "code"},
	})
	if err != nil {
		t.Error("Error GetBrokerConfig throw an unexpected error")
	}
	if !reflect.DeepEqual(result, expected) {
		t.Error("Expected:", expected, "Got:", result)
	}
}

func TestVolumesFromTheSpec(t *testing.T) {
	emptyDir := &corev1.EmptyDirVolumeSource{}
	volumes, mounts := generateDataVolumeAndVolumeMount(
		[]corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "claim", Annotations: map[string]string{"mountPath": "/disk"}}}},
		[]v1beta1.StorageConfig{
			{MountPath: "/disk", PvcSpec: &corev1.PersistentVolumeClaimSpec{}, EmptyDir: emptyDir}, // The claim wins.
			{MountPath: "/b", EmptyDir: emptyDir},
			{MountPath: "/a", EmptyDir: emptyDir},
		})
	require.Equal(t, []corev1.VolumeMount{
		{Name: "kafka-data-0", MountPath: "/disk"}, {Name: "kafka-data-1", MountPath: "/a"}, {Name: "kafka-data-2", MountPath: "/b"},
	}, mounts)
	require.Equal(t, "claim", volumes[0].PersistentVolumeClaim.ClaimName)

	own := corev1.Volume{Name: "own"}
	require.Subset(t, getVolumes([]corev1.Volume{own}, volumes, v1beta1.KafkaClusterSpec{}, "kafka", 0), append(volumes, own))
	ownMount := corev1.VolumeMount{Name: "own", MountPath: "/own"}
	require.Subset(t, getVolumeMounts([]corev1.VolumeMount{ownMount}, mounts, v1beta1.KafkaClusterSpec{}, "kafka"), append(mounts, ownMount))
}

func TestClusterIDOfThePod(t *testing.T) {
	for name, tc := range map[string]struct{ envs, want []corev1.EnvVar }{
		"from the status": {[]corev1.EnvVar{{Name: "OTHER", Value: "x"}}, []corev1.EnvVar{{Name: "CLUSTER_ID", Value: "status-id"}}},
		"set by the user": {[]corev1.EnvVar{{Name: "CLUSTER_ID", Value: "own-id"}}, nil},
	} {
		r := &Reconciler{Reconciler: resources.Reconciler{KafkaCluster: &v1beta1.KafkaCluster{
			Spec: v1beta1.KafkaClusterSpec{Envs: tc.envs}, Status: v1beta1.KafkaClusterStatus{ClusterID: "status-id"},
		}}}
		pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{}}}}
		addClusterIdEnv(r, pod, 0)
		require.Equal(t, tc.want, pod.Spec.Containers[0].Env, name)
	}
}

func TestDNSCacheTTLIsAlwaysSet(t *testing.T) {
	const name = "KAFKA_JVM_PERFORMANCE_OPTS"
	defaults := (&v1beta1.BrokerConfig{}).GetKafkaPerfJvmOpts() + " -Dsun.net.inetaddr.ttl=5"
	fromSecret := &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{Key: "opts"}}
	for testName, test := range map[string]struct {
		config   v1beta1.BrokerConfig
		expected corev1.EnvVar
		ignored  bool
	}{
		"defaults":  {expected: corev1.EnvVar{Value: defaults}},
		"empty env": {config: v1beta1.BrokerConfig{Envs: []corev1.EnvVar{{Name: name}}}, expected: corev1.EnvVar{Value: defaults}},
		"own options": {
			config:   v1beta1.BrokerConfig{KafkaJVMPerfOpts: "-server  -Da=b"},
			expected: corev1.EnvVar{Value: "-server -Da=b -Dsun.net.inetaddr.ttl=5"},
		},
		"same value": {
			config:   v1beta1.BrokerConfig{KafkaJVMPerfOpts: "-Dsun.net.inetaddr.ttl=5 -Da=b"},
			expected: corev1.EnvVar{Value: "-Da=b -Dsun.net.inetaddr.ttl=5"},
		},
		"other values": {
			config:   v1beta1.BrokerConfig{KafkaJVMPerfOpts: "-Dsun.net.inetaddr.ttl=60 -Dsun.net.inetaddr.negative.ttl=1 -Dsun.net.inetaddr.ttl=50"},
			expected: corev1.EnvVar{Value: "-Dsun.net.inetaddr.negative.ttl=1 -Dsun.net.inetaddr.ttl=5"},
			ignored:  true,
		},
		"other value in the env": {
			config: v1beta1.BrokerConfig{Envs: []corev1.EnvVar{
				{Name: name, Value: "-server"}, {Name: name + "+", Value: " -Dsun.net.inetaddr.ttl=60"}}},
			expected: corev1.EnvVar{Value: "-server -Dsun.net.inetaddr.ttl=5"},
			ignored:  true,
		},
		"env from a secret": {
			config:   v1beta1.BrokerConfig{Envs: []corev1.EnvVar{{Name: name, ValueFrom: fromSecret}}},
			expected: corev1.EnvVar{ValueFrom: fromSecret},
		},
	} {
		t.Run(testName, func(t *testing.T) {
			test.expected.Name = name
			found := corev1.EnvVar{}
			for _, env := range generateEnvConfig(&test.config, nil) {
				if env.Name == name {
					found = env
				}
			}
			assert.DeepEqual(t, found, test.expected)

			cluster := &v1beta1.KafkaCluster{Spec: v1beta1.KafkaClusterSpec{
				Brokers:            []v1beta1.Broker{{Id: 1}, {Id: 2, BrokerConfigGroup: "group"}},
				BrokerConfigGroups: map[string]v1beta1.BrokerConfig{"group": test.config},
			}}
			assert.Equal(t, IgnoresDNSCacheTTL(cluster), test.ignored)
		})
	}
}

func TestGenerateEnvConfigLogging(t *testing.T) {
	for _, test := range []struct {
		name        string
		config      string
		envs        []corev1.EnvVar
		expected    corev1.EnvVar
		expectFound bool
	}{
		{
			name:        "legacy logging default",
			config:      "log4j.rootLogger=INFO, stdout",
			expected:    corev1.EnvVar{Name: "KAFKA_LOG4J_OPTS", Value: "-Dlog4j.configuration=file:/config/log4j.properties"},
			expectFound: true,
		},
		{
			name:        "explicit Log4j 2 option",
			config:      "rootLogger.level=info",
			envs:        []corev1.EnvVar{{Name: "KAFKA_LOG4J_OPTS", Value: "-Dlog4j2.configurationFile=/config/log4j.properties"}},
			expected:    corev1.EnvVar{Name: "KAFKA_LOG4J_OPTS", Value: "-Dlog4j2.configurationFile=/config/log4j.properties"},
			expectFound: true,
		},
		{
			name:        "explicit option from secret",
			config:      "rootLogger.level=info",
			envs:        []corev1.EnvVar{{Name: "KAFKA_LOG4J_OPTS", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "logging"}, Key: "opts"}}}},
			expected:    corev1.EnvVar{Name: "KAFKA_LOG4J_OPTS", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "logging"}, Key: "opts"}}},
			expectFound: true,
		},
		{
			name: "image logging default without custom config",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := generateEnvConfig(&v1beta1.BrokerConfig{Log4jConfig: test.config, Envs: test.envs}, nil)
			found := false
			for _, env := range result {
				if env.Name == "KAFKA_LOG4J_OPTS" {
					found = true
					assert.DeepEqual(t, env, test.expected)
				}
			}
			assert.Equal(t, found, test.expectFound)
		})
	}
}

func TestAddDynamicKRaftQuorumFormatEnv(t *testing.T) {
	brokers := []v1beta1.Broker{
		{Id: 0, BrokerConfig: &v1beta1.BrokerConfig{Roles: []string{"controller"}}},
		{Id: 1, BrokerConfig: &v1beta1.BrokerConfig{Roles: []string{"controller"}}},
		{Id: 2, BrokerConfig: &v1beta1.BrokerConfig{Roles: []string{"broker", "controller"}}},
		{Id: 100, BrokerConfig: &v1beta1.BrokerConfig{Roles: []string{"broker"}}},
	}

	tests := []struct {
		testName             string
		brokerID             int32
		brokerConfig         *v1beta1.BrokerConfig
		standaloneID         int32
		readOnlyConfig       string
		leavingDynamicQuorum bool
		expectedEnvVars      []corev1.EnvVar
	}{
		{
			testName:        "flag absent injects nothing (today's static-quorum behavior)",
			brokerID:        0,
			standaloneID:    0,
			readOnlyConfig:  "",
			expectedEnvVars: nil,
		},
		{
			testName:        "flag false injects nothing",
			brokerID:        0,
			standaloneID:    0,
			readOnlyConfig:  "kraft.dynamicControllerQuorum.enabled=false",
			expectedEnvVars: nil,
		},
		{
			testName:       "lowest-ID controller-only broker bootstraps standalone",
			brokerID:       0,
			standaloneID:   0,
			readOnlyConfig: "kraft.dynamicControllerQuorum.enabled=true",
			expectedEnvVars: []corev1.EnvVar{
				{Name: "KRAFT_STORAGE_FORMAT_FLAG", Value: "--standalone"},
				{Name: "KRAFT_ENFORCE_DYNAMIC_QUORUM", Value: "true"},
			},
		},
		{
			testName:       "already bootstrapped: lowest-ID controller joins without initial controllers (no split-brain on disk loss)",
			brokerID:       0,
			standaloneID:   -1,
			readOnlyConfig: "kraft.dynamicControllerQuorum.enabled=true",
			expectedEnvVars: []corev1.EnvVar{
				{Name: "KRAFT_STORAGE_FORMAT_FLAG", Value: "--no-initial-controllers"},
				{Name: "KRAFT_ENFORCE_DYNAMIC_QUORUM", Value: "true"},
			},
		},
		{
			testName:       "non-lowest-ID controller-only broker joins without initial controllers",
			brokerID:       1,
			standaloneID:   0,
			readOnlyConfig: "kraft.dynamicControllerQuorum.enabled=true",
			expectedEnvVars: []corev1.EnvVar{
				{Name: "KRAFT_STORAGE_FORMAT_FLAG", Value: "--no-initial-controllers"},
				{Name: "KRAFT_ENFORCE_DYNAMIC_QUORUM", Value: "true"},
			},
		},
		{
			testName:       "combined broker+controller node (not lowest ID) joins without initial controllers, still enforces dynamic quorum",
			brokerID:       2,
			standaloneID:   0,
			readOnlyConfig: "kraft.dynamicControllerQuorum.enabled=true",
			expectedEnvVars: []corev1.EnvVar{
				{Name: "KRAFT_STORAGE_FORMAT_FLAG", Value: "--no-initial-controllers"},
				{Name: "KRAFT_ENFORCE_DYNAMIC_QUORUM", Value: "true"},
			},
		},
		{
			testName:       "broker-only node joins without initial controllers and never enforces the feature flag",
			brokerID:       100,
			standaloneID:   0,
			readOnlyConfig: "kraft.dynamicControllerQuorum.enabled=true",
			expectedEnvVars: []corev1.EnvVar{
				{Name: "KRAFT_STORAGE_FORMAT_FLAG", Value: "--no-initial-controllers"},
			},
		},
		{
			testName:             "leaving combined broker+controller with dynamic quorum joins without initial controllers and never bootstraps standalone",
			brokerID:             200,
			brokerConfig:         &v1beta1.BrokerConfig{Roles: []string{"broker", "controller"}},
			standaloneID:         200,
			leavingDynamicQuorum: true,
			expectedEnvVars: []corev1.EnvVar{
				{Name: "KRAFT_STORAGE_FORMAT_FLAG", Value: "--no-initial-controllers"},
				{Name: "KRAFT_ENFORCE_DYNAMIC_QUORUM", Value: "true"},
			},
		},
		{
			testName:             "leaving combined broker+controller with static quorum injects nothing",
			brokerID:             200,
			brokerConfig:         &v1beta1.BrokerConfig{Roles: []string{"broker", "controller"}},
			standaloneID:         200,
			leavingDynamicQuorum: false,
			expectedEnvVars:      nil,
		},
	}

	for _, test := range tests {
		t.Run(test.testName, func(t *testing.T) {
			for i, b := range brokers {
				if b.Id == test.brokerID {
					brokers[i].ReadOnlyConfig = test.readOnlyConfig
				} else {
					brokers[i].ReadOnlyConfig = ""
				}
			}

			r := &Reconciler{
				Reconciler: resources.Reconciler{
					KafkaCluster: &v1beta1.KafkaCluster{
						Spec: v1beta1.KafkaClusterSpec{KRaftMode: true, Brokers: brokers},
					},
				},
			}

			brokerConfig := test.brokerConfig
			if brokerConfig == nil {
				for _, b := range brokers {
					if b.Id == test.brokerID {
						brokerConfig = b.BrokerConfig
					}
				}
			}

			pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{}}}}
			addDynamicKRaftQuorumFormatEnv(r, pod, 0, test.brokerID, brokerConfig, test.standaloneID, test.leavingDynamicQuorum, logr.Discard())

			if !reflect.DeepEqual(pod.Spec.Containers[0].Env, test.expectedEnvVars) {
				t.Error("Expected:", test.expectedEnvVars, "Got:", pod.Spec.Containers[0].Env)
			}
		})
	}
}

// A broker is ready once its port is open. Nodes with the controller role keep their quorum check.
func TestBrokerReadinessCheck(t *testing.T) {
	t.Parallel()
	listeners := v1beta1.ListenersConfig{InternalListeners: []v1beta1.InternalListenerConfig{
		{CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "controller", ContainerPort: 29093}, UsedForControllerCommunication: true},
		{CommonListenerSpec: v1beta1.CommonListenerSpec{Name: "internal", ContainerPort: 29092, UsedForInnerBrokerCommunication: true}},
	}}
	for _, tc := range []struct {
		name      string
		kRaft     bool
		roles     []string
		wantCheck bool
	}{
		{name: "ZooKeeper", wantCheck: true},
		{name: "KRaft broker", kRaft: true, roles: []string{"broker"}, wantCheck: true},
		{name: "KRaft controller", kRaft: true, roles: []string{"controller"}},
		{name: "KRaft combined", kRaft: true, roles: []string{"controller", "broker"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cluster := &v1beta1.KafkaCluster{Spec: v1beta1.KafkaClusterSpec{KRaftMode: tc.kRaft, ListenersConfig: listeners}}
			r := &Reconciler{Reconciler: resources.Reconciler{KafkaCluster: cluster}}
			kafka := r.pod(0, &v1beta1.BrokerConfig{Roles: tc.roles}, nil, -1, false, false, logr.Discard()).(*corev1.Pod).Spec.Containers[0]

			require.NotNil(t, kafka.ReadinessProbe)
			if !tc.wantCheck {
				require.NotNil(t, kafka.ReadinessProbe.Exec)
				return
			}
			require.Equal(t, &corev1.TCPSocketAction{Port: intstr.FromInt32(29092)}, kafka.ReadinessProbe.TCPSocket)
			require.Nil(t, kafka.LivenessProbe)
		})
	}
}
