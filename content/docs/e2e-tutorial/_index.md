---
title: Kafka on Kubernetes - The Hard Way
shorttitle: E2E Tutorial
weight: 990
---

Inspired by Kelsey Hightower's [kubernetes-the-hard-way](https://github.com/kelseyhightower/kubernetes-the-hard-way), this comprehensive tutorial walks you through setting up a complete Kafka environment on Kubernetes using the Koperator from scratch. The manifests and the tests are in [e2e-tutorial/files](https://github.com/adobe/koperator/tree/gh-pages/content/docs/e2e-tutorial/files), which you download in the first section.

## What You'll Learn

This tutorial will teach you how to:

- Set up a multi-node Kubernetes cluster using kind
- Install and configure all required dependencies manually
- Deploy a demonstration Kafka cluster with monitoring
- Test and validate your Kafka deployment
- Handle disaster recovery scenarios
- Troubleshoot common issues

## Why "The Hard Way"?

This tutorial is called "the hard way" because it walks through each step manually rather than using automated scripts or simplified configurations. This approach helps you understand:

- How each component works and interacts with others
- The dependencies and relationships between services
- How to troubleshoot when things go wrong
- The complete architecture of a Kafka deployment on Kubernetes

## Prerequisites

Before starting this tutorial, you should have:

- Basic knowledge of Kubernetes concepts (pods, services, deployments)
- Familiarity with Apache Kafka fundamentals
- A local development machine with Docker installed
- At least 8GB of RAM and 4 CPU cores available for the kind cluster

## Tutorial Structure

This tutorial is organized into the following sections:

1. **[Prerequisites and Setup]({{< relref "prerequisites.md" >}})** - Install required tools and prepare your environment
2. **[Kubernetes Cluster Setup]({{< relref "cluster-setup.md" >}})** - Create a multi-node kind cluster with proper labeling
3. **[Dependencies Installation]({{< relref "dependencies.md" >}})** - Install cert-manager, ZooKeeper operator, and Prometheus operator
4. **[Koperator Installation]({{< relref "koperator-install.md" >}})** - Install the Kafka operator and its CRDs
5. **[Kafka Cluster Deployment]({{< relref "kafka-deployment.md" >}})** - Deploy and configure a Kafka cluster with monitoring
6. **[Testing and Validation]({{< relref "testing.md" >}})** - Create topics, run producers/consumers, and performance tests
7. **[Disaster Recovery Scenarios]({{< relref "disaster-recovery.md" >}})** - Test failure scenarios and recovery procedures
8. **[Scale with Alerts]({{< relref "autoscaling.md" >}})** - Let alerts add and remove brokers (optional)
9. **[Troubleshooting]({{< relref "troubleshooting.md" >}})** - Common issues and debugging techniques

## Architecture Overview

By the end of this tutorial, you'll have deployed the following architecture:

![Kafka on kind: client traffic, replication across zones, ZooKeeper metadata, and the metrics and alert paths through Prometheus, Grafana, Alertmanager, and Koperator](architecture.svg)

## Key Features Demonstrated

This tutorial demonstrates:

- **Multi-AZ deployment** with rack awareness
- **Monitoring and alerting** with Prometheus and Grafana
- **Rebalancing** with Cruise Control
- **Persistent storage** with proper volume management
- **Disaster recovery** and failure handling

## Time Commitment

Plan to spend approximately 2-3 hours completing this tutorial, depending on your familiarity with the tools and concepts involved.

## Getting Started

Ready to begin? Start with the [Prerequisites and Setup]({{< relref "prerequisites.md" >}}) section.

To let an AI agent run the tutorial, give it [AGENTS.md](https://github.com/adobe/koperator/blob/gh-pages/content/docs/e2e-tutorial/AGENTS.md).

---

> **Note**: This tutorial is designed for learning and development purposes. For production deployments, consider using automated deployment tools and following your organization's security and operational guidelines.
