---
title: Supported versions and compatibility matrix
shorttitle: Supported versions
weight: 770
---

This site documents the published Koperator {{< param "latest_version" >}}
release. If a table does not say something else, the images below are its
[defaults](https://github.com/adobe/koperator/blob/{{< param "latest_version" >}}/api/v1beta1/kafkacluster_types.go).

## Kubernetes versions

The release's Kubernetes version policy sets a minimum of 1.35.0 and a maximum
of 1.37.0. Its CI matrix tests those two versions. See the released
[version configuration](https://github.com/adobe/koperator/blob/{{< param "latest_version" >}}/config/kubernetes-versions.env).
The tutorial uses Kubernetes 1.37.0. This matrix does not certify every managed
Kubernetes distribution or OpenShift version.

## Available Koperator images

|Image|Go version|
|-|-|
|ghcr.io/adobe/koperator:{{< param "latest_version" >}}|1.27|

## Available Apache Kafka images

|Image|Java version|Used by|
|-|-|-|
|ghcr.io/adobe/koperator/kafka:2.13-3.9.2-jdk21.0.13.1|21|The examples on this site. The newest image with Kafka 3.9.2, for ZooKeeper and KRaft mode.|
|ghcr.io/adobe/koperator/kafka:2.13-3.9.2-jdk21.0.12|21|The default of the operator if you set no `clusterImage`, for ZooKeeper and KRaft mode|
|ghcr.io/adobe/koperator/kafka:2.13-4.2.2|25|The [KRaft samples](https://github.com/adobe/koperator/tree/{{< param "latest_version" >}}/config/samples/kraft). Kafka 4 supports only KRaft mode.|

## Available JMX Exporter images

|Image|Bytecode target|
|-|-|
|ghcr.io/adobe/koperator/jmx-javaagent:1.7.0|21|

## Available Cruise Control images

|Image|
|-|
|adobe/cruise-control:3.1.0-adbe-20261118|

## Default Envoy image

|Image|
|-|
|envoyproxy/envoy:v1.40.2|
