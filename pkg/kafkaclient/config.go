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

package kafkaclient

import (
	"context"
	"crypto/tls"

	"emperror.dev/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/pki"
	"github.com/banzaicloud/koperator/pkg/util"
	clientutil "github.com/banzaicloud/koperator/pkg/util/client"
)

const kafkaDefaultTimeout = int64(30)

// KafkaConfig are the options to creating a new ClusterAdmin client
type KafkaConfig struct {
	BrokerURI string
	UseSSL    bool
	TLSConfig *tls.Config

	// OperationTimeout sets the timeout in seconds for each admin request.
	// A value of zero or less uses 30 seconds. Open shares one deadline
	// across startup requests and caps it at five seconds.
	// A topic lookup uses separate deadlines for metadata and configuration.
	// If it retries, it uses the time left in the configuration deadline.
	// Replica health checks share one deadline for the initial metadata
	// request and any refresh.
	OperationTimeout int64
}

// ClusterConfig creates connection options from a KafkaCluster CR
func ClusterConfig(client client.Client, cluster *v1beta1.KafkaCluster) (*KafkaConfig, error) {
	return ClusterConfigContext(context.Background(), client, cluster)
}

// ClusterConfigContext includes TLS Secret reads in the caller's context.
func ClusterConfigContext(ctx context.Context, client client.Client, cluster *v1beta1.KafkaCluster) (*KafkaConfig, error) {
	conf := &KafkaConfig{}
	conf.BrokerURI = clientutil.GenerateKafkaAddress(cluster)
	conf.OperationTimeout = kafkaDefaultTimeout
	if clientutil.UseSSL(cluster) {
		var tlsConfig *tls.Config
		var err error
		switch {
		case cluster.Spec.GetClientSSLCertSecretName() != "":
			tlsConfig, err = util.GetClientTLSConfigContext(ctx, client, types.NamespacedName{Name: cluster.Spec.GetClientSSLCertSecretName(), Namespace: cluster.Namespace})
		case cluster.Spec.ListenersConfig.SSLSecrets != nil:
			tlsConfig, err = pki.GetPKIManager(client, cluster, v1beta1.PKIBackendProvided).GetControllerTLSConfigContext(ctx)
		default:
			err = errors.New("either 'clientSSLCertSecret' or 'sslSecrets' must be specified as internal listener used for inner communication uses SSL")
		}
		if err != nil {
			return conf, err
		}
		conf.UseSSL = true
		conf.TLSConfig = tlsConfig
	}
	return conf, nil
}
