// Copyright 2026 Adobe. All rights reserved.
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

package jmxextractor

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/errorfactory"
)

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestExtractDockerImageAndVersion(t *testing.T) {
	const metrics = `kafka_server_app_info_version{broker_id="1",version="3.9.1",} 1.0`
	broker, controller := &v1beta1.BrokerConfig{}, &v1beta1.BrokerConfig{Roles: []string{v1beta1.ControllerNodeProcessRole}}
	transport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = transport })

	for name, tc := range map[string]struct {
		config   *v1beta1.BrokerConfig
		headless bool
		metrics  string
		host     string
		want     string
	}{
		"service":             {broker, false, metrics, "kafka-1.ns.svc.cluster.local", "3.9.1"},
		"headless":            {broker, true, metrics, "kafka-1.kafka-headless.ns.svc.cluster.local", "3.9.1"},
		"headless controller": {controller, true, metrics, "kafka-1.kafka-controller-headless.ns.svc.cluster.local", "3.9.1"},
		"no version":          {broker, false, "other_metric 1.0", "kafka-1.ns.svc.cluster.local", ""},
	} {
		t.Run(name, func(t *testing.T) {
			http.DefaultTransport = roundTripper(func(r *http.Request) (*http.Response, error) {
				require.Equal(t, "http://"+tc.host+":9020/metrics", r.URL.String())
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(tc.metrics))}, nil
			})
			version, err := createNewJMXExtractor("ns", "cluster.local", "kafka", logr.Discard()).
				ExtractDockerImageAndVersion(1, tc.config, "kafka:image", tc.headless)
			require.NoError(t, err)
			require.Equal(t, &v1beta1.KafkaVersion{Version: tc.want, Image: "kafka:image"}, version)
		})
	}
	t.Run("broker is down", func(t *testing.T) {
		http.DefaultTransport = roundTripper(func(*http.Request) (*http.Response, error) { return nil, errors.New("connection refused") })
		_, err := createNewJMXExtractor("ns", "cluster.local", "kafka", logr.Discard()).ExtractDockerImageAndVersion(1, broker, "", false)
		require.ErrorAs(t, err, &errorfactory.BrokersNotReady{})
	})
}
