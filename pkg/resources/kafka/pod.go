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
	_ "embed"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/banzaicloud/koperator/api/assets"
	apiutil "github.com/banzaicloud/koperator/api/util"
	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/k8sutil"
	"github.com/banzaicloud/koperator/pkg/resources/kafkamonitoring"
	"github.com/banzaicloud/koperator/pkg/resources/templates"
	"github.com/banzaicloud/koperator/pkg/util"
	kafkautils "github.com/banzaicloud/koperator/pkg/util/kafka"
	pkicommon "github.com/banzaicloud/koperator/pkg/util/pki"
)

// ContainerName is the name of the Kafka container in a broker pod.
const ContainerName = "kafka"

var (
	//go:embed wait-for-envoy-sidecar.sh
	envoySidecarScript string
)

func brokerHostName(clusterName string, id int32) string {
	return fmt.Sprintf("%s-%d", clusterName, id)
}

func (r *Reconciler) pod(id int32, brokerConfig *v1beta1.BrokerConfig, pvcs []corev1.PersistentVolumeClaim, standaloneBootstrapControllerID int32, headlessServiceEnabled, leavingDynamicQuorum bool, log logr.Logger) runtime.Object {
	dataVolume, dataVolumeMount := generateDataVolumeAndVolumeMount(pvcs, brokerConfig.StorageConfigs)

	// TODO remove this bash envoy sidecar checker script once sidecar precedence becomes available to Kubernetes(baluchicken)
	command := []string{"bash", "-c", envoySidecarScript}

	// Updating Controller pod names to say "controller"
	podname := fmt.Sprintf("%s-%d-", r.KafkaCluster.Name, id)
	if r.KafkaCluster.Spec.KRaftMode && brokerConfig.IsControllerNode() {
		podname = fmt.Sprintf("%s-controller-%d-", r.KafkaCluster.Name, id)
	}

	kafkaContainer := corev1.Container{
		Name:  ContainerName,
		Image: util.GetBrokerImage(brokerConfig, r.KafkaCluster.Spec.GetClusterImage()),
		Lifecycle: &corev1.Lifecycle{
			PreStop: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"bash", "-c", `
if [[ -n "$ENVOY_SIDECAR_STATUS" ]]; then
  HEALTHYSTATUSCODE="200"
  SC=$(curl -s -o /dev/null -w "%{http_code}" http://localhost:15000/ready)
  if [[ "$SC" == "$HEALTHYSTATUSCODE" ]]; then
    kill -s TERM $(pidof java)
  else
    kill -s KILL $(pidof java)
  fi
else
  kill -s TERM $(pidof java)
fi`},
				},
			},
		},
		SecurityContext: brokerConfig.SecurityContext,
		Env: generateEnvConfig(brokerConfig, []corev1.EnvVar{
			{
				Name:  "CLASSPATH",
				Value: "/opt/kafka/libs/extensions/*",
			},
			{
				Name:  "JMX_EXPORTER_AGENT", // the start script adds it to the options of the Kafka server
				Value: fmt.Sprintf("%s=%d:%sconfig.yaml", jmxExporterJar, MetricsPort, jmxConfigPath),
			},
			// Users set KAFKA_OPTS in envs. The empty default only hides a value from the image, which never had an effect.
			{
				Name: "KAFKA_OPTS",
			},
			{
				Name: "ENVOY_SIDECAR_STATUS",
				ValueFrom: &corev1.EnvVarSource{
					FieldRef: &corev1.ObjectFieldSelector{
						FieldPath: `metadata.annotations['sidecar.istio.io/status']`,
					},
				},
			},
		}),

		Command:      command,
		Ports:        r.generateKafkaContainerPorts(log),
		VolumeMounts: getVolumeMounts(brokerConfig.VolumeMounts, dataVolumeMount, r.KafkaCluster.Spec, r.KafkaCluster.Name),
		Resources:    *brokerConfig.GetResources(),
	}

	if r.KafkaCluster.Spec.KRaftMode && brokerConfig.IsControllerNode() {
		// Readiness reflects quorum membership: the controller pod is Ready only once it reports a
		// leader/follower raft state. Koperator's rolling upgrade waits on this readiness signal so it
		// never restarts the next controller before the previously restarted one has rejoined the
		// metadata quorum. The script runs in readiness mode (fail-closed while not yet in the quorum).
		kafkaContainer.ReadinessProbe = &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"/bin/bash", "-c", "export KRAFT_HEALTH_CHECK_MODE=readiness\n" + assets.KraftControllerHealthcheckSh},
				},
			},
			InitialDelaySeconds: 15,
			PeriodSeconds:       15,
			TimeoutSeconds:      10,
			FailureThreshold:    6,
		}
		kafkaContainer.LivenessProbe = &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"/bin/bash", "-c", assets.KraftControllerHealthcheckSh},
				},
			},
			InitialDelaySeconds: 30,
			PeriodSeconds:       15,
			TimeoutSeconds:      10,
			FailureThreshold:    6,
		}
	} else if port, err := kafkautils.GetBrokerContainerPort(r.KafkaCluster); err != nil {
		log.Error(err, "broker has no readiness check", v1beta1.BrokerIdLabelKey, id)
	} else {
		// Kafka opens this port once it is registered (ZooKeeper) or ready to be unfenced (KRaft). There is no liveness
		// check: it could kill a broker during a long log recovery.
		kafkaContainer.ReadinessProbe = &corev1.Probe{
			ProbeHandler:     corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(port)}},
			PeriodSeconds:    5,
			TimeoutSeconds:   5,
			FailureThreshold: 6,
		}
	}

	pod := &corev1.Pod{
		ObjectMeta: templates.ObjectMetaWithGeneratedNameAndAnnotations(
			podname,
			brokerConfig.GetBrokerLabels(r.KafkaCluster.Name, id, r.KafkaCluster.Spec.KRaftMode),
			brokerConfig.GetBrokerAnnotations(),
			r.KafkaCluster,
		),
		Spec: corev1.PodSpec{
			SecurityContext:               brokerConfig.PodSecurityContext,
			InitContainers:                getInitContainers(brokerConfig, r.KafkaCluster.Spec),
			Affinity:                      getAffinity(brokerConfig, r.KafkaCluster),
			Containers:                    append([]corev1.Container{kafkaContainer}, brokerConfig.Containers...),
			Volumes:                       getVolumes(brokerConfig.Volumes, dataVolume, r.KafkaCluster.Spec, r.KafkaCluster.Name, id),
			RestartPolicy:                 corev1.RestartPolicyNever,
			TerminationGracePeriodSeconds: util.Int64Pointer(brokerConfig.GetTerminationGracePeriod()),
			ImagePullSecrets:              brokerConfig.GetImagePullSecrets(),
			ServiceAccountName:            brokerConfig.GetServiceAccount(),
			Tolerations:                   brokerConfig.GetTolerations(),
			NodeSelector:                  brokerConfig.GetNodeSelector(),
			PriorityClassName:             brokerConfig.GetPriorityClassName(),
		},
	}
	if headlessServiceEnabled {
		pod.Spec.Hostname = brokerHostName(r.KafkaCluster.Name, id)

		if brokerConfig.IsControllerNode() {
			pod.Spec.Subdomain = fmt.Sprintf(kafkautils.HeadlessControllerServiceTemplate, r.KafkaCluster.Name)
		} else {
			pod.Spec.Subdomain = fmt.Sprintf(kafkautils.HeadlessServiceTemplate, r.KafkaCluster.Name)
		}
	}

	if r.KafkaCluster.Spec.KRaftMode {
		for i, container := range pod.Spec.Containers {
			if container.Name == ContainerName {
				// in KRaft mode, all broker nodes within the same Kafka cluster need to use the same cluster ID to format the storage
				addClusterIdEnv(r, pod, i)

				// see how this env var is used in wait-for-envoy-sidecars.sh
				storageMountPaths := brokerConfig.GetStorageMountPaths()
				if storageMountPaths != "" {
					pod.Spec.Containers[i].Env = append(pod.Spec.Containers[i].Env,
						corev1.EnvVar{
							Name:  "LOG_DIRS",
							Value: brokerConfig.GetStorageMountPaths(),
						},
					)
				}

				// see how these env vars are used in wait-for-envoy-sidecars.sh
				addDynamicKRaftQuorumFormatEnv(r, pod, i, id, brokerConfig, standaloneBootstrapControllerID, leavingDynamicQuorum, log)
				break
			}
		}
	}

	return pod
}

func addClusterIdEnv(r *Reconciler, pod *corev1.Pod, i int) {
	// when cluster id env var already present from KafkaCluster, do not add it again
	for _, envVar := range r.KafkaCluster.Spec.Envs {
		if envVar.Name == clusterIDEnvVarName {
			return
		}
	}

	pod.Spec.Containers[i].Env = append(pod.Spec.Containers[i].Env,
		corev1.EnvVar{
			Name:  clusterIDEnvVarName,
			Value: r.KafkaCluster.Status.ClusterID,
		},
	)
}

// addDynamicKRaftQuorumFormatEnv injects the storage-format env vars consumed by
// wait-for-envoy-sidecar.sh when this broker has opted into a dynamic KRaft controller
// quorum (see DynamicKRaftControllerQuorum / shouldUseDynamicKRaftQuorum). When the flag is absent
// or false for this broker, nothing is changed from the static-quorum behavior.
// A leaving broker (absent from spec.Brokers) uses leavingDynamicQuorum derived from its retained
// ConfigMap and always joins with --no-initial-controllers, never --standalone.
func addDynamicKRaftQuorumFormatEnv(r *Reconciler, pod *corev1.Pod, i int, id int32, brokerConfig *v1beta1.BrokerConfig, standaloneBootstrapControllerID int32, leavingDynamicQuorum bool, log logr.Logger) {
	var broker v1beta1.Broker
	found := false
	for _, b := range r.KafkaCluster.Spec.Brokers {
		if b.Id == id {
			broker = b
			found = true
			break
		}
	}
	if found {
		brokerReadOnlyConfig := getBrokerReadOnlyConfig(broker, r.KafkaCluster, log)
		if !shouldUseDynamicKRaftQuorum(brokerReadOnlyConfig) {
			return
		}
	} else if !leavingDynamicQuorum {
		return
	}

	// The lowest-ID controller bootstraps the quorum standalone, but only until the quorum has formed;
	// standaloneBootstrapControllerID is -1 once bootstrapped (see the reconcile loop), so a controller
	// that later reformats a fresh disk joins with --no-initial-controllers and rejoins as an observer
	// rather than bootstrapping a divergent single-voter quorum.
	// A leaving broker (not in spec.Brokers) never bootstraps standalone.
	formatFlag := "--no-initial-controllers"
	if found && brokerConfig.IsControllerNode() && id == standaloneBootstrapControllerID {
		formatFlag = "--standalone"
	}
	pod.Spec.Containers[i].Env = append(pod.Spec.Containers[i].Env,
		corev1.EnvVar{
			Name:  kraftStorageFormatFlagEnvVarName,
			Value: formatFlag,
		},
	)

	// Per Kafka's docs, --feature kraft.version=1 must only be passed when formatting controllers,
	// never brokers.
	if brokerConfig.IsControllerNode() {
		pod.Spec.Containers[i].Env = append(pod.Spec.Containers[i].Env,
			corev1.EnvVar{
				Name:  kraftEnforceDynamicQuorumEnvVarName,
				Value: "true",
			},
		)
	}
}

func (r *Reconciler) generateKafkaContainerPorts(log logr.Logger) []corev1.ContainerPort {
	var kafkaContainerPorts []corev1.ContainerPort

	for _, eListener := range r.KafkaCluster.Spec.ListenersConfig.ExternalListeners {
		if _, ok := r.KafkaCluster.Status.ListenerStatuses.ExternalListeners[eListener.Name]; !ok {
			continue
		}
		kafkaContainerPorts = append(kafkaContainerPorts, corev1.ContainerPort{
			Name:          strings.ReplaceAll(eListener.GetListenerServiceName(), "_", "-"),
			ContainerPort: eListener.ContainerPort,
			Protocol:      corev1.ProtocolTCP,
		})
	}

	for _, iListener := range r.KafkaCluster.Spec.ListenersConfig.InternalListeners {
		kafkaContainerPorts = append(kafkaContainerPorts, corev1.ContainerPort{
			Name:          strings.ReplaceAll(iListener.GetListenerServiceName(), "_", "-"),
			ContainerPort: iListener.ContainerPort,
			Protocol:      corev1.ProtocolTCP,
		})
	}

	kafkaContainerPorts = append(kafkaContainerPorts, r.KafkaCluster.Spec.AdditionalPorts...)

	for _, envVar := range r.KafkaCluster.Spec.Envs {
		if envVar.Name == "JMX_PORT" {
			port, err := strconv.ParseInt(envVar.Value, 10, 32)
			if err != nil {
				log.Error(err, "can't parse JMX_PORT environment variable")
			}

			kafkaContainerPorts = append(kafkaContainerPorts, corev1.ContainerPort{
				Name:          "jmx",
				ContainerPort: int32(port),
				Protocol:      corev1.ProtocolTCP,
			})
			break
		}
	}

	// container port for metrics
	kafkaContainerPorts = append(kafkaContainerPorts, corev1.ContainerPort{
		ContainerPort: 9020,
		Protocol:      corev1.ProtocolTCP,
		Name:          metricsPortName,
	})

	return kafkaContainerPorts
}

func getInitContainers(brokerConfig *v1beta1.BrokerConfig, kafkaClusterSpec v1beta1.KafkaClusterSpec) []corev1.Container {
	initContainers := make([]corev1.Container, 0, len(brokerConfig.InitContainers))
	initContainers = append(initContainers, brokerConfig.InitContainers...)

	initContainers = append(initContainers, []corev1.Container{
		{
			Name:    "cruise-control-reporter",
			Image:   util.GetBrokerMetricsReporterImage(brokerConfig, kafkaClusterSpec),
			Command: []string{"/bin/sh", "-cex", "cp -v /opt/cruise-control/cruise-control/build/dependant-libs/cruise-control-metrics-reporter.jar /opt/kafka/libs/extensions/cruise-control-metrics-reporter.jar"},
			VolumeMounts: []corev1.VolumeMount{{
				Name:      extensionsVolumeName,
				MountPath: "/opt/kafka/libs/extensions",
			}},
			Resources: k8sutil.GetDefaultInitContainerResourceRequirements(),
		},
		{
			Name:    "jmx-exporter",
			Image:   kafkaClusterSpec.MonitoringConfig.GetImage(),
			Command: []string{"cp", kafkaClusterSpec.MonitoringConfig.GetPathToJar(), jmxExporterJar},
			VolumeMounts: []corev1.VolumeMount{
				{
					Name:      jmxVolumeName,
					MountPath: jmxVolumePath,
				},
			},
			Resources: k8sutil.GetDefaultInitContainerResourceRequirements(),
		},
	}...)

	sort.Slice(initContainers, func(i, j int) bool {
		return initContainers[i].Name < initContainers[j].Name
	})

	return initContainers
}

func getVolumeMounts(brokerConfigVolumeMounts, dataVolumeMount []corev1.VolumeMount,
	kafkaClusterSpec v1beta1.KafkaClusterSpec, kafkaClusterName string) []corev1.VolumeMount {
	volumeMounts := make([]corev1.VolumeMount, 0, len(brokerConfigVolumeMounts))
	volumeMounts = append(volumeMounts, brokerConfigVolumeMounts...)

	volumeMounts = append(volumeMounts, dataVolumeMount...)

	if kafkaClusterSpec.IsClientSSLSecretPresent() {
		volumeMounts = append(volumeMounts, generateVolumeMountForClientSSLCerts())
	}

	volumeMounts = append(volumeMounts, generateVolumeMountForListenerCerts(kafkaClusterSpec.ListenersConfig)...)
	volumeMounts = append(volumeMounts, []corev1.VolumeMount{
		{
			Name:      brokerConfigMapVolumeMount,
			MountPath: "/config",
		},
		{
			Name:      extensionsVolumeName,
			MountPath: "/opt/kafka/libs/extensions",
		},
		{
			Name:      jmxVolumeName,
			MountPath: jmxVolumePath,
		},
		{
			Name:      fmt.Sprintf(kafkamonitoring.BrokerJmxTemplate, kafkaClusterName),
			MountPath: jmxConfigPath,
		},
		{
			Name:      "exitfile",
			MountPath: "/var/run/wait",
		},
	}...)

	sort.Slice(volumeMounts, func(i, j int) bool {
		return volumeMounts[i].Name < volumeMounts[j].Name
	})

	return volumeMounts
}

func getVolumes(brokerConfigVolumes, dataVolume []corev1.Volume, kafkaClusterSpec v1beta1.KafkaClusterSpec, kafkaClusterName string, id int32) []corev1.Volume {
	volumes := make([]corev1.Volume, 0, len(brokerConfigVolumes))
	// clone the brokerConfig volumes
	volumes = append(volumes, brokerConfigVolumes...)
	volumes = append(volumes, dataVolume...)

	if kafkaClusterSpec.IsClientSSLSecretPresent() {
		volumes = append(volumes, generateVolumeForClientSSLCert(kafkaClusterSpec, kafkaClusterName))
	}

	volumes = append(volumes, generateVolumesForListenerCerts(kafkaClusterSpec.ListenersConfig, kafkaClusterName)...)
	volumes = append(volumes, []corev1.Volume{
		{
			Name: "exitfile",
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		},
		{
			Name: brokerConfigMapVolumeMount,
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: fmt.Sprintf(brokerConfigTemplate+"-"+"%d", kafkaClusterName, id)},
					DefaultMode:          util.Int32Pointer(0644),
				},
			},
		},
		{
			Name: extensionsVolumeName,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		},
		{
			Name: fmt.Sprintf(kafkamonitoring.BrokerJmxTemplate, kafkaClusterName),
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: fmt.Sprintf(kafkamonitoring.BrokerJmxTemplate, kafkaClusterName)},
					DefaultMode:          util.Int32Pointer(0644),
				},
			},
		},
		{
			Name: jmxVolumeName,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		},
	}...)

	sort.Slice(volumes, func(i, j int) bool {
		return volumes[i].Name < volumes[j].Name
	})

	return volumes
}

// getAffinity returns a default `v1.Affinity` which is generated regarding the `OneBrokerPerNode` value
// or if there is any user Affinity definition provided by the user the latter will be used ignoring the value of `OneBrokerPerNode`
func getAffinity(bc *v1beta1.BrokerConfig, cluster *v1beta1.KafkaCluster) *corev1.Affinity {
	if bc.Affinity == nil {
		return &corev1.Affinity{PodAntiAffinity: generatePodAntiAffinity(cluster.Name, cluster.Spec.OneBrokerPerNode)}
	}
	return bc.Affinity
}

func generatePodAntiAffinity(clusterName string, hardRuleEnabled bool) *corev1.PodAntiAffinity {
	podAntiAffinity := corev1.PodAntiAffinity{}
	if hardRuleEnabled {
		podAntiAffinity = corev1.PodAntiAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{
				{
					LabelSelector: &metav1.LabelSelector{
						MatchLabels: apiutil.LabelsForKafka(clusterName),
					},
					TopologyKey: corev1.LabelHostname,
				},
			},
		}
	} else {
		podAntiAffinity = corev1.PodAntiAffinity{
			PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{
				{
					Weight: int32(100),
					PodAffinityTerm: corev1.PodAffinityTerm{
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: apiutil.LabelsForKafka(clusterName),
						},
						TopologyKey: corev1.LabelHostname,
					},
				},
			},
		}
	}
	return &podAntiAffinity
}

func generateDataVolumeAndVolumeMount(pvcs []corev1.PersistentVolumeClaim, storageConfigs []v1beta1.StorageConfig) ([]corev1.Volume, []corev1.VolumeMount) {
	var volumes []corev1.Volume
	var volumeMounts []corev1.VolumeMount

	// PVC volume mount (pvcs are already sorted by pvc name in 'getCreatedPvcForBroker' function
	for i, pvc := range pvcs {
		volumes = append(volumes, corev1.Volume{
			Name: fmt.Sprintf(kafkaDataVolumeMount+"-"+"%d", i),
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: pvc.Name,
				},
			},
		})
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      fmt.Sprintf(kafkaDataVolumeMount+"-"+"%d", i),
			MountPath: pvc.Annotations[kafkautils.MountPathAnnotationKey],
		})
	}

	// emptyDir volume mounts
	var emptyDirs []v1beta1.StorageConfig
	for i := range storageConfigs {
		if storageConfigs[i].PvcSpec == nil && storageConfigs[i].EmptyDir != nil {
			// pvcSpec has priority over emptyDir and pvcs are handled already above
			emptyDirs = append(emptyDirs, storageConfigs[i])
		}
	}
	sort.Slice(emptyDirs, func(i, j int) bool {
		return emptyDirs[i].MountPath < emptyDirs[j].MountPath
	})

	offset := len(volumes)
	for i := range emptyDirs {
		j := i + offset
		volumes = append(volumes, corev1.Volume{
			Name: fmt.Sprintf(kafkaDataVolumeMount+"-"+"%d", j),
			VolumeSource: corev1.VolumeSource{
				EmptyDir: emptyDirs[i].EmptyDir,
			},
		})
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      fmt.Sprintf(kafkaDataVolumeMount+"-"+"%d", j),
			MountPath: emptyDirs[i].MountPath,
		})
	}

	return volumes, volumeMounts
}

func generateVolumeForListenersCertsFromCommonSpec(commonSpec v1beta1.CommonListenerSpec, clusterName string) corev1.Volume {
	// Use default one if custom has not specified
	secretName := fmt.Sprintf(pkicommon.BrokerServerCertTemplate, clusterName)
	if commonSpec.GetServerSSLCertSecretName() != "" {
		secretName = commonSpec.GetServerSSLCertSecretName()
	}
	return corev1.Volume{
		Name: fmt.Sprintf(listenerSSLCertVolumeNameTemplate, commonSpec.Name),
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName:  secretName,
				DefaultMode: util.Int32Pointer(0644),
			},
		},
	}
}

func generateVolumesForListenerCerts(listenerConfig v1beta1.ListenersConfig, clusterName string) (ret []corev1.Volume) {
	for _, iListener := range listenerConfig.InternalListeners {
		if iListener.Type != v1beta1.SecurityProtocolSSL {
			continue
		}
		ret = append(ret, generateVolumeForListenersCertsFromCommonSpec(iListener.CommonListenerSpec, clusterName))
	}
	for _, eListener := range listenerConfig.ExternalListeners {
		if eListener.Type != v1beta1.SecurityProtocolSSL {
			continue
		}
		ret = append(ret, generateVolumeForListenersCertsFromCommonSpec(eListener.CommonListenerSpec, clusterName))
	}
	return ret
}

func generateVolumeForClientSSLCert(kafkaClusterSpec v1beta1.KafkaClusterSpec, clusterName string) (ret corev1.Volume) {
	// Use default one if custom has not specified
	clientSecretName := fmt.Sprintf(pkicommon.BrokerControllerTemplate, clusterName)
	if kafkaClusterSpec.GetClientSSLCertSecretName() != "" {
		clientSecretName = kafkaClusterSpec.GetClientSSLCertSecretName()
	}
	return corev1.Volume{
		Name: clientKeystoreVolume,
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName:  clientSecretName,
				DefaultMode: util.Int32Pointer(0644),
			},
		},
	}
}

func generateVolumeMountForListenerCerts(listenerConfig v1beta1.ListenersConfig) (ret []corev1.VolumeMount) {
	for _, iListener := range listenerConfig.InternalListeners {
		if iListener.Type != v1beta1.SecurityProtocolSSL {
			continue
		}
		vm := corev1.VolumeMount{
			Name:      fmt.Sprintf(listenerSSLCertVolumeNameTemplate, iListener.Name),
			MountPath: fmt.Sprintf(listenerServerKeyStorePathTemplate, serverKeystorePath, iListener.Name),
		}
		ret = append(ret, vm)
	}
	for _, eListener := range listenerConfig.ExternalListeners {
		if eListener.Type != v1beta1.SecurityProtocolSSL {
			continue
		}
		vm := corev1.VolumeMount{
			Name:      fmt.Sprintf(listenerSSLCertVolumeNameTemplate, eListener.Name),
			MountPath: fmt.Sprintf(listenerServerKeyStorePathTemplate, serverKeystorePath, eListener.Name),
		}
		ret = append(ret, vm)
	}
	return ret
}

func generateVolumeMountForClientSSLCerts() corev1.VolumeMount {
	return corev1.VolumeMount{
		Name:      clientKeystoreVolume,
		MountPath: clientKeystorePath,
	}
}

const (
	jvmPerformanceOptsEnv = "KAFKA_JVM_PERFORMANCE_OPTS"

	// A restarted pod has a new address. Java keeps the old one for this time, and until then the other brokers and
	// controllers cannot reach the pod.
	dnsCacheTTLOption  = "-Dsun.net.inetaddr.ttl="
	dnsCacheTTLSeconds = "5"
)

// withDNSCacheTTL replaces the DNS cache time in the JVM options. Kafka puts KAFKA_OPTS after these options, so a value
// there still wins.
func withDNSCacheTTL(jvmOpts string) string {
	options := slices.DeleteFunc(strings.Fields(jvmOpts), func(option string) bool {
		return strings.HasPrefix(option, dnsCacheTTLOption)
	})
	return strings.Join(append(options, dnsCacheTTLOption+dnsCacheTTLSeconds), " ")
}

// IgnoresDNSCacheTTL reports whether the JVM options of a broker have a DNS cache time that withDNSCacheTTL replaces.
func IgnoresDNSCacheTTL(cluster *v1beta1.KafkaCluster) bool {
	return slices.ContainsFunc(cluster.Spec.Brokers, func(broker v1beta1.Broker) bool {
		brokerConfig, err := broker.GetBrokerConfig(cluster.Spec)
		if err != nil || brokerConfig == nil {
			return false
		}
		jvmOpts := brokerConfig.KafkaJVMPerfOpts
		for _, env := range brokerConfig.Envs {
			if strings.Trim(env.Name, " +") == jvmPerformanceOptsEnv {
				jvmOpts += " " + env.Value
			}
		}
		return slices.ContainsFunc(strings.Fields(jvmOpts), func(option string) bool {
			return strings.HasPrefix(option, dnsCacheTTLOption) && option != dnsCacheTTLOption+dnsCacheTTLSeconds
		})
	})
}

func generateEnvConfig(brokerConfig *v1beta1.BrokerConfig, defaultEnvVars []corev1.EnvVar) []corev1.EnvVar {
	envs := map[string]corev1.EnvVar{}

	for _, v := range defaultEnvVars {
		envs[v.Name] = v
	}

	// merge the env variables
	for _, envVar := range brokerConfig.Envs {
		envVarName := strings.TrimSpace(envVar.Name)
		switch {
		default:
			fallthrough
		case envVar.ValueFrom != nil:
			// append/prepend based on sources is not supported
			envVar.Name = envVarName
			envs[envVarName] = envVar
		case strings.HasPrefix(envVarName, "+"):
			// prepend mode
			envVarName = envVarName[1:]
			if envVarFromMap, ok := envs[envVarName]; ok {
				envVarFromMap.Value = envVar.Value + envVarFromMap.Value
				envs[envVarName] = envVarFromMap
			} else {
				envVar.Name = envVarName
				envs[envVarName] = envVar
			}
		case strings.HasSuffix(envVarName, "+"):
			// append mode
			envVarName = envVarName[:len(envVarName)-1]
			if envVarFromMap, ok := envs[envVarName]; ok {
				envVarFromMap.Value += envVar.Value
				envs[envVarName] = envVarFromMap
			} else {
				envVar.Name = envVarName
				envs[envVarName] = envVar
			}
		}
	}

	if brokerConfig.Log4jConfig != "" {
		if _, configured := envs["KAFKA_LOG4J_OPTS"]; !configured {
			envs["KAFKA_LOG4J_OPTS"] = corev1.EnvVar{
				Name:  "KAFKA_LOG4J_OPTS",
				Value: "-Dlog4j.configuration=file:/config/log4j.properties",
			}
		}
	}

	if _, ok := envs["KAFKA_HEAP_OPTS"]; !ok || brokerConfig.KafkaHeapOpts != "" {
		envs["KAFKA_HEAP_OPTS"] = corev1.EnvVar{
			Name:  "KAFKA_HEAP_OPTS",
			Value: brokerConfig.GetKafkaHeapOpts(),
		}
	}

	jvmOpts := envs[jvmPerformanceOptsEnv]
	if brokerConfig.KafkaJVMPerfOpts != "" || jvmOpts.Value == "" && jvmOpts.ValueFrom == nil {
		jvmOpts = corev1.EnvVar{Name: jvmPerformanceOptsEnv, Value: brokerConfig.GetKafkaPerfJvmOpts()}
	}
	if jvmOpts.ValueFrom == nil { // the operator cannot see a value from a Secret or ConfigMap
		jvmOpts.Value = withDNSCacheTTL(jvmOpts.Value)
	}
	envs[jvmPerformanceOptsEnv] = jvmOpts

	// Sort map values by key to avoid diff in sequence
	keys := make([]string, 0, len(envs))

	for k := range envs {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var mergedEnv []corev1.EnvVar
	for _, k := range keys {
		mergedEnv = append(mergedEnv, envs[k])
	}

	return mergedEnv
}
