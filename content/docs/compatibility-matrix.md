---
title: Supported versions and compatibility matrix
shorttitle: Supported versions
weight: 770
---

This site documents the published Koperator {{< param "latest_version" >}}
release. The images below match its
[source defaults](https://github.com/adobe/koperator/blob/{{< param "latest_version" >}}/api/v1beta1/kafkacluster_types.go).

## Kubernetes versions

The release's Kubernetes version policy sets a minimum of 1.35.0 and a maximum
of 1.37.0. Its CI matrix tests those two versions. See the released
[version configuration](https://github.com/adobe/koperator/blob/{{< param "latest_version" >}}/config/kubernetes-versions.env).
The tutorial uses Kubernetes 1.35.0. This matrix does not certify every managed
Kubernetes distribution or OpenShift version.


## Available Koperator images

> **Note**: Starting from version 0.25.0, Koperator images are published to `ghcr.io/adobe/koperator` instead of `ghcr.io/banzaicloud/kafka-operator`.

|Image|Go version|
|-|-|
|ghcr.io/adobe/koperator:{{< param "latest_version" >}}|1.27|

## Available Apache Kafka images

> **Note**: Starting from version 0.25.0, Kafka images are published to `ghcr.io/adobe/koperator/kafka` instead of `ghcr.io/banzaicloud/kafka`.

|Image|Java version|
|-|-|
|ghcr.io/adobe/koperator/kafka:2.13-3.9.2-jdk21.0.12|21|

## Available JMX Exporter images

|Image|Bytecode target|
|-|-|
|ghcr.io/adobe/koperator/jmx-javaagent:1.5.0|21|

## Available Cruise Control images

|Image|
|-|
|adobe/cruise-control:3.1.0-adbe-20261029|
