---
title: Securing Kafka With SSL
shorttitle: SSL
weight: 300
---

The Koperator makes securing your Apache Kafka cluster with SSL simple.

## Enable SSL encryption in Apache Kafka {#enable-ssl}

> Note: Operator-managed certificates, for the KafkaCluster listeners and for `KafkaUser` resources, use cert-manager. Install the Helm chart with `--set certManager.enabled=true` (and `--set certManager.namespace=<namespace>` if cert-manager is not in `cert-manager`). This needs a cluster admin, and it also watches the cert-manager namespace. For `KafkaUser` with the `k8s-csr` backend, set `certSigning.enabled=true` instead. This also needs a cluster admin.

To create an Apache Kafka cluster which has listener(s) with SSL encryption enabled, you must enable SSL encryption and configure the secrets in the **listenersConfig** section of your **KafkaCluster** Custom Resource. You can either provide your own CA certificate and the corresponding private key, or let the operator create them for you from your cluster configuration. Using **sslSecrets**, Koperator generates client and server certificates signed using CA. The server certificate is shared across listeners. The client certificate is used by the Koperator, Cruise Control, and Cruise Control Metrics Reporter to communicate Kafka brokers using listener with SSL enabled.

You can also provide your own certificates for each listener. Some listeners can use your certificates while others use the ones that Koperator generates. See details below.

## Using auto-generated certificates (**sslSecrets**)

{{< include-headless "warning-listener-protocol.md" >}}

The following example enables SSL and automatically generates the certificates:

{{< include-code "enable-ssl.sample" "yaml" >}}

If `sslSecrets.create` is `false`, the operator will look for the secret at `sslSecrets.tlsSecretName` in the namespace of the **KafkaCluster** custom resource and expect these values:

| Key          | Value              |
|:------------:|:-------------------|
| `caCert`     | The CA certificate |
| `caKey`      | The CA private key |

## Using own certificates

### Listeners not used for internal broker and controller communication

In [this **KafkaCluster** custom resource](https://github.com/adobe/koperator/blob/{{< param "latest_version" >}}/config/samples/kafkacluster_with_ssl_hybrid_customcert.yaml), SSL is enabled for all listeners, and certificates are automatically generated for "inner" and "controller" listeners. The "external" and "internal" listeners will use the user-provided certificates. The **serverSSLCertSecret** key is a reference to the Kubernetes secret that contains the server certificate for the listener to be used for SSL communication.

In the server secret, the following keys must be set:

| Key              | Value                                     |
|:----------------:|:------------------------------------------|
| `keystore.jks`   | Certificate and private key in JKS format |
| `truststore.jks` | Trusted CA certificate in JKS format      |
| `password`       | Password for the key and trust store      |

The certificates in the listener configuration must be in JKS format.

### Listeners used for internal broker or controller communication

In [this **KafkaCluster** custom resource](https://github.com/adobe/koperator/blob/{{< param "latest_version" >}}/config/samples/kafkacluster_with_ssl_groups_customcert.yaml), SSL is enabled for all listeners, and user-provided server certificates. In that case, when a custom certificate is used for a listener which is used for internal broker or controller communication, you must also specify the client certificate. The client certificate will be used by Koperator, Cruise Control, Cruise Control Metrics Reporter to communicate on SSL. The **clientSSLCertSecret** key is a reference to the Kubernetes secret where the custom client SSL certificate can be provided. The client certificate must be signed by the same CA authority as the server certificate for the corresponding listener. The **clientSSLCertSecret** has to be in the **KafkaCluster** custom resource spec field.
The client secret must contain the keystore and truststore JKS files and the password for them in base64 encoded format.

In the server secret the following keys must be set:

| Key              | Value                                     |
|:----------------:|:------------------------------------------|
| `keystore.jks`   | Certificate and private key in JKS format |
| `truststore.jks` | Trusted CA certificate in JKS format      |
| `password`       | Password for the key and trust store      |

In the client secret the following keys must be set:

| Key              | Value                                     |
|:----------------:|:------------------------------------------|
| `keystore.jks`   | Certificate and private key in JKS format |
| `truststore.jks` | Trusted CA certificate in JKS format      |
| `password`       | Password for the key and trust store      |

### Generate JKS certificate

Certificates in JKS format can be generated using OpenSSL and keystore applications. You can also use [this script](https://github.com/confluentinc/confluent-platform-security-tools/blob/master/kafka-generate-ssl.sh). The `keystore.jks` file must contain only one **PrivateKeyEntry**.

Kafka listeners use 2-way-SSL mutual authentication, so you must properly set the CNAME (Common Name) fields and if needed the SAN (Subject Alternative Name) fields in the certificates. In the following description we assume that the Kafka cluster is in the `kafka` namespace.

- **For the client certificate**, CNAME must be "kafka-controller.kafka.mgt.cluster.local" (where .kafka. is the namespace of the kafka cluster).
- **For internal listeners which are exposed by a headless service** (kafka-headless), CNAME must be "kafka-headless.kafka.svc.cluster.local", and the SAN field must contain the following:

    - *.kafka-headless.kafka.svc.cluster.local
    - kafka-headless.kafka.svc.cluster.local
    - *.kafka-headless.kafka.svc
    - kafka-headless.kafka.svc
    - *.kafka-headless.kafka
    - kafka-headless.kafka
    - kafka-headless

    In KRaft mode, add the same seven names with `kafka-controller-headless` instead of `kafka-headless`, because the controllers use that service.

- **For internal listeners which are exposed by a normal service** (kafka-all-broker), CNAME must be "kafka-all-broker.kafka.svc.cluster.local". The SAN field must also contain the name of the service of each broker, for example "kafka-0.kafka.svc.cluster.local".
- **For external listeners**, you need to use the advertised load balancer hostname as CNAME. The hostname need to be specified in the **KafkaCluster** custom resource with **hostnameOverride**, and the **accessMethod** has to be "LoadBalancer". For details about this override, see Step 5 in {{% xref "/docs/external-listener/index.md#loadbalancer" %}}.

## Using Kafka ACLs with SSL

> {{< include-headless "kafka-operator-intro.md" >}}

If you choose not to enable ACLs for your Apache Kafka cluster, you may still use the `KafkaUser` resource to create new certificates for your applications.
In that case, leave out `topicGrants`, because Kafka refuses ACLs when it has no authorizer.

1. To enable ACL support for your Apache Kafka cluster, add these lines to the `readOnlyConfig` of your `KafkaCluster`. The class depends on the mode of the cluster.

    In KRaft mode:

    ```properties
    authorizer.class.name=org.apache.kafka.metadata.authorizer.StandardAuthorizer
    allow.everyone.if.no.acl.found=false
    ```

    In ZooKeeper mode:

    ```properties
    authorizer.class.name=kafka.security.authorizer.AclAuthorizer
    allow.everyone.if.no.acl.found=false
    ```

1. The operator will ensure that cruise control and itself can still access the cluster, however, to create new clients
you will need to generate new certificates signed by the CA, and ensure ACLs on the topic. The operator can automate this process for you using the `KafkaUser` CRD.
    For example, to create a new producer for the topic `test-topic` against the KafkaCluster `kafka`, apply the following configuration:

    ```bash
    cat << EOF | kubectl apply -n kafka -f -
    apiVersion: kafka.banzaicloud.io/v1alpha1
    kind: KafkaUser
    metadata:
      name: example-producer
      namespace: kafka
    spec:
      clusterRef:
        name: kafka
      secretName: example-producer-secret
      topicGrants:
        - topicName: test-topic
          accessType: write
    EOF
    ```

    This creates a user and stores its credentials in the secret `example-producer-secret`, in the namespace of the `KafkaUser`. The secret contains these fields:

    | Key          | Value                |
    |:------------:|:---------------------|
    | `ca.crt`     | The CA certificate   |
    | `tls.crt`    | The user certificate |
    | `tls.key`    | The user private key |

1. You can then mount these secrets to your pod. Alternatively, you can write them to your local machine by running:

    ```bash
    kubectl get secret -n kafka example-producer-secret -o jsonpath="{['data']['ca\.crt']}" | base64 -d > ca.crt
    kubectl get secret -n kafka example-producer-secret -o jsonpath="{['data']['tls\.crt']}" | base64 -d > tls.crt
    kubectl get secret -n kafka example-producer-secret -o jsonpath="{['data']['tls\.key']}" | base64 -d > tls.key
    ```

1. To create a consumer for the topic, run this command:

    ```bash
    cat << EOF | kubectl apply -n kafka -f -
    apiVersion: kafka.banzaicloud.io/v1alpha1
    kind: KafkaUser
    metadata:
      name: example-consumer
      namespace: kafka
    spec:
      clusterRef:
        name: kafka
      secretName: example-consumer-secret
      includeJKS: true
      topicGrants:
        - topicName: test-topic
          accessType: read
    EOF
    ```

1. The operator can also include a Java keystore format (JKS) with your user secret if you'd like. Add `includeJKS: true` to the `spec` like shown above, and then the user-secret will gain these additional fields:

    | Key                     | Value                |
    |:-----------------------:|:---------------------|
    | `keystore.jks`          | The keystore with the key and the certificate of the user |
    | `truststore.jks`        | The truststore with the CA certificate |
    | `password`              | The password of both files, which is generated |

### Users in another namespace {#cluster-ref-namespace}

`spec.clusterRef.namespace` names the namespace of the `KafkaCluster`. If it is empty, the operator looks for the cluster in the namespace of the `KafkaUser`. A `KafkaUser` can refer to a cluster in any namespace that the operator watches. The operator creates the certificate `Secret` in the namespace of the `KafkaUser`, so an application can keep both in its own namespace.

{{< warning >}}The operator does not check whether the owner of the `KafkaUser` may change that cluster. All namespaces that one operator watches must trust each other. If they do not, install one operator for each owner, and let each one watch only the namespaces of its owner.{{< /warning >}}

### Delete a user or a grant {#delete-user}

When you delete a `KafkaUser`, or an entry of its `topicGrants`, the operator deletes its ACLs in Kafka. It keeps an ACL that another `KafkaUser` with the same name in a different namespace also has, because both have the same name in Kafka. `status.acls` lists the ACLs of the user.

Koperator 0.34.0 and older did not delete ACLs. The operator does not delete the ones that are left from that time, so the user keeps its access. To find them, run `kafka-acls.sh` in a broker pod, and delete the ones that you do not need:

```bash
env KAFKA_JVM_PERFORMANCE_OPTS= /opt/kafka/bin/kafka-acls.sh --bootstrap-server <address> --list
```

Deleting the whole cluster does not delete ACLs. See [Delete a cluster]({{< relref "/docs/operations.md#delete-a-cluster" >}}).
