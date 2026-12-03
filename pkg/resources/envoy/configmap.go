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

package envoy

import (
	"fmt"
	"math"
	"sort"
	"time"

	"emperror.dev/errors"
	envoyaccesslog "github.com/envoyproxy/go-control-plane/envoy/config/accesslog/v3"
	envoybootstrap "github.com/envoyproxy/go-control-plane/envoy/config/bootstrap/v3"
	envoycluster "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	envoycore "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	envoyendpoint "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	envoylistener "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	envoyroute "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	envoyfileaccesslog "github.com/envoyproxy/go-control-plane/envoy/extensions/access_loggers/file/v3"
	celfilterv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/access_loggers/filters/cel/v3"
	envoystdoutaccesslog "github.com/envoyproxy/go-control-plane/envoy/extensions/access_loggers/stream/v3"
	envoyhttphealthcheck "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/health_check/v3"
	envoyhttprouter "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/router/v3"
	proxyprotocolv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/listener/proxy_protocol/v3"
	tls_inspectorv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/listener/tls_inspector/v3"
	envoyhcm "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	envoytcpproxy "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/tcp_proxy/v3"
	tlsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"
	envoytypesmatcher "github.com/envoyproxy/go-control-plane/envoy/type/matcher/v3"
	envoytypes "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/envoyproxy/go-control-plane/pkg/wellknown"
	"github.com/go-logr/logr"
	"sigs.k8s.io/yaml"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/pkg/resources/kafka"
	"github.com/banzaicloud/koperator/pkg/resources/templates"
	"github.com/banzaicloud/koperator/pkg/util"
	envoyutils "github.com/banzaicloud/koperator/pkg/util/envoy"
	kafkautils "github.com/banzaicloud/koperator/pkg/util/kafka"
)

// bindAddressAny is the wildcard address Envoy listeners and clusters bind to.
const bindAddressAny = "0.0.0.0"

// Runtime keys for the access-log samplers. Each is independently settable at
// runtime through the Envoy admin API, e.g.
//
//	curl -X POST 'localhost:8081/runtime_modify?access_log.broker_sni_sample_rate=10000'
//
// Values are numerators over accessLogSampleDenominator, so 10000 is 100% and
// 0 (the rendered default) disables the log entirely.
const (
	// AccessLogRuntimeKeyBroker samples the per-broker and the anycast filter
	// chains: one knob covers every connection that matched a known SNI.
	AccessLogRuntimeKeyBroker = "access_log.broker_sni_sample_rate"
	// AccessLogRuntimeKeyUnmatched samples the catch-all filter chain, which
	// receives every connection no more specific chain claimed.
	AccessLogRuntimeKeyUnmatched = "access_log.unmatched_sni_sample_rate"
)

// accessLogSampleDenominator gives the runtime knobs a 0-10000 range, so a
// sample rate can be expressed to two decimal places (1 == 0.01%).
const accessLogSampleDenominator = envoytypes.FractionalPercent_TEN_THOUSAND

// Access-log line format, split around the chain name. Concatenated rather than
// built with fmt.Sprintf, because go vet reads Envoy's %COMMAND% operators as
// format verbs. Envoy does not append a newline, hence the trailing \n.
const (
	accessLogFormatPrefix = "[%START_TIME%] chain="
	accessLogFormatSuffix = " type=%ACCESS_LOG_TYPE% src=%DOWNSTREAM_REMOTE_ADDRESS% peer=%DOWNSTREAM_DIRECT_REMOTE_ADDRESS%" +
		" local=%DOWNSTREAM_LOCAL_ADDRESS%" +
		" sni=\"%REQUESTED_SERVER_NAME%\" bytes_recv=%BYTES_RECEIVED% bytes_sent=%BYTES_SENT%" +
		" duration=%DURATION% flags=%RESPONSE_FLAGS%" +
		" upstream_cluster=%UPSTREAM_CLUSTER% upstream_host=%UPSTREAM_HOST%" +
		" upstream_local=%UPSTREAM_LOCAL_ADDRESS% upstream_attempts=%UPSTREAM_REQUEST_ATTEMPT_COUNT%" +
		" upstream_failure=\"%UPSTREAM_TRANSPORT_FAILURE_REASON%\"\n"
)

// accessLogFlushInterval is how often a still-open connection writes an
// intermediate line (type=TcpPeriodic). Kafka connections live for hours, and
// without it they would be logged only at close (type=TcpConnectionEnd).
const accessLogFlushInterval = 60 * time.Second

// accessLogRuntimeLayerName is shown by the /runtime admin endpoint.
const accessLogRuntimeLayerName = "admin"

// newAccessLogRuntimeLayer builds the admin runtime layer that /runtime_modify
// writes to. Values set this way live only in the Envoy process and are lost on
// restart.
func newAccessLogRuntimeLayer() *envoybootstrap.LayeredRuntime {
	return &envoybootstrap.LayeredRuntime{
		Layers: []*envoybootstrap.RuntimeLayer{{
			Name: accessLogRuntimeLayerName,
			// RuntimeLayer_AdminLayer_ (with the trailing underscore) is the
			// oneof wrapper; RuntimeLayer_AdminLayer is the message it holds.
			LayerSpecifier: &envoybootstrap.RuntimeLayer_AdminLayer_{
				AdminLayer: &envoybootstrap.RuntimeLayer_AdminLayer{},
			},
		}},
	}
}

// newRuntimeSampledAccessLog builds a /dev/stdout access log for the chain named
// chainName, sampled at the rate found at runtimeKey. The rendered fallback is
// 0%, so nothing is logged until runtimeKey is raised through the admin API.
// chainName is included in every line to tell the chains apart.
func newRuntimeSampledAccessLog(chainName, runtimeKey string) (*envoyaccesslog.AccessLog, error) {
	fileAccessLog := &envoyfileaccesslog.FileAccessLog{
		Path: "/dev/stdout",
		AccessLogFormat: &envoyfileaccesslog.FileAccessLog_LogFormat{
			LogFormat: &envoycore.SubstitutionFormatString{
				Format: &envoycore.SubstitutionFormatString_TextFormatSource{
					TextFormatSource: &envoycore.DataSource{
						Specifier: &envoycore.DataSource_InlineString{
							InlineString: accessLogFormatPrefix + chainName + accessLogFormatSuffix,
						},
					},
				},
			},
		},
	}

	pbstFileAccessLog, err := anypb.New(fileAccessLog)
	if err != nil {
		return nil, errors.WrapIf(err, "could not marshall envoy file access log config")
	}

	return &envoyaccesslog.AccessLog{
		Name: wellknown.FileAccessLog,
		Filter: &envoyaccesslog.AccessLogFilter{
			FilterSpecifier: &envoyaccesslog.AccessLogFilter_RuntimeFilter{
				RuntimeFilter: &envoyaccesslog.RuntimeFilter{
					RuntimeKey: runtimeKey,
					// Numerator left unset: 0%, rendered as a bare denominator.
					PercentSampled: &envoytypes.FractionalPercent{
						Denominator: accessLogSampleDenominator,
					},
					// Already implied on TCP (there is no x-request-id to
					// pivot on); set to state the intent explicitly.
					UseIndependentRandomness: true,
				},
			},
		},
		ConfigType: &envoyaccesslog.AccessLog_TypedConfig{
			TypedConfig: pbstFileAccessLog,
		},
	}, nil
}

// brokerFilterChainName names a broker's filter chain. It differs on purpose
// from the cluster name ("broker-<id>") and the stat prefix ("broker_tcp-<id>").
func brokerFilterChainName(brokerId int) string {
	return fmt.Sprintf("broker_%d", brokerId)
}

// anycastFilterChainName names the anycast chain. Its stat prefix stays
// "all-brokers" so existing dashboards keep working.
const anycastFilterChainName = "anycast"

// attachAccessLogSampler adds the sampled access log to tcpProxy. It must run
// before tcpProxy is marshalled into a filter chain, and the caller must set
// FilterChain.Name to chainName.
//
// Besides the line at close, a line is written once the upstream connects
// (type=TcpUpstreamConnected) and every accessLogFlushInterval while the
// connection stays open, so long-lived connections show up while sampling is
// on. The sampler decides each line independently: below 100%, a connection
// may be logged at connect but not at close.
func attachAccessLogSampler(tcpProxy *envoytcpproxy.TcpProxy, chainName, runtimeKey string) error {
	accessLog, err := newRuntimeSampledAccessLog(chainName, runtimeKey)
	if err != nil {
		return err
	}
	tcpProxy.AccessLog = []*envoyaccesslog.AccessLog{accessLog}
	tcpProxy.AccessLogOptions = &envoytcpproxy.TcpProxy_TcpAccessLogOptions{
		AccessLogFlushInterval:    durationpb.New(accessLogFlushInterval),
		FlushAccessLogOnConnected: true,
	}

	return nil
}

// catchallFilterChainName names the chain that receives connections no broker
// or anycast chain matched (plaintext, unknown or missing SNI). It doubles as
// the chain's stat prefix.
const catchallFilterChainName = "unmatched_sni"

// blackholeClusterName is the endpoint-less cluster the catch-all routes to:
// the connection is logged, then fails with flags=UH.
const blackholeClusterName = "unmatched-sni-blackhole"

// newCatchallFilterChain builds the catch-all chain. It has no FilterChainMatch,
// which makes it the fallback, and no TransportSocket, because the traffic it
// receives is often not valid TLS and a failed handshake would skip the log.
func newCatchallFilterChain(log logr.Logger) (*envoylistener.FilterChain, error) {
	tcpProxy := &envoytcpproxy.TcpProxy{
		StatPrefix: catchallFilterChainName,
		ClusterSpecifier: &envoytcpproxy.TcpProxy_Cluster{
			Cluster: blackholeClusterName,
		},
	}

	if err := attachAccessLogSampler(tcpProxy, catchallFilterChainName, AccessLogRuntimeKeyUnmatched); err != nil {
		return nil, err
	}

	filterChain, err := GenerateEnvoyFilterChain(tcpProxy, log)
	if err != nil {
		return nil, err
	}
	filterChain.Name = catchallFilterChainName

	return filterChain, nil
}

// listenerRejectedLogName labels log lines for connections the listener
// rejected before any filter chain was chosen, e.g. a malformed PROXY header or
// a listener filter timeout. No chain would log these otherwise.
const listenerRejectedLogName = "listener_rejected"

// celAccessLogFilterName is Envoy's CEL access-log filter extension.
const celAccessLogFilterName = "envoy.access_loggers.extension_filters.cel"

// newListenerRejectedAccessLog builds the listener-level access log, sampled on
// AccessLogRuntimeKeyUnmatched. Envoy runs a listener's access log for every
// connection, so a CEL filter keeps only the ones that never reached a filter
// chain; the rest are already logged by their chain.
func newListenerRejectedAccessLog() (*envoyaccesslog.AccessLog, error) {
	accessLog, err := newRuntimeSampledAccessLog(listenerRejectedLogName, AccessLogRuntimeKeyUnmatched)
	if err != nil {
		return nil, err
	}

	pbNoFilterChain, err := anypb.New(&celfilterv3.ExpressionFilter{
		Expression: "xds.filter_chain_name == ''",
	})
	if err != nil {
		return nil, errors.WrapIf(err, "could not marshall envoy CEL access log filter config")
	}

	accessLog.Filter = &envoyaccesslog.AccessLogFilter{
		FilterSpecifier: &envoyaccesslog.AccessLogFilter_AndFilter{
			AndFilter: &envoyaccesslog.AndFilter{
				Filters: []*envoyaccesslog.AccessLogFilter{
					accessLog.Filter,
					{
						FilterSpecifier: &envoyaccesslog.AccessLogFilter_ExtensionFilter{
							ExtensionFilter: &envoyaccesslog.ExtensionFilter{
								Name:       celAccessLogFilterName,
								ConfigType: &envoyaccesslog.ExtensionFilter_TypedConfig{TypedConfig: pbNoFilterChain},
							},
						},
					},
				},
			},
		},
	}

	return accessLog, nil
}

// newProxyProtocolListenerFilter builds the PROXY protocol listener filter. It
// must precede tls_inspector, because the PROXY header arrives before the TLS
// ClientHello. When a header is present, src= in the access log is the client
// it names and peer= is the directly connected address (the load balancer).
// Connections without a header are still accepted, so the filter is safe to
// render before the load balancer sends one; until then, though, any client can
// send its own header and set src= to an address of its choosing.
func newProxyProtocolListenerFilter() (*envoylistener.ListenerFilter, error) {
	pbProxyProtocol, err := anypb.New(&proxyprotocolv3.ProxyProtocol{
		AllowRequestsWithoutProxyProtocol: true,
	})
	if err != nil {
		return nil, errors.WrapIf(err, "could not marshall envoy proxy protocol listener filter config")
	}

	return &envoylistener.ListenerFilter{
		Name: wellknown.ProxyProtocol,
		ConfigType: &envoylistener.ListenerFilter_TypedConfig{
			TypedConfig: pbProxyProtocol,
		},
	}, nil
}

// newBlackholeCluster builds the blackhole cluster. Envoy rejects a STATIC
// cluster without a LoadAssignment, so an empty one is set.
func newBlackholeCluster() *envoycluster.Cluster {
	return &envoycluster.Cluster{
		Name:                 blackholeClusterName,
		ClusterDiscoveryType: &envoycluster.Cluster_Type{Type: envoycluster.Cluster_STATIC},
		ConnectTimeout:       durationpb.New(100 * time.Millisecond),
		LoadAssignment: &envoyendpoint.ClusterLoadAssignment{
			ClusterName: blackholeClusterName,
		},
	}
}

// The admin API is served on a Unix socket in the abstract namespace (no file
// to create, private to the pod's network namespace) and reached through the
// admin gate: an HTTP listener on the configured admin port that proxies GETs,
// allows POST /runtime_modify only for the access-log sampling keys, and answers every
// other request with 403. Envoy itself cannot restrict which runtime keys
// /runtime_modify sets, nor block its other mutating endpoints
// (/quitquitquit, /drain_listeners, /healthcheck/fail, /logging, ...).
const (
	adminPipePath    = "@koperator-envoy-admin"
	adminClusterName = "envoy-admin"
	adminGateName    = "admin_gate"
)

// adminRuntimeModifyRegex matches the full :path (query string included) of a
// POST /runtime_modify that sets only the access-log sampling keys, one or both;
// an empty value resets a key. Anything else, including URL-encoded key names,
// does not match. It is written out by hand rather than built from the key
// constants, because Envoy rejects regexes over an RE2 program size of 100;
// TestAdminRuntimeModifyRegex keeps the two in sync.
const adminRuntimeModifyRegex = `^/runtime_modify\?(?:access_log\.(?:broker|unmatched)_sni_sample_rate=[0-9]*&?)+$`

func adminPipeAddress() *envoycore.Address {
	return &envoycore.Address{
		Address: &envoycore.Address_Pipe{Pipe: &envoycore.Pipe{Path: adminPipePath}},
	}
}

func exactHeaderMatcher(name, value string) *envoyroute.HeaderMatcher {
	return &envoyroute.HeaderMatcher{
		Name: name,
		HeaderMatchSpecifier: &envoyroute.HeaderMatcher_StringMatch{
			StringMatch: &envoytypesmatcher.StringMatcher{
				MatchPattern: &envoytypesmatcher.StringMatcher_Exact{Exact: value},
			},
		},
	}
}

// newAdminGateListener builds the admin gate listener on adminPort.
func newAdminGateListener(adminPort int32) (*envoylistener.Listener, error) {
	toAdmin := &envoyroute.Route_Route{
		Route: &envoyroute.RouteAction{
			ClusterSpecifier: &envoyroute.RouteAction_Cluster{Cluster: adminClusterName},
		},
	}
	allPaths := &envoyroute.RouteMatch_Prefix{Prefix: "/"}

	pbRouter, err := anypb.New(&envoyhttprouter.Router{})
	if err != nil {
		return nil, errors.WrapIf(err, "could not marshall envoy admin gate router config")
	}

	pbHcm, err := anypb.New(&envoyhcm.HttpConnectionManager{
		StatPrefix: adminGateName,
		RouteSpecifier: &envoyhcm.HttpConnectionManager_RouteConfig{
			RouteConfig: &envoyroute.RouteConfiguration{
				Name: adminGateName,
				VirtualHosts: []*envoyroute.VirtualHost{{
					Name:    "admin",
					Domains: []string{"*"},
					Routes: []*envoyroute.Route{
						{
							// Envoy answers GET on a mutating endpoint with 405.
							Match: &envoyroute.RouteMatch{
								PathSpecifier: allPaths,
								Headers:       []*envoyroute.HeaderMatcher{exactHeaderMatcher(":method", "GET")},
							},
							Action: toAdmin,
						},
						{
							Match: &envoyroute.RouteMatch{
								PathSpecifier: allPaths,
								Headers: []*envoyroute.HeaderMatcher{
									exactHeaderMatcher(":method", "POST"),
									{
										Name: ":path",
										HeaderMatchSpecifier: &envoyroute.HeaderMatcher_StringMatch{
											StringMatch: &envoytypesmatcher.StringMatcher{
												MatchPattern: &envoytypesmatcher.StringMatcher_SafeRegex{
													SafeRegex: &envoytypesmatcher.RegexMatcher{Regex: adminRuntimeModifyRegex},
												},
											},
										},
									},
								},
							},
							Action: toAdmin,
						},
						{
							Match: &envoyroute.RouteMatch{PathSpecifier: allPaths},
							Action: &envoyroute.Route_DirectResponse{
								DirectResponse: &envoyroute.DirectResponseAction{
									Status: 403,
									Body: &envoycore.DataSource{
										Specifier: &envoycore.DataSource_InlineString{
											InlineString: "forbidden by the koperator admin gate\n",
										},
									},
								},
							},
						},
					},
				}},
			},
		},
		HttpFilters: []*envoyhcm.HttpFilter{{
			Name:       wellknown.Router,
			ConfigType: &envoyhcm.HttpFilter_TypedConfig{TypedConfig: pbRouter},
		}},
	})
	if err != nil {
		return nil, errors.WrapIf(err, "could not marshall envoy admin gate config")
	}

	return &envoylistener.Listener{
		Name: adminGateName,
		Address: &envoycore.Address{
			Address: &envoycore.Address_SocketAddress{
				SocketAddress: &envoycore.SocketAddress{
					Address:       bindAddressAny,
					PortSpecifier: &envoycore.SocketAddress_PortValue{PortValue: uint32(adminPort)},
				},
			},
		},
		FilterChains: []*envoylistener.FilterChain{{
			Filters: []*envoylistener.Filter{{
				Name:       wellknown.HTTPConnectionManager,
				ConfigType: &envoylistener.Filter_TypedConfig{TypedConfig: pbHcm},
			}},
		}},
	}, nil
}

// newAdminCluster builds the cluster the admin gate proxies to.
func newAdminCluster() *envoycluster.Cluster {
	return &envoycluster.Cluster{
		Name:                 adminClusterName,
		ClusterDiscoveryType: &envoycluster.Cluster_Type{Type: envoycluster.Cluster_STATIC},
		ConnectTimeout:       durationpb.New(time.Second),
		LoadAssignment: &envoyendpoint.ClusterLoadAssignment{
			ClusterName: adminClusterName,
			Endpoints: []*envoyendpoint.LocalityLbEndpoints{{
				LbEndpoints: []*envoyendpoint.LbEndpoint{{
					HostIdentifier: &envoyendpoint.LbEndpoint_Endpoint{
						Endpoint: &envoyendpoint.Endpoint{Address: adminPipeAddress()},
					},
				}},
			}},
		},
	}
}

func (r *Reconciler) configMap(log logr.Logger, extListener v1beta1.ExternalListenerConfig,
	ingressConfig v1beta1.IngressConfig, ingressConfigName, defaultIngressConfigName string) runtime.Object {
	eListenerLabelName := util.ConstructEListenerLabelName(ingressConfigName, extListener.Name)

	var configMapName = util.GenerateEnvoyResourceName(envoyutils.EnvoyVolumeAndConfigName, envoyutils.EnvoyVolumeAndConfigNameWithScope,
		extListener, ingressConfig, ingressConfigName, r.KafkaCluster.GetName())

	configMap := &corev1.ConfigMap{
		ObjectMeta: templates.ObjectMeta(
			configMapName,
			labelsForEnvoyIngress(r.KafkaCluster.GetName(), eListenerLabelName), r.KafkaCluster),
		Data: map[string]string{"envoy.yaml": GenerateEnvoyConfig(r.KafkaCluster, extListener, ingressConfig,
			ingressConfigName, defaultIngressConfigName, log)},
	}
	return configMap
}

func generateAddressValue(kc *v1beta1.KafkaCluster, brokerId int) string {
	if kc.Spec.HeadlessServiceEnabled {
		return fmt.Sprintf("%s-%d.%s-headless.%s.svc.%s", kc.Name, brokerId, kc.Name, kc.Namespace, kc.Spec.GetKubernetesClusterDomain())
	}
	//ClusterIP services are in use
	return fmt.Sprintf("%s-%d.%s.svc.%s", kc.Name, brokerId, kc.Namespace, kc.Spec.GetKubernetesClusterDomain())
}

func generateAnyCastAddressValue(kc *v1beta1.KafkaCluster) string {
	if kc.Spec.HeadlessServiceEnabled {
		return fmt.Sprintf("%s-headless.%s.svc.%s", kc.GetName(), kc.GetNamespace(), kc.Spec.GetKubernetesClusterDomain())
	}
	//ClusterIP services are in use
	return fmt.Sprintf(
		kafkautils.AllBrokerServiceTemplate+".%s.svc.%s", kc.GetName(), kc.GetNamespace(), kc.Spec.GetKubernetesClusterDomain())
}

func generateEnvoyHealthCheckListener(ingressConfig v1beta1.IngressConfig, log logr.Logger) *envoylistener.Listener {
	// health-check http listener
	stdoutAccessLog := &envoystdoutaccesslog.StdoutAccessLog{}
	pbstStdoutAccessLog, err := anypb.New(stdoutAccessLog)
	if err != nil {
		log.Error(err, "could not marshall envoy health-check stdoutAccessLog config")
		return nil
	}
	healthCheckConfig := &envoyhttphealthcheck.HealthCheck{
		PassThroughMode: wrapperspb.Bool(false),
		ClusterMinHealthyPercentages: map[string]*envoytypes.Percent{
			envoyutils.AllBrokerEnvoyConfigName: {Value: float64(1)},
		},
		Headers: []*envoyroute.HeaderMatcher{
			{
				Name: ":path",
				HeaderMatchSpecifier: &envoyroute.HeaderMatcher_StringMatch{
					StringMatch: &envoytypesmatcher.StringMatcher{
						IgnoreCase: true,
						MatchPattern: &envoytypesmatcher.StringMatcher_Exact{
							Exact: envoyutils.HealthCheckPath,
						},
					},
				},
			},
		},
	}
	pbstHealthCheckConfig, err := anypb.New(healthCheckConfig)
	if err != nil {
		log.Error(err, "could not marshall envoy healthCheckConfig config")
		return nil
	}

	httpHealthRouterConfig := &envoyhttprouter.Router{}
	pbstHttpHealthRouterConfig, err := anypb.New(httpHealthRouterConfig)
	if err != nil {
		log.Error(err, "could not marshall envoy stdoutAccessLog config")
		return nil
	}

	healthCheckFilter := &envoyhcm.HttpConnectionManager{
		StatPrefix: fmt.Sprintf("%s-healthcheck", envoyutils.AllBrokerEnvoyConfigName),
		RouteSpecifier: &envoyhcm.HttpConnectionManager_RouteConfig{
			RouteConfig: &envoyroute.RouteConfiguration{
				Name: "local",
				VirtualHosts: []*envoyroute.VirtualHost{
					{
						Name:    "localhost",
						Domains: []string{"*"},
						Routes: []*envoyroute.Route{
							{
								Match: &envoyroute.RouteMatch{
									PathSpecifier: &envoyroute.RouteMatch_Prefix{
										Prefix: "/",
									},
								},
								Action: &envoyroute.Route_Redirect{
									Redirect: &envoyroute.RedirectAction{
										PathRewriteSpecifier: &envoyroute.RedirectAction_PathRedirect{
											PathRedirect: envoyutils.HealthCheckPath,
										},
									},
								},
							},
						},
					},
				},
			},
		},
		HttpFilters: []*envoyhcm.HttpFilter{
			{
				Name: wellknown.HealthCheck,
				ConfigType: &envoyhcm.HttpFilter_TypedConfig{
					TypedConfig: pbstHealthCheckConfig,
				},
			},
			{
				Name: wellknown.Router,
				ConfigType: &envoyhcm.HttpFilter_TypedConfig{
					TypedConfig: pbstHttpHealthRouterConfig,
				},
			},
		},
		AccessLog: []*envoyaccesslog.AccessLog{
			{
				Name: "envoy.access_loggers.stdout",
				ConfigType: &envoyaccesslog.AccessLog_TypedConfig{
					TypedConfig: pbstStdoutAccessLog,
				},
			},
		},
	}
	if ingressConfig.EnvoyConfig.EnableHealthCheckHttp10 {
		healthCheckFilter.HttpProtocolOptions = &envoycore.Http1ProtocolOptions{
			AcceptHttp_10: true,
		}
	}
	pbstHealthCheckFilter, err := anypb.New(healthCheckFilter)
	if err != nil {
		log.Error(err, "could not marshall envoy healthCheckFilter config")
		return nil
	}
	return &envoylistener.Listener{
		Address: &envoycore.Address{
			Address: &envoycore.Address_SocketAddress{
				SocketAddress: &envoycore.SocketAddress{
					Address: bindAddressAny,
					PortSpecifier: &envoycore.SocketAddress_PortValue{
						PortValue: uint32(ingressConfig.EnvoyConfig.GetEnvoyHealthCheckPort()),
					},
				},
			},
		},
		FilterChains: []*envoylistener.FilterChain{
			{
				Filters: []*envoylistener.Filter{
					{
						Name: wellknown.HTTPConnectionManager,
						ConfigType: &envoylistener.Filter_TypedConfig{
							TypedConfig: pbstHealthCheckFilter,
						},
					},
				},
			},
		},
		SocketOptions: getKeepAliveSocketOptions(),
	}
}

func GenerateEnvoyTLSFilterChain(tcpProxy *envoytcpproxy.TcpProxy, brokerFqdn string, log logr.Logger) (*envoylistener.FilterChain, error) {
	tlsContext := &tlsv3.DownstreamTlsContext{
		CommonTlsContext: &tlsv3.CommonTlsContext{
			TlsParams: &tlsv3.TlsParameters{
				TlsMinimumProtocolVersion: tlsv3.TlsParameters_TLSv1_2,
				TlsMaximumProtocolVersion: tlsv3.TlsParameters_TLSv1_3,
			},
			TlsCertificates: []*tlsv3.TlsCertificate{
				{
					CertificateChain: &envoycore.DataSource{
						Specifier: &envoycore.DataSource_Filename{
							Filename: "/certs/certificate.crt",
						},
					},
					PrivateKey: &envoycore.DataSource{
						Specifier: &envoycore.DataSource_Filename{
							Filename: "/certs/private.key",
						},
					},
				},
			},
		},
	}
	pbTlsContext, err := anypb.New(tlsContext)
	if err != nil {
		log.Error(err, "could not marshall envoy tcp_proxy tls config")
		return nil, err
	}

	pbstTcpProxy, err := anypb.New(tcpProxy)
	if err != nil {
		log.Error(err, "could not marshall envoy tcp_proxy config")
		return nil, err
	}

	brokerTcpProxyFilter := &envoylistener.Filter{
		Name: wellknown.TCPProxy,
		ConfigType: &envoylistener.Filter_TypedConfig{
			TypedConfig: pbstTcpProxy,
		},
	}

	filterChain := &envoylistener.FilterChain{
		FilterChainMatch: &envoylistener.FilterChainMatch{
			ServerNames:       []string{brokerFqdn},
			TransportProtocol: "tls",
		},
		TransportSocket: &envoycore.TransportSocket{
			Name: "envoy.transport_sockets.tls",
			ConfigType: &envoycore.TransportSocket_TypedConfig{
				TypedConfig: pbTlsContext,
			},
		},
		Filters: []*envoylistener.Filter{
			brokerTcpProxyFilter,
		},
	}
	return filterChain, nil
}

func GenerateEnvoyFilterChain(tcpProxy *envoytcpproxy.TcpProxy, log logr.Logger) (*envoylistener.FilterChain, error) {
	pbstTcpProxy, err := anypb.New(tcpProxy)
	if err != nil {
		log.Error(err, "could not marshall envoy tcp_proxy config")
		return nil, err
	}

	brokerTcpProxyFilter := &envoylistener.Filter{
		Name: wellknown.TCPProxy,
		ConfigType: &envoylistener.Filter_TypedConfig{
			TypedConfig: pbstTcpProxy,
		},
	}

	filterChain := &envoylistener.FilterChain{
		Filters: []*envoylistener.Filter{
			brokerTcpProxyFilter,
		},
	}
	return filterChain, nil
}

// GenerateEnvoyConfig generate envoy configuration file
func GenerateEnvoyConfig(kc *v1beta1.KafkaCluster, elistener v1beta1.ExternalListenerConfig, ingressConfig v1beta1.IngressConfig,
	ingressConfigName, defaultIngressConfigName string, log logr.Logger) string {
	adminConfig := envoybootstrap.Admin{Address: adminPipeAddress()}

	var listeners []*envoylistener.Listener
	var clusters []*envoycluster.Cluster
	var filterChain *envoylistener.FilterChain
	var err error

	tempListeners := make(map[int32][]*envoylistener.FilterChain)

	for _, brokerId := range util.GetBrokerIdsFromStatusAndSpec(kc.Status.BrokersState, kc.Spec.Brokers, log) {
		brokerConfig, err := kafkautils.GatherBrokerConfigIfAvailable(kc.Spec, brokerId)
		if err != nil {
			log.Error(err, "could not determine brokerConfig")
			continue
		}
		if util.ShouldIncludeBroker(brokerConfig, kc.Status, brokerId, defaultIngressConfigName, ingressConfigName) {
			// TCP_Proxy filter configuration
			tcpProxy := &envoytcpproxy.TcpProxy{
				StatPrefix:         fmt.Sprintf("broker_tcp-%d", brokerId),
				MaxConnectAttempts: &wrapperspb.UInt32Value{Value: 2},
				IdleTimeout:        &durationpb.Duration{Seconds: 560},
				ClusterSpecifier: &envoytcpproxy.TcpProxy_Cluster{
					Cluster: fmt.Sprintf("broker-%d", brokerId),
				},
			}

			brokerChainName := brokerFilterChainName(brokerId)
			if err := attachAccessLogSampler(tcpProxy, brokerChainName, AccessLogRuntimeKeyBroker); err != nil {
				log.Error(err, "Unable to generate broker envoy access log")
				return ""
			}

			if elistener.TLSEnabled() {
				filterChain, err = GenerateEnvoyTLSFilterChain(tcpProxy, func() string {
					// Broker IDs are always within valid range for int32 conversion
					if brokerId < 0 || brokerId > math.MaxInt32 {
						// This should never happen as broker IDs are small positive integers
						log.Error(fmt.Errorf("broker ID %d out of valid range for int32 conversion", brokerId), "Invalid broker ID detected in envoy TLS filter chain")
						return ""
					}
					return ingressConfig.EnvoyConfig.GetBrokerHostname(int32(brokerId))
				}(), log)
				if err != nil {
					log.Error(err, "Unable to generate broker envoy tls filter chain")
					return ""
				}
			} else {
				filterChain, err = GenerateEnvoyFilterChain(tcpProxy, log)
				if err != nil {
					log.Error(err, "Unable to generate broker envoy filter chain")
					return ""
				}
			}

			filterChain.Name = brokerChainName

			brokerPort := func() int32 {
				// Broker IDs are always within valid range for int32 conversion
				if brokerId < 0 || brokerId > math.MaxInt32 {
					// This should never happen as broker IDs are small positive integers
					log.Error(fmt.Errorf("broker ID %d out of valid range for int32 conversion", brokerId), "Invalid broker ID detected in envoy broker port assignment")
					return 0
				}
				return elistener.GetBrokerPort(int32(brokerId))
			}()
			tempListeners[brokerPort] = append(tempListeners[brokerPort], filterChain)

			clusters = append(clusters, &envoycluster.Cluster{
				Name:           fmt.Sprintf("broker-%d", brokerId),
				ConnectTimeout: &durationpb.Duration{Seconds: 1},
				UpstreamConnectionOptions: &envoycluster.UpstreamConnectionOptions{
					TcpKeepalive: getTcpKeepalive(),
				},
				ClusterDiscoveryType: &envoycluster.Cluster_Type{Type: envoycluster.Cluster_STRICT_DNS},
				LbPolicy:             envoycluster.Cluster_ROUND_ROBIN,
				// disable circuit breaking:
				// https://www.envoyproxy.io/docs/envoy/latest/faq/load_balancing/disable_circuit_breaking
				CircuitBreakers: &envoycluster.CircuitBreakers{
					Thresholds: []*envoycluster.CircuitBreakers_Thresholds{
						{
							Priority:           envoycore.RoutingPriority_DEFAULT,
							MaxConnections:     &wrapperspb.UInt32Value{Value: 1_000_000_000},
							MaxPendingRequests: &wrapperspb.UInt32Value{Value: 1_000_000_000},
							MaxRequests:        &wrapperspb.UInt32Value{Value: 1_000_000_000},
							MaxRetries:         &wrapperspb.UInt32Value{Value: 1_000_000_000},
						},
						{
							Priority:           envoycore.RoutingPriority_HIGH,
							MaxConnections:     &wrapperspb.UInt32Value{Value: 1_000_000_000},
							MaxPendingRequests: &wrapperspb.UInt32Value{Value: 1_000_000_000},
							MaxRequests:        &wrapperspb.UInt32Value{Value: 1_000_000_000},
							MaxRetries:         &wrapperspb.UInt32Value{Value: 1_000_000_000},
						},
					},
				},
				LoadAssignment: &envoyendpoint.ClusterLoadAssignment{
					ClusterName: fmt.Sprintf("broker-%d", brokerId),
					Endpoints: []*envoyendpoint.LocalityLbEndpoints{{
						LbEndpoints: []*envoyendpoint.LbEndpoint{{
							HostIdentifier: &envoyendpoint.LbEndpoint_Endpoint{
								Endpoint: &envoyendpoint.Endpoint{
									Address: &envoycore.Address{
										Address: &envoycore.Address_SocketAddress{
											SocketAddress: &envoycore.SocketAddress{
												Protocol: envoycore.SocketAddress_TCP,
												Address:  generateAddressValue(kc, brokerId),
												PortSpecifier: &envoycore.SocketAddress_PortValue{
													PortValue: uint32(elistener.ContainerPort),
												},
											},
										},
									},
								},
							},
						}},
					}},
				},
			})
		}
	}

	// TCP_Proxy filter configuration
	tcpProxy := &envoytcpproxy.TcpProxy{
		StatPrefix:         envoyutils.AllBrokerEnvoyConfigName,
		IdleTimeout:        &durationpb.Duration{Seconds: 560},
		MaxConnectAttempts: &wrapperspb.UInt32Value{Value: 2},
		ClusterSpecifier: &envoytcpproxy.TcpProxy_Cluster{
			Cluster: envoyutils.AllBrokerEnvoyConfigName,
		},
	}

	if err := attachAccessLogSampler(tcpProxy, anycastFilterChainName, AccessLogRuntimeKeyBroker); err != nil {
		log.Error(err, "Unable to generate anycast envoy access log")
		return ""
	}

	// Create TLS anycast broker listener
	if elistener.TLSEnabled() {
		filterChain, err = GenerateEnvoyTLSFilterChain(tcpProxy, ingressConfig.HostnameOverride, log)
		if err != nil {
			log.Error(err, "Unable to generate anycast envoy tls filter chain")
			return ""
		}
	} else {
		filterChain, err = GenerateEnvoyFilterChain(tcpProxy, log)
		if err != nil {
			log.Error(err, "Unable to generate anycast envoy filter chain")
			return ""
		}
	}

	filterChain.Name = anycastFilterChainName

	tempListeners[elistener.GetAnyCastPort()] = append(tempListeners[elistener.GetAnyCastPort()], filterChain)

	// The catch-all is appended last, for readability. TLS only: on the
	// plaintext path each listener already has an unrestricted chain, and
	// Envoy rejects two chains with identical match rules.
	if elistener.TLSEnabled() {
		catchallChain, err := newCatchallFilterChain(log)
		if err != nil {
			log.Error(err, "Unable to generate catch-all envoy filter chain")
			return ""
		}
		tempListeners[elistener.GetAnyCastPort()] = append(tempListeners[elistener.GetAnyCastPort()], catchallChain)
	}

	// sort the tempListeners map for consistent results
	ports := make([]int, 0, len(tempListeners))
	for p := range tempListeners {
		ports = append(ports, int(p))
	}
	sort.Ints(ports)

	tlsListenerFilter := &tls_inspectorv3.TlsInspector{}
	pbTlsListenerFilter, _ := anypb.New(tlsListenerFilter)

	for _, p := range ports {
		newListener := &envoylistener.Listener{
			Address: &envoycore.Address{
				Address: &envoycore.Address_SocketAddress{
					SocketAddress: &envoycore.SocketAddress{
						Address: bindAddressAny,
						PortSpecifier: &envoycore.SocketAddress_PortValue{
							PortValue: uint32(p),
						},
					},
				},
			},
			FilterChains:  tempListeners[int32(p)],
			SocketOptions: getKeepAliveSocketOptions(),
		}

		if elistener.TLSEnabled() {
			proxyProtocolFilter, err := newProxyProtocolListenerFilter()
			if err != nil {
				log.Error(err, "Unable to generate envoy proxy protocol listener filter")
				return ""
			}
			listenerRejectedLog, err := newListenerRejectedAccessLog()
			if err != nil {
				log.Error(err, "Unable to generate envoy listener access log")
				return ""
			}
			newListener.AccessLog = []*envoyaccesslog.AccessLog{listenerRejectedLog}
			newListener.ListenerFilters = []*envoylistener.ListenerFilter{
				proxyProtocolFilter,
				{
					Name: "tls_inspector",
					ConfigType: &envoylistener.ListenerFilter_TypedConfig{
						TypedConfig: pbTlsListenerFilter,
					},
				},
			}
		}
		listeners = append(listeners, newListener)
	}

	// health-check http listener
	healthCheckListener := generateEnvoyHealthCheckListener(ingressConfig, log)
	if healthCheckListener == nil {
		return ""
	}
	listeners = append(listeners, healthCheckListener)

	adminGateListener, err := newAdminGateListener(ingressConfig.EnvoyConfig.GetEnvoyAdminPort())
	if err != nil {
		log.Error(err, "Unable to generate envoy admin gate listener")
		return ""
	}
	listeners = append(listeners, adminGateListener)

	// Appended before the anycast cluster to keep the rendered order stable.
	// Envoy itself does not care about cluster order.
	if elistener.TLSEnabled() {
		clusters = append(clusters, newBlackholeCluster())
	}

	clusters = append(clusters, &envoycluster.Cluster{
		Name:           envoyutils.AllBrokerEnvoyConfigName,
		ConnectTimeout: &durationpb.Duration{Seconds: 1},
		UpstreamConnectionOptions: &envoycluster.UpstreamConnectionOptions{
			TcpKeepalive: getTcpKeepalive(),
		},
		IgnoreHealthOnHostRemoval: true,
		HealthChecks: []*envoycore.HealthCheck{
			{
				Interval:           &durationpb.Duration{Seconds: 5},
				Timeout:            &durationpb.Duration{Seconds: 1},
				NoTrafficInterval:  &durationpb.Duration{Seconds: 5},
				UnhealthyInterval:  &durationpb.Duration{Seconds: 2},
				IntervalJitter:     &durationpb.Duration{Seconds: 1},
				UnhealthyThreshold: wrapperspb.UInt32(2),
				HealthyThreshold:   wrapperspb.UInt32(1),
				EventLogPath:       "/dev/stdout",
				HealthChecker: &envoycore.HealthCheck_HttpHealthCheck_{
					HttpHealthCheck: &envoycore.HealthCheck_HttpHealthCheck{
						Path: kafka.MetricsHealthCheck,
					},
				},
			},
		},
		ClusterDiscoveryType: &envoycluster.Cluster_Type{Type: envoycluster.Cluster_STRICT_DNS},
		LbPolicy:             envoycluster.Cluster_ROUND_ROBIN,
		// disable circuit breakingL:
		// https://www.envoyproxy.io/docs/envoy/latest/faq/load_balancing/disable_circuit_breaking
		CircuitBreakers: &envoycluster.CircuitBreakers{
			Thresholds: []*envoycluster.CircuitBreakers_Thresholds{
				{
					Priority:           envoycore.RoutingPriority_DEFAULT,
					MaxConnections:     &wrapperspb.UInt32Value{Value: 1_000_000_000},
					MaxPendingRequests: &wrapperspb.UInt32Value{Value: 1_000_000_000},
					MaxRequests:        &wrapperspb.UInt32Value{Value: 1_000_000_000},
					MaxRetries:         &wrapperspb.UInt32Value{Value: 1_000_000_000},
				},
				{
					Priority:           envoycore.RoutingPriority_HIGH,
					MaxConnections:     &wrapperspb.UInt32Value{Value: 1_000_000_000},
					MaxPendingRequests: &wrapperspb.UInt32Value{Value: 1_000_000_000},
					MaxRequests:        &wrapperspb.UInt32Value{Value: 1_000_000_000},
					MaxRetries:         &wrapperspb.UInt32Value{Value: 1_000_000_000},
				},
			},
		},
		LoadAssignment: &envoyendpoint.ClusterLoadAssignment{
			ClusterName: envoyutils.AllBrokerEnvoyConfigName,
			Endpoints: []*envoyendpoint.LocalityLbEndpoints{{
				LbEndpoints: []*envoyendpoint.LbEndpoint{{
					HostIdentifier: &envoyendpoint.LbEndpoint_Endpoint{
						Endpoint: &envoyendpoint.Endpoint{
							HealthCheckConfig: &envoyendpoint.Endpoint_HealthCheckConfig{
								PortValue: uint32(kafka.MetricsPort),
							},
							Address: &envoycore.Address{
								Address: &envoycore.Address_SocketAddress{
									SocketAddress: &envoycore.SocketAddress{
										Protocol: envoycore.SocketAddress_TCP,
										Address:  generateAnyCastAddressValue(kc),
										PortSpecifier: &envoycore.SocketAddress_PortValue{
											PortValue: uint32(elistener.ContainerPort),
										},
									},
								},
							},
						},
					},
				}},
			}},
		},
	})

	clusters = append(clusters, newAdminCluster())

	config := envoybootstrap.Bootstrap_StaticResources{
		Listeners: listeners,
		Clusters:  clusters,
	}
	generatedConfig := envoybootstrap.Bootstrap{
		Admin:           &adminConfig,
		StaticResources: &config,
		// /runtime_modify needs a writable layer, otherwise the sampling keys
		// cannot be changed.
		LayeredRuntime: newAccessLogRuntimeLayer(),
	}

	marshaller := &protojson.MarshalOptions{}
	marshalledProtobufConfig, err := marshaller.Marshal(&generatedConfig)
	if err != nil {
		log.Error(err, "could not marshall envoy config")
		return ""
	}

	marshalledConfig, err := yaml.JSONToYAML(marshalledProtobufConfig)
	if err != nil {
		log.Error(err, "could not convert config from Json to Yaml")
		return ""
	}
	return string(marshalledConfig)
}

func getTcpKeepalive() *envoycore.TcpKeepalive {
	return &envoycore.TcpKeepalive{
		KeepaliveProbes:   wrapperspb.UInt32(3),
		KeepaliveTime:     wrapperspb.UInt32(30),
		KeepaliveInterval: wrapperspb.UInt32(30),
	}
}

func getKeepAliveSocketOptions() []*envoycore.SocketOption {
	return []*envoycore.SocketOption{
		// enable socket keep-alive
		{
			// SOL_SOCKET = 1
			Level: 1,
			// SO_KEEPALIVE = 9
			Name:  9,
			Value: &envoycore.SocketOption_IntValue{IntValue: 1},
			State: envoycore.SocketOption_STATE_PREBIND,
		},
		// configure keep alive idle, interval and count
		{
			// IPPROTO_TCP = 6
			Level: 6,
			// TCP_KEEPIDLE = 4
			Name:  4,
			Value: &envoycore.SocketOption_IntValue{IntValue: 30},
			State: envoycore.SocketOption_STATE_PREBIND,
		},
		{
			// IPPROTO_TCP = 6
			Level: 6,
			// TCP_KEEPINTVL = 5
			Name:  5,
			Value: &envoycore.SocketOption_IntValue{IntValue: 30},
			State: envoycore.SocketOption_STATE_PREBIND,
		},
		{
			// IPPROTO_TCP = 6
			Level: 6,
			// TCP_KEEPCNT = 6
			Name:  6,
			Value: &envoycore.SocketOption_IntValue{IntValue: 3},
			State: envoycore.SocketOption_STATE_PREBIND,
		},
	}
}
