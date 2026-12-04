// Copyright 2026 Cisco Systems, Inc. and/or its affiliates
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

package envoy

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	envoyfileaccesslog "github.com/envoyproxy/go-control-plane/envoy/extensions/access_loggers/file/v3"
	envoytypes "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/envoyproxy/go-control-plane/pkg/wellknown"
	"github.com/go-logr/logr"
	"sigs.k8s.io/yaml"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/util"
	envoyutils "github.com/banzaicloud/koperator/pkg/util/envoy"
)

func TestNewRuntimeSampledAccessLog(t *testing.T) {
	t.Parallel()

	accessLog, err := newRuntimeSampledAccessLog("broker_101", accessLogRuntimeKeyBroker)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if accessLog.GetName() != wellknown.FileAccessLog {
		t.Errorf("name = %q, want %q", accessLog.GetName(), wellknown.FileAccessLog)
	}

	runtimeFilter := accessLog.GetFilter().GetRuntimeFilter()
	if runtimeFilter == nil {
		t.Fatal("filter is not a runtime filter")
	}

	if runtimeFilter.GetRuntimeKey() != accessLogRuntimeKeyBroker {
		t.Errorf("runtimeKey = %q, want %q", runtimeFilter.GetRuntimeKey(), accessLogRuntimeKeyBroker)
	}

	if !runtimeFilter.GetUseIndependentRandomness() {
		t.Error("useIndependentRandomness = false, want true")
	}

	percentSampled := runtimeFilter.GetPercentSampled()
	if percentSampled == nil {
		t.Fatal("percentSampled is nil, want a denominator-only fraction")
	}

	if percentSampled.GetDenominator() != envoytypes.FractionalPercent_TEN_THOUSAND {
		t.Errorf("denominator = %v, want TEN_THOUSAND", percentSampled.GetDenominator())
	}

	// The numerator must never be set. protojson omits zero scalars, so an
	// unset numerator is what makes the rendered sampler inert - the knob only
	// starts logging once an operator raises it at runtime.
	if percentSampled.Numerator != 0 {
		t.Errorf("numerator = %d, want 0 (unset)", percentSampled.Numerator)
	}
}

func TestNewRuntimeSampledAccessLogFormat(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		testName   string
		chainName  string
		runtimeKey string
	}{
		{testName: "per-broker chain", chainName: "broker_101", runtimeKey: accessLogRuntimeKeyBroker},
		{testName: "anycast chain", chainName: "anycast", runtimeKey: accessLogRuntimeKeyBroker},
		{testName: "catch-all chain", chainName: "unmatched_sni", runtimeKey: accessLogRuntimeKeyUnmatched},
	}

	for _, testCase := range testCases {
		t.Run(testCase.testName, func(t *testing.T) {
			t.Parallel()

			accessLog, err := newRuntimeSampledAccessLog(testCase.chainName, testCase.runtimeKey)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			fileAccessLog := &envoyfileaccesslog.FileAccessLog{}
			if err := accessLog.GetTypedConfig().UnmarshalTo(fileAccessLog); err != nil {
				t.Fatalf("typedConfig is not a FileAccessLog: %v", err)
			}

			if fileAccessLog.GetPath() != "/dev/stdout" {
				t.Errorf("path = %q, want /dev/stdout", fileAccessLog.GetPath())
			}

			format := fileAccessLog.GetLogFormat().GetTextFormatSource().GetInlineString()

			if !strings.Contains(format, "chain="+testCase.chainName+" ") {
				t.Errorf("format does not identify the chain: %q", format)
			}

			// Envoy does not append one, so without it log lines would run together.
			if !strings.HasSuffix(format, "\n") {
				t.Errorf("format does not end with a newline: %q", format)
			}
		})
	}
}

func TestNewAccessLogRuntimeLayer(t *testing.T) {
	t.Parallel()

	layeredRuntime := newAccessLogRuntimeLayer()

	layers := layeredRuntime.GetLayers()
	if len(layers) != 1 {
		t.Fatalf("layers = %d, want exactly 1", len(layers))
	}

	if layers[0].GetName() != "admin" {
		t.Errorf("layer name = %q, want admin", layers[0].GetName())
	}

	// Without an admin layer specifically, /runtime_modify has nowhere to write
	// and the sampling keys can never be raised.
	if layers[0].GetAdminLayer() == nil {
		t.Error("layer is not an admin layer, so runtime_modify would have nowhere to write")
	}
}

// testKafkaCluster is the smallest cluster that renders a complete Envoy
// config: an anycast listener, per-broker listeners and the health-check
// listener.
//
// BrokerConfig must be non-nil, otherwise util.ShouldIncludeBroker drops the
// broker and its filter chain is silently missing from the render.
//
// tlsEnabled sets ExternalStartingPort to -1, which selects
// GenerateEnvoyTLSFilterChain instead of GenerateEnvoyFilterChain.
func testKafkaCluster(tlsEnabled bool, brokerIDs ...int32) (*v1beta1.KafkaCluster, v1beta1.ExternalListenerConfig) {
	externalStartingPort := int32(19090)
	if tlsEnabled {
		externalStartingPort = -1
	}

	brokers := make([]v1beta1.Broker, 0, len(brokerIDs))
	for _, brokerID := range brokerIDs {
		brokers = append(brokers, v1beta1.Broker{Id: brokerID, BrokerConfig: &v1beta1.BrokerConfig{}})
	}

	kafkaCluster := &v1beta1.KafkaCluster{
		Spec: v1beta1.KafkaClusterSpec{
			IngressController: "envoy",
			Brokers:           brokers,
			ListenersConfig: v1beta1.ListenersConfig{
				ExternalListeners: []v1beta1.ExternalListenerConfig{{
					CommonListenerSpec: v1beta1.CommonListenerSpec{
						Name:          "external",
						ContainerPort: 9094,
					},
					ExternalStartingPort: externalStartingPort,
				}},
			},
		},
	}

	return kafkaCluster, kafkaCluster.Spec.ListenersConfig.ExternalListeners[0]
}

// testBrokerIDs uses several non-contiguous IDs so that a per-broker value
// cannot be confused with a hard-coded one, and an index-for-ID mix-up shows
// up as a wrong chain name.
var testBrokerIDs = []int32{0, 7, 102}

func renderEnvoyConfig(t *testing.T, tlsEnabled bool) string {
	t.Helper()

	kafkaCluster, externalListener := testKafkaCluster(tlsEnabled, testBrokerIDs...)
	ingressConfig := v1beta1.IngressConfig{
		// Both hostnames are needed for the TLS path to render a config Envoy
		// will accept: they become the chains' SNI match, and Envoy rejects a
		// listener whose chains share identical matching rules.
		HostnameOverride: "kafka-all-brokers.test",
		EnvoyConfig: &v1beta1.EnvoyConfig{
			BrokerHostnameTemplate: "kafka-%id.test",
		},
	}

	rendered := GenerateEnvoyConfig(kafkaCluster, externalListener, ingressConfig,
		util.IngressConfigGlobalName, util.IngressConfigGlobalName, logr.Discard())
	if rendered == "" {
		t.Fatal("GenerateEnvoyConfig returned an empty config")
	}

	return rendered
}

// TestGenerateEnvoyConfigRuntimeLayer checks the admin runtime layer is
// rendered on both paths: without it /runtime_modify fails
// with "No admin layer specified" and none of the samplers can be raised.
func TestGenerateEnvoyConfigRuntimeLayer(t *testing.T) {
	t.Parallel()

	// Indented exactly as it appears at the top level of the bootstrap,
	// between admin and staticResources.
	const want = `layeredRuntime:
  layers:
  - adminLayer: {}
    name: admin
`

	for _, testCase := range []struct {
		name       string
		tlsEnabled bool
	}{
		{name: "tls listener", tlsEnabled: true},
		{name: "plaintext listener", tlsEnabled: false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := renderEnvoyConfig(t, testCase.tlsEnabled); !strings.Contains(got, want) {
				t.Errorf("the expected runtime layer was not rendered\n--- want ---\n%s\n--- got ---\n%s", want, got)
			}
		})
	}
}

// parseRendered unmarshals a rendered Envoy config so the tests below can
// assert on structure instead of on YAML formatting.
func parseRendered(t *testing.T, rendered string) map[string]any {
	t.Helper()

	var config map[string]any
	if err := yaml.Unmarshal([]byte(rendered), &config); err != nil {
		t.Fatalf("could not parse the rendered config: %v", err)
	}

	return config
}

// allFilterChains flattens every filter chain of every listener, which is where
// both the health-check listener and the broker listeners end up. Keeping them
// in one slice is deliberate: a sampler leaking onto the health-check chain
// would otherwise go unnoticed.
func allFilterChains(config map[string]any) []map[string]any {
	var chains []map[string]any

	staticResources, _ := config["staticResources"].(map[string]any)
	listeners, _ := staticResources["listeners"].([]any)

	for _, listener := range listeners {
		listenerMap, _ := listener.(map[string]any)
		filterChains, _ := listenerMap["filterChains"].([]any)

		for _, filterChain := range filterChains {
			if chain, ok := filterChain.(map[string]any); ok {
				chains = append(chains, chain)
			}
		}
	}

	return chains
}

// chainNetworkFilterConfig returns the typed config of a chain's first network
// filter, which is the TcpProxy on the broker and anycast chains.
func chainNetworkFilterConfig(chain map[string]any) map[string]any {
	filters, _ := chain["filters"].([]any)
	if len(filters) == 0 {
		return nil
	}

	filter, _ := filters[0].(map[string]any)
	typedConfig, _ := filter["typedConfig"].(map[string]any)

	return typedConfig
}

// chainHasRuntimeSampler reports whether a chain carries one of this feature's
// samplers.
//
// Mere presence of an accessLog is not enough to tell: the health-check chain
// already ships an unconditional stdout access log. The runtimeFilter is what
// makes a log ours, so that is what gets looked for.
func chainHasRuntimeSampler(chain map[string]any) bool {
	accessLogs, _ := chainNetworkFilterConfig(chain)["accessLog"].([]any)

	for _, entry := range accessLogs {
		accessLog, _ := entry.(map[string]any)
		filter, _ := accessLog["filter"].(map[string]any)
		if _, ok := filter["runtimeFilter"]; ok {
			return true
		}
	}

	return false
}

// chainSampler digs out the runtime key and the log line format of a chain's
// access log, so a test can check what the chain samples and what it writes.
func chainSampler(t *testing.T, chain map[string]any) (runtimeKey, logFormat string) {
	t.Helper()

	accessLogs, _ := chainNetworkFilterConfig(chain)["accessLog"].([]any)
	if len(accessLogs) != 1 {
		t.Fatalf("chain %v: expected exactly one access log, got %d", chain["name"], len(accessLogs))
	}

	accessLog, _ := accessLogs[0].(map[string]any)

	filter, _ := accessLog["filter"].(map[string]any)
	runtimeFilter, _ := filter["runtimeFilter"].(map[string]any)
	runtimeKey, _ = runtimeFilter["runtimeKey"].(string)

	typedConfig, _ := accessLog["typedConfig"].(map[string]any)
	format, _ := typedConfig["logFormat"].(map[string]any)
	textFormatSource, _ := format["textFormatSource"].(map[string]any)
	logFormat, _ = textFormatSource["inlineString"].(string)

	return runtimeKey, logFormat
}

// TestGenerateEnvoyConfigChainSamplers checks the chains an operator will reach
// for: which runtime key each one listens to, and that a chain's name matches
// the name it writes into its own log lines.
//
// Both TLS modes are covered because they are built by different functions
// (GenerateEnvoyTLSFilterChain and GenerateEnvoyFilterChain), and the sampler
// has to survive either path.
func TestGenerateEnvoyConfigChainSamplers(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name       string
		tlsEnabled bool
	}{
		{name: "tls listener", tlsEnabled: true},
		{name: "plaintext listener", tlsEnabled: false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			config := parseRendered(t, renderEnvoyConfig(t, testCase.tlsEnabled))

			// Every broker gets its own chain, and all of them share a single
			// runtime key with the anycast chain: one admin call covers every
			// connection that matched a known SNI.
			want := map[string]string{anycastFilterChainName: accessLogRuntimeKeyBroker}
			for _, brokerID := range testBrokerIDs {
				want[fmt.Sprintf("broker_%d", brokerID)] = accessLogRuntimeKeyBroker
			}
			if testCase.tlsEnabled {
				// The catch-all exists only where chains are selected by SNI.
				want[catchallFilterChainName] = accessLogRuntimeKeyUnmatched
			}
			got := make(map[string]string, len(want))

			for _, chain := range allFilterChains(config) {
				name, named := chain["name"].(string)
				if !named {
					// The health-check chain stays unnamed, and keeps its own
					// pre-existing stdout log rather than gaining a sampler.
					if chainHasRuntimeSampler(chain) {
						t.Error("an unnamed filter chain carries a sampler, so its log lines could not be attributed to a chain")
					}
					continue
				}

				runtimeKey, logFormat := chainSampler(t, chain)
				got[name] = runtimeKey

				// The chain name is the only thing tying a log line back to the
				// chain that emitted it, so the two must not drift apart.
				if !strings.Contains(logFormat, "chain="+name+" ") {
					t.Errorf("chain %q does not log its own name, making its lines untraceable: %q", name, logFormat)
				}

				// Without these, a long-lived connection is only logged at close.
				options, _ := chainNetworkFilterConfig(chain)["accessLogOptions"].(map[string]any)
				if options["flushAccessLogOnConnected"] != true || options["accessLogFlushInterval"] != "60s" {
					t.Errorf("chain %q does not flush its access log on connect and every 60s: %v", name, options)
				}
			}

			if len(got) != len(want) {
				t.Fatalf("expected the chains %v to be named and sampled, got %v", want, got)
			}
			for name, wantKey := range want {
				if got[name] != wantKey {
					t.Errorf("chain %q samples on %q, want %q", name, got[name], wantKey)
				}
			}
		})
	}
}

// allListeners returns every rendered listener.
func allListeners(config map[string]any) []map[string]any {
	staticResources, _ := config["staticResources"].(map[string]any)
	listeners, _ := staticResources["listeners"].([]any)

	result := make([]map[string]any, 0, len(listeners))
	for _, entry := range listeners {
		if listenerMap, ok := entry.(map[string]any); ok {
			result = append(result, listenerMap)
		}
	}

	return result
}

// listenerFilterNames returns the listener filter names of every listener that
// has any, in rendered order.
func listenerFilterNames(config map[string]any) [][]string {
	var result [][]string

	for _, listenerMap := range allListeners(config) {
		filters, _ := listenerMap["listenerFilters"].([]any)
		if len(filters) == 0 {
			continue
		}
		names := make([]string, 0, len(filters))
		for _, entry := range filters {
			filter, _ := entry.(map[string]any)
			name, _ := filter["name"].(string)
			names = append(names, name)
		}
		result = append(result, names)
	}

	return result
}

// TestGenerateEnvoyConfigProxyProtocol checks where the PROXY protocol listener
// filter is rendered: on every TLS listener. It must come before tls_inspector, because the PROXY
// header precedes the ClientHello, and must keep accepting connections that
// carry no header, or the ingress breaks until the load balancer sends one.
func TestGenerateEnvoyConfigProxyProtocol(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name       string
		tlsEnabled bool
		want       [][]string
	}{
		{name: "tls listener", tlsEnabled: true, want: [][]string{{wellknown.ProxyProtocol, "tls_inspector"}}},
		{name: "plaintext listener", tlsEnabled: false, want: nil},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			config := parseRendered(t, renderEnvoyConfig(t, testCase.tlsEnabled))

			if got := listenerFilterNames(config); !slices.EqualFunc(got, testCase.want, slices.Equal[[]string]) {
				t.Errorf("listener filters = %v, want %v", got, testCase.want)
			}

			for _, listenerMap := range allListeners(config) {
				filters, _ := listenerMap["listenerFilters"].([]any)
				for _, entry := range filters {
					filter, _ := entry.(map[string]any)
					if filter["name"] != wellknown.ProxyProtocol {
						continue
					}
					typedConfig, _ := filter["typedConfig"].(map[string]any)
					if typedConfig["allowRequestsWithoutProxyProtocol"] != true {
						t.Error("the PROXY protocol filter rejects connections without a PROXY header, which breaks the ingress until the load balancer sends one")
					}
				}
			}
		})
	}
}

// clusterNames lists the clusters in rendered order.
func clusterNames(config map[string]any) []string {
	staticResources, _ := config["staticResources"].(map[string]any)
	clusters, _ := staticResources["clusters"].([]any)

	names := make([]string, 0, len(clusters))
	for _, entry := range clusters {
		cluster, _ := entry.(map[string]any)
		name, _ := cluster["name"].(string)
		names = append(names, name)
	}

	return names
}

// tlsListenerChainNames returns the chain names of the SNI listener, in
// rendered order, using "" for an unnamed chain. The TLS listener is the one
// carrying tls_inspector.
func tlsListenerChainNames(t *testing.T, config map[string]any) []string {
	t.Helper()

	staticResources, _ := config["staticResources"].(map[string]any)
	listeners, _ := staticResources["listeners"].([]any)

	var names []string
	found := 0

	for _, listener := range listeners {
		listenerMap, _ := listener.(map[string]any)
		listenerFilters, _ := listenerMap["listenerFilters"].([]any)

		hasTLSInspector := false
		for _, entry := range listenerFilters {
			listenerFilter, _ := entry.(map[string]any)
			if name, _ := listenerFilter["name"].(string); strings.Contains(name, "tls_inspector") {
				hasTLSInspector = true
			}
		}
		if !hasTLSInspector {
			continue
		}

		found++
		names = nil
		chains, _ := listenerMap["filterChains"].([]any)
		for _, entry := range chains {
			chain, _ := entry.(map[string]any)
			name, _ := chain["name"].(string)
			names = append(names, name)
		}
	}

	if found != 1 {
		t.Fatalf("expected exactly one tls_inspector listener, found %d", found)
	}

	return names
}

// TestGenerateEnvoyConfigCatchallChain covers the behaviour change of this
// feature: connections that used to die unmatched are claimed by a chain and
// routed to an endpoint-less cluster. Envoy picks the most specific match
// regardless of order, but the chain is still rendered last so the config
// reads the way it behaves.
func TestGenerateEnvoyConfigCatchallChain(t *testing.T) {
	t.Parallel()

	config := parseRendered(t, renderEnvoyConfig(t, true))

	chainNames := tlsListenerChainNames(t, config)
	if len(chainNames) == 0 || chainNames[len(chainNames)-1] != catchallFilterChainName {
		t.Fatalf("the catch-all chain must be rendered last on the TLS listener, got %v", chainNames)
	}
	// It must not be the only chain either, or the brokers stopped rendering
	// and everything would fall through to the blackhole.
	if len(chainNames) != len(testBrokerIDs)+2 {
		t.Fatalf("expected %d broker chains plus anycast plus the catch-all, got %v", len(testBrokerIDs), chainNames)
	}

	var catchall map[string]any
	for _, chain := range allFilterChains(config) {
		if chain["name"] == catchallFilterChainName {
			catchall = chain
		}
	}
	if catchall == nil {
		t.Fatal("no catch-all chain was rendered")
	}

	// No match rules: that is what makes it a catch-all. With one it would
	// silently catch nothing, and the knob would look broken rather than unused.
	if match, ok := catchall["filterChainMatch"]; ok {
		t.Errorf("the catch-all chain carries a filterChainMatch %v, so it would no longer catch unmatched traffic", match)
	}
	// No transport socket: traffic landing here is frequently not valid TLS for
	// us, and a failed handshake would kill the connection before the access log
	// could fire - losing exactly the line we added it for.
	if _, ok := catchall["transportSocket"]; ok {
		t.Error("the catch-all chain terminates TLS, which would drop unmatched connections before they are logged")
	}

	tcpProxy := chainNetworkFilterConfig(catchall)
	if tcpProxy["cluster"] != blackholeClusterName {
		t.Errorf("the catch-all routes to %v, want the blackhole cluster %q", tcpProxy["cluster"], blackholeClusterName)
	}
	if tcpProxy["statPrefix"] != catchallFilterChainName {
		t.Errorf("the catch-all has stat prefix %v, want %q", tcpProxy["statPrefix"], catchallFilterChainName)
	}
	// Nothing to connect to, so neither knob means anything here. They are
	// asserted absent because the validated config did not carry them.
	for _, unwanted := range []string{"idleTimeout", "maxConnectAttempts"} {
		if _, ok := tcpProxy[unwanted]; ok {
			t.Errorf("the catch-all TcpProxy carries %q, which has no meaning without an upstream", unwanted)
		}
	}
}

// TestGenerateEnvoyConfigBlackholeCluster checks the cluster the catch-all
// points at. Its emptiness is the feature: the connection fails, but only after
// the access log has fired.
func TestGenerateEnvoyConfigBlackholeCluster(t *testing.T) {
	t.Parallel()

	config := parseRendered(t, renderEnvoyConfig(t, true))

	names := clusterNames(config)
	blackhole := slices.Index(names, blackholeClusterName)
	if blackhole < 0 {
		t.Fatalf("no blackhole cluster was rendered, so the catch-all would point at nothing: %v", names)
	}
	// Ordering is not meaningful to Envoy; this keeps the rendered output stable.
	if anycast := slices.Index(names, envoyutils.AllBrokerEnvoyConfigName); blackhole != anycast-1 {
		t.Errorf("expected the blackhole cluster immediately before %q, got %v", envoyutils.AllBrokerEnvoyConfigName, names)
	}

	staticResources, _ := config["staticResources"].(map[string]any)
	clusters, _ := staticResources["clusters"].([]any)
	cluster, _ := clusters[blackhole].(map[string]any)

	if cluster["type"] != "STATIC" {
		t.Errorf("the blackhole cluster is of type %v, want STATIC: any other type would make Envoy resolve or discover endpoints", cluster["type"])
	}

	// A load assignment naming the cluster but listing no endpoints. Envoy
	// rejects a STATIC cluster with no load assignment at all, so this cannot
	// simply be omitted.
	loadAssignment, ok := cluster["loadAssignment"].(map[string]any)
	if !ok {
		t.Fatal("the blackhole cluster has no loadAssignment, which Envoy rejects for a STATIC cluster")
	}
	if loadAssignment["clusterName"] != blackholeClusterName {
		t.Errorf("the blackhole loadAssignment names %v, want %q", loadAssignment["clusterName"], blackholeClusterName)
	}
	if endpoints, ok := loadAssignment["endpoints"]; ok {
		t.Errorf("the blackhole cluster has endpoints %v, so unmatched traffic would be proxied somewhere real", endpoints)
	}
}

// TestGenerateEnvoyConfigCatchallIsTLSOnly pins the catch-all to the SNI
// listener.
//
// On the plaintext path every broker has its own port and a single chain with
// no match rules, so adding a second unrestricted chain would give one listener
// two chains with identical match rules - which Envoy rejects outright, taking
// the whole ingress down rather than degrading.
func TestGenerateEnvoyConfigCatchallIsTLSOnly(t *testing.T) {
	t.Parallel()

	config := parseRendered(t, renderEnvoyConfig(t, false))

	for _, chain := range allFilterChains(config) {
		if chain["name"] == catchallFilterChainName {
			t.Error("a catch-all chain was rendered on the plaintext path, where it would collide with the per-broker chains")
		}
	}
	// The cluster is pointless without the chain, and an unused cluster is
	// still a cluster an operator has to explain.
	if slices.Contains(clusterNames(config), blackholeClusterName) {
		t.Error("the blackhole cluster was rendered on the plaintext path, where nothing routes to it")
	}
}

// TestAdminRuntimeModifyRegex checks the admin gate lets through exactly the
// sampling-knob calls from the runbook, and nothing that could set another
// runtime key. Go's regexp and Envoy's safe_regex are both RE2.
func TestAdminRuntimeModifyRegex(t *testing.T) {
	t.Parallel()

	gate := regexp.MustCompile(adminRuntimeModifyRegex)

	for _, path := range []string{
		"/runtime_modify?" + accessLogRuntimeKeyBroker + "=10000",
		"/runtime_modify?" + accessLogRuntimeKeyUnmatched + "=1",
		"/runtime_modify?" + accessLogRuntimeKeyBroker + "=10000&" + accessLogRuntimeKeyUnmatched + "=10000",
		"/runtime_modify?" + accessLogRuntimeKeyBroker + "=&" + accessLogRuntimeKeyUnmatched + "=",
	} {
		if !gate.MatchString(path) {
			t.Errorf("the admin gate blocks %q, which the runbook relies on", path)
		}
	}

	for _, path := range []string{
		"/runtime_modify",
		"/runtime_modify?some.random.key=1",
		"/runtime_modify?" + accessLogRuntimeKeyBroker + "=1&envoy.reloadable_features.x=false",
		"/runtime_modify?" + accessLogRuntimeKeyBroker + "=1x",
		"/runtime_modify?%61ccess_log.broker_sni_sample_rate=1",
		"/runtime_modify/../quitquitquit?" + accessLogRuntimeKeyBroker + "=1",
		"/quitquitquit",
	} {
		if gate.MatchString(path) {
			t.Errorf("the admin gate lets %q through", path)
		}
	}
}

// TestGenerateEnvoyConfigAdminGate checks the admin API is only reachable
// through the gate: the admin itself is on the pipe, the gate owns the admin
// port, and the gate's cluster points at the pipe.
func TestGenerateEnvoyConfigAdminGate(t *testing.T) {
	t.Parallel()

	for _, tlsEnabled := range []bool{true, false} {
		config := parseRendered(t, renderEnvoyConfig(t, tlsEnabled))

		admin, _ := config["admin"].(map[string]any)
		adminAddress, _ := admin["address"].(map[string]any)
		if pipe, _ := adminAddress["pipe"].(map[string]any); pipe["path"] != adminPipePath {
			t.Errorf("tls=%v: the admin listens on %v, want pipe %q: a TCP admin would bypass the gate", tlsEnabled, adminAddress, adminPipePath)
		}

		var gates int
		for _, listener := range allListeners(config) {
			if listener["name"] != adminGateName {
				continue
			}
			gates++
			address, _ := listener["address"].(map[string]any)
			socketAddress, _ := address["socketAddress"].(map[string]any)
			if socketAddress["portValue"] != float64((&v1beta1.EnvoyConfig{}).GetEnvoyAdminPort()) {
				t.Errorf("tls=%v: the admin gate listens on %v, want the admin port", tlsEnabled, socketAddress["portValue"])
			}
		}
		if gates != 1 {
			t.Errorf("tls=%v: expected one admin gate listener, got %d", tlsEnabled, gates)
		}

		if !slices.Contains(clusterNames(config), adminClusterName) {
			t.Errorf("tls=%v: no %q cluster, so the admin gate would route nowhere", tlsEnabled, adminClusterName)
		}
	}
}

// TestGenerateEnvoyConfigListenerRejectedLog checks the TLS listener logs the
// connections its listener filters reject (bad PROXY header, timeouts), which
// no filter chain sees. The CEL filter is what stops every other connection
// from being logged twice. Plaintext listeners have no listener filters, so
// nothing is rejected there and no listener log is rendered.
func TestGenerateEnvoyConfigListenerRejectedLog(t *testing.T) {
	t.Parallel()

	for _, tlsEnabled := range []bool{true, false} {
		var logged int
		for _, listener := range allListeners(parseRendered(t, renderEnvoyConfig(t, tlsEnabled))) {
			accessLogs, _ := listener["accessLog"].([]any)
			if len(accessLogs) == 0 {
				continue
			}
			logged++
			if !tlsEnabled {
				t.Errorf("a plaintext listener has a listener access log: %v", accessLogs)
				continue
			}

			rendered, err := yaml.Marshal(accessLogs)
			if err != nil {
				t.Fatalf("could not marshal the listener access log: %v", err)
			}
			for _, want := range []string{
				"runtimeKey: " + accessLogRuntimeKeyUnmatched,
				"name: " + celAccessLogFilterName,
				"expression: xds.filter_chain_name == ''",
				"chain=" + listenerRejectedLogName + " ",
			} {
				if !strings.Contains(string(rendered), want) {
					t.Errorf("the listener access log lacks %q:\n%s", want, rendered)
				}
			}
		}
		if tlsEnabled && logged != 1 {
			t.Errorf("expected one TLS listener with a listener access log, got %d", logged)
		}
	}
}
