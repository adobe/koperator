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

/*

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"k8s.io/client-go/tools/record"

	"sigs.k8s.io/controller-runtime/pkg/event"

	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	"golang.org/x/sync/singleflight"
	certsigningreqv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth/gcp"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	contour "github.com/projectcontour/contour/apis/projectcontour/v1"

	banzaicloudv1alpha1 "github.com/banzaicloud/koperator/api/v1alpha1"
	banzaicloudv1beta1 "github.com/banzaicloud/koperator/api/v1beta1"
	"github.com/banzaicloud/koperator/controllers"
	"github.com/banzaicloud/koperator/pkg/health"
	"github.com/banzaicloud/koperator/pkg/k8sutil"
	"github.com/banzaicloud/koperator/pkg/kafkaclient"
	"github.com/banzaicloud/koperator/pkg/rbac/access"
	"github.com/banzaicloud/koperator/pkg/scale"
	"github.com/banzaicloud/koperator/pkg/util"
	"github.com/banzaicloud/koperator/pkg/webhooks"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	metrics.RegisterRESTClientMetrics(
		metrics.MetricRequestLatency,
		metrics.MetricDNSResolutionLatency,
		metrics.MetricRequestSize,
		metrics.MetricResponseSize,
		metrics.MetricRateLimiterLatency,
		metrics.MetricRequestRetry,
	)

	_ = clientgoscheme.AddToScheme(scheme)

	_ = banzaicloudv1alpha1.AddToScheme(scheme)

	_ = banzaicloudv1beta1.AddToScheme(scheme)

	_ = contour.AddToScheme(scheme)

	_ = certv1.AddToScheme(scheme)
	// +kubebuilder:scaffold:scheme
}

func main() {
	var (
		namespaces                        string
		metricsAddr                       string
		enableLeaderElection              bool
		webhookCertDir                    string
		webhookDisabled                   bool
		webhookServerPort                 int
		developmentLogging                bool
		verboseLogging                    bool
		certSigningDisabled               bool
		certManagerEnabled                bool
		contourEnabled                    bool
		maxKafkaTopicConcurrentReconciles int
		healthProbesAddr                  string
		leaderElectionID                  string
	)

	flag.StringVar(&namespaces, "namespaces", "", "Comma separated list of namespaces where operator listens for resources")
	flag.StringVar(&metricsAddr, "metrics-addr", ":8080", "The address the metric endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "enable-leader-election", false,
		"Enable leader election for controller manager. Enabling this will ensure there is only one active controller manager.")
	flag.StringVar(&leaderElectionID, "leader-election-id", "",
		"Name of the leader election Lease. Keep it the same across upgrades. If empty, it is derived from the watched namespaces.")
	flag.BoolVar(&webhookDisabled, "disable-webhooks", false, "Disable webhooks used to validate custom resources")
	flag.StringVar(&webhookCertDir, "tls-cert-dir", "/etc/webhook/certs", "The directory with a tls.key and tls.crt for serving HTTPS requests")
	flag.IntVar(&webhookServerPort, "webhook-server-port", 9443, "The port that the webhook server serves at")
	flag.BoolVar(&developmentLogging, "development", false, "Enable development logging")
	flag.BoolVar(&verboseLogging, "verbose", false, "Enable verbose logging")
	flag.BoolVar(&certManagerEnabled, "cert-manager-enabled", false, "Enable cert-manager integration")
	flag.BoolVar(&contourEnabled, "contour-enabled", false, "Enable Project Contour ingress integration. Requires Contour's HTTPProxy CRD to be installed in the cluster.")
	flag.BoolVar(&certSigningDisabled, "disable-cert-signing-support", false, "Disable native certificate signing integration")
	flag.IntVar(&maxKafkaTopicConcurrentReconciles, "max-kafka-topic-concurrent-reconciles", 10, "Define max amount of concurrent KafkaTopic reconciles")
	flag.StringVar(&healthProbesAddr, "health-probes-addr", ":8081", "The address the probe endpoint binds to.")
	flag.Parse()
	ctrl.SetLogger(util.CreateLogger(verboseLogging, developmentLogging))

	// An empty list means all namespaces. The Helm chart passes the watched namespaces.
	var namespaceList []string
	if namespaces != "" {
		namespaceList = strings.Split(namespaces, ",")
	} else {
		namespaces = os.Getenv("WATCH_NAMESPACE")
		namespaceList = strings.Split(namespaces, ",")
	}
	for i := range namespaceList {
		namespaceList[i] = strings.TrimSpace(namespaceList[i])
	}

	// adding indexers to KafkaTopics so that the KafkaTopic admission webhooks could work
	ctx := context.Background()

	if namespaces != "" {
		namespaceList = watchAccessibleNamespaces(ctx, namespaceList)
	}
	watchedNamespaces := make(map[string]cache.Config)
	for _, namespace := range namespaceList {
		watchedNamespaces[namespace] = cache.Config{}
	}

	// hash the watched namespaces to allow for more than one operator deployment per namespace
	// same watched namespaces will return the same hash so only one operator will be active
	if leaderElectionID == "" {
		leaderElectionID = fmt.Sprintf("%s-%x", "controller-leader-election-helper", util.GetMD5Hash(namespaces))
	}
	setupLog.Info("Using leader electrion id", "LeaderElectionID", leaderElectionID, "watched namespaces", namespaceList)

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:           scheme,
		LeaderElection:   enableLeaderElection,
		LeaderElectionID: leaderElectionID,
		WebhookServer: webhook.NewServer(webhook.Options{
			Port:    webhookServerPort,
			CertDir: webhookCertDir,
		}),
		HealthProbeBindAddress: healthProbesAddr,
		Metrics: server.Options{
			BindAddress: metricsAddr,
		},
		Cache: cache.Options{DefaultNamespaces: watchedNamespaces},
		// Read these from the API server. An informer needs cluster-wide list and watch, and without
		// them a cached Get blocks instead of returning the permission error.
		Client: client.Options{Cache: &client.CacheOptions{DisableFor: []client.Object{
			&corev1.Node{},
			&certv1.ClusterIssuer{},
			&certsigningreqv1.CertificateSigningRequest{},
		}}},
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	if err = mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to start /healthz endpoint")
		os.Exit(1)
	}

	if err = addReadinessChecks(mgr, webhookDisabled); err != nil {
		setupLog.Error(err, "unable to start /readyz endpoint")
		os.Exit(1)
	}

	if err = controllers.SetAlertManagerWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "AlertManagerForKafka")
		os.Exit(1)
	}

	kafkaClusterReconciler := &controllers.KafkaClusterReconciler{
		Client:              mgr.GetClient(),
		DirectClient:        mgr.GetAPIReader(),
		Namespaces:          namespaceList,
		KafkaClientProvider: kafkaclient.NewDefaultProvider(),
		Recorder:            eventRecorder(mgr),
		Health:              health.NewChecker(mgr.GetClient(), kafkaclient.NewDefaultProvider(), 0),
	}

	healthNudges := make(chan event.GenericEvent, 100)
	if err = controllers.SetupKafkaClusterWithManager(mgr, contourEnabled, healthNudges).Complete(kafkaClusterReconciler); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "KafkaCluster")
		os.Exit(1)
	}

	healthReconciler := &controllers.KafkaClusterHealthReconciler{
		Client:   mgr.GetClient(),
		Checker:  health.NewChecker(mgr.GetClient(), kafkaclient.NewDefaultProvider(), controllers.HealthMinKafkaInterval),
		Nudge:    healthNudges,
		Recorder: eventRecorder(mgr),
	}
	if err = controllers.SetupKafkaClusterHealthWithManager(mgr).Complete(healthReconciler); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "KafkaClusterHealth")
		os.Exit(1)
	}

	kafkaTopicReconciler := &controllers.KafkaTopicReconciler{
		Client:       mgr.GetClient(),
		DirectClient: mgr.GetAPIReader(),
		Scheme:       mgr.GetScheme(),
		Namespaces:   namespaceList,
	}

	if err = controllers.SetupKafkaTopicWithManager(mgr, maxKafkaTopicConcurrentReconciles).Complete(kafkaTopicReconciler); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "KafkaTopic")
		os.Exit(1)
	}

	// Create a new  kafka user reconciler
	kafkaUserReconciler := &controllers.KafkaUserReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}

	if err = controllers.SetupKafkaUserWithManager(mgr, !certSigningDisabled, certManagerEnabled).Complete(kafkaUserReconciler); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "KafkaUser")
		os.Exit(1)
	}

	kafkaClusterCCReconciler := &controllers.CruiseControlTaskReconciler{
		Client:       mgr.GetClient(),
		DirectClient: mgr.GetAPIReader(),
		Scheme:       mgr.GetScheme(),
		ScaleFactory: scale.ScaleFactoryFn(),
	}

	if err = controllers.SetupCruiseControlWithManager(mgr).Complete(kafkaClusterCCReconciler); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "CruiseControlTask")
		os.Exit(1)
	}

	cruiseControlOperationReconciler := controllers.CruiseControlOperationReconciler{
		Client:       mgr.GetClient(),
		DirectClient: mgr.GetAPIReader(),
		Scheme:       mgr.GetScheme(),
		ScaleFactory: scale.ScaleFactoryFn(),
	}

	if err = controllers.SetupCruiseControlOperationWithManager(mgr).Complete(&cruiseControlOperationReconciler); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "CruiseControlOperation")
		os.Exit(1)
	}

	cruiseControlOperationTTLReconciler := controllers.CruiseControlOperationTTLReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}

	if err = controllers.SetupCruiseControlOperationTTLWithManager(mgr).Complete(&cruiseControlOperationTTLReconciler); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "CruiseControlOperationTTL")
		os.Exit(1)
	}

	if !webhookDisabled {
		err = ctrl.NewWebhookManagedBy(mgr, &banzaicloudv1beta1.KafkaCluster{}).
			WithValidator(webhooks.KafkaClusterValidator{
				Log: mgr.GetLogger().WithName("webhooks").WithName("KafkaCluster"),
			}).
			Complete()
		if err != nil {
			setupLog.Error(err, "unable to create validating webhook", "Kind", "KafkaCluster")
			os.Exit(1)
		}
		err = ctrl.NewWebhookManagedBy(mgr, &banzaicloudv1alpha1.KafkaTopic{}).
			WithValidator(&webhooks.KafkaTopicValidator{
				Client:              mgr.GetClient(),
				NewKafkaFromCluster: kafkaclient.NewFromCluster,
				Log:                 mgr.GetLogger().WithName("webhooks").WithName("KafkaTopic"),
			}).
			Complete()
		if err != nil {
			setupLog.Error(err, "unable to create validating webhook", "Kind", "KafkaTopic")
			os.Exit(1)
		}
	}

	// +kubebuilder:scaffold:builder

	if err := k8sutil.AddKafkaTopicIndexers(ctx, mgr.GetCache()); err != nil {
		setupLog.Error(err, "unable to add indexers to manager's cache")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// watchAccessibleNamespaces returns the namespaces that the operator has access to, and logs the others.
func watchAccessibleNamespaces(ctx context.Context, namespaces []string) []string {
	c, err := client.New(ctrl.GetConfigOrDie(), client.Options{})
	if err != nil {
		setupLog.Error(err, "unable to create client")
		os.Exit(1)
	}
	accessible, missing, err := access.Check(ctx, c, namespaces)
	if err != nil {
		setupLog.Error(err, "unable to check namespace access")
		os.Exit(1)
	}
	for namespace, permissions := range missing {
		setupLog.Info("skipping namespace, the operator does not have access to it. Restart the operator after fixing permissions on this namespace",
			"namespace", namespace, "missingPermissions", permissions)
	}
	// an empty list would make the manager watch all namespaces
	if len(accessible) == 0 {
		setupLog.Error(errors.New("no accessible namespace"), "the operator does not have access to any watched namespace", "namespaces", namespaces)
		os.Exit(1)
	}
	return accessible
}

func addReadinessChecks(mgr ctrl.Manager, webhookDisabled bool) error {
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return err
	}
	if webhookDisabled {
		return nil
	}
	return mgr.AddReadyzCheck("webhook", webhookReadiness(mgr.GetWebhookServer().StartedChecker()))
}

func webhookReadiness(check healthz.Checker) healthz.Checker {
	// StartedChecker holds a lock through its TLS dial. Share the dial and bound each caller's wait.
	var checks singleflight.Group
	return func(req *http.Request) error {
		ctx, cancel := context.WithTimeout(req.Context(), 500*time.Millisecond)
		defer cancel()
		result := checks.DoChan("webhook", func() (any, error) {
			// StartedChecker does not use the HTTP request.
			return nil, check(nil)
		})
		select {
		case outcome := <-result:
			return outcome.Err
		case <-ctx.Done():
			return fmt.Errorf("wait for webhook readiness: %w", ctx.Err())
		}
	}
}

// eventRecorder records core/v1 events, which the chart grants. The newer recorder of controller-runtime writes
// events.k8s.io, which existing Roles do not allow.
func eventRecorder(mgr ctrl.Manager) record.EventRecorder {
	return mgr.GetEventRecorderFor("kafka-operator") //nolint:staticcheck
}
