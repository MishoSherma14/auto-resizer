/*
Copyright 2026.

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
	"crypto/tls"
	"flag"
	"os"
	"strings"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	metricsv1beta1 "k8s.io/metrics/pkg/apis/metrics/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	autoscalev1 "example.io/auto-resize-controller/api/v1"
	"example.io/auto-resize-controller/internal/certs"
	"example.io/auto-resize-controller/internal/controller"
	webhookv1 "example.io/auto-resize-controller/internal/webhook/v1"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(metricsv1beta1.AddToScheme(scheme))
	utilruntime.Must(autoscalev1.AddToScheme(scheme))
}

func main() {
	var probeAddr, webhookService, webhookConfiguration string
	var leaderElect bool
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&leaderElect, "leader-elect", false, "Ensure that only one replica is active.")
	flag.StringVar(&webhookService, "webhook-service", "",
		"The Service of the pod webhook, as namespace/name. Its certificate is kept in the Secret name-cert. "+
			"Without it the webhook is off and no pod is replaced.")
	flag.StringVar(&webhookConfiguration, "webhook-configuration", "",
		"The MutatingWebhookConfiguration that has to trust the certificate.")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	webhookOn := webhookService != ""
	webhookNamespace, webhookName, ok := strings.Cut(webhookService, "/")
	if webhookOn && (!ok || webhookConfiguration == "") {
		setupLog.Error(nil, "--webhook-service must be namespace/name and needs --webhook-configuration")
		os.Exit(1)
	}
	certificate := &certs.Manager{
		Secret:        types.NamespacedName{Namespace: webhookNamespace, Name: webhookName + "-cert"},
		Configuration: webhookConfiguration,
		Host:          webhookName + "." + webhookNamespace + ".svc",
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		// No metrics endpoint: protecting it would need extra cluster-wide permissions.
		Metrics:                       metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:        probeAddr,
		LeaderElection:                leaderElect,
		LeaderElectionID:              "auto-resize-controller.example.io",
		LeaderElectionReleaseOnCancel: true,
		// Every pod and ReplicaSet is cached; managedFields would be a large part of that.
		Cache: cache.Options{DefaultTransform: cache.TransformStripManagedFields()},
		// It listens only once a webhook is registered.
		WebhookServer: webhook.NewServer(webhook.Options{
			TLSOpts: []func(*tls.Config){func(c *tls.Config) { c.GetCertificate = certificate.GetCertificate }},
		}),
	})
	if err != nil {
		setupLog.Error(err, "Failed to start manager")
		os.Exit(1)
	}

	if err := (&controller.ClusterAutoResizeReconciler{
		Client:        mgr.GetClient(),
		MetricsReader: mgr.GetAPIReader(),
		ProfileReader: mgr.GetAPIReader(),
		RecreatePods:  webhookOn,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "clusterautoresize")
		os.Exit(1)
	}
	if webhookOn {
		certificate.Reader, certificate.Writer = mgr.GetAPIReader(), mgr.GetClient()
		if err := mgr.Add(certificate); err != nil {
			setupLog.Error(err, "Failed to set up the webhook certificate")
			os.Exit(1)
		}
		if err := mgr.AddReadyzCheck("certificate", certificate.Ready); err != nil {
			setupLog.Error(err, "Failed to set up certificate ready check")
			os.Exit(1)
		}
		if err := webhookv1.SetupPodWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "Pod")
			os.Exit(1)
		}
		if err := mgr.AddReadyzCheck("webhook", mgr.GetWebhookServer().StartedChecker()); err != nil {
			setupLog.Error(err, "Failed to set up webhook ready check")
			os.Exit(1)
		}
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("Starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "Failed to run manager")
		os.Exit(1)
	}
}
