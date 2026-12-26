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
	"time"

	"emperror.dev/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/pki"
	"github.com/banzaicloud/koperator/pkg/util"
	clientutil "github.com/banzaicloud/koperator/pkg/util/client"
)

const (
	kafkaDefaultTimeout = int64(30)
	// tlsSecretTimeout limits the read of the TLS Secret. A cached read waits for the cache to sync, which can take
	// forever if the operator may not list Secrets.
	tlsSecretTimeout = 10 * time.Second
)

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

// ClusterConfig creates connection options. The read of the TLS Secret has its own deadline within ctx.
func ClusterConfig(ctx context.Context, client client.Client, cluster *v1beta1.KafkaCluster) (*KafkaConfig, error) {
	conf := &KafkaConfig{}
	conf.BrokerURI = clientutil.GenerateKafkaAddress(cluster)
	conf.OperationTimeout = kafkaDefaultTimeout
	if clientutil.UseSSL(cluster) {
		ctx, cancel := context.WithTimeout(ctx, tlsSecretTimeout)
		defer cancel()
		var tlsConfig *tls.Config
		var err error
		switch {
		case cluster.Spec.GetClientSSLCertSecretName() != "":
			tlsConfig, err = util.GetClientTLSConfig(ctx, client, types.NamespacedName{Name: cluster.Spec.GetClientSSLCertSecretName(), Namespace: cluster.Namespace})
		case cluster.Spec.ListenersConfig.SSLSecrets != nil:
			tlsConfig, err = pki.GetPKIManager(client, cluster, v1beta1.PKIBackendProvided).GetControllerTLSConfig(ctx)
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
