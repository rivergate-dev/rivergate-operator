package main

import (
	"errors"
	"net/http"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	v1alpha1 "github.com/rivergate-dev/rivergate-operator/api/v1alpha1"
	"github.com/rivergate-dev/rivergate-operator/internal/controller"
)

func main() {
	if err := run(); err != nil {
		_, _ = os.Stderr.WriteString("rivergate-operator: startup or controller failure\n")
		os.Exit(1)
	}
}

func run() error {
	watchNamespace := os.Getenv("WATCH_NAMESPACE")
	tokenFile := os.Getenv("RIVERGATE_SA_TOKEN_FILE")
	serverURL := os.Getenv("RIVERGATE_SERVER_URL")
	if watchNamespace == "" || tokenFile == "" || serverURL == "" || !controller.ValidRivergateOrigin(serverURL) {
		return errors.New("WATCH_NAMESPACE, RIVERGATE_SA_TOKEN_FILE, and a valid RIVERGATE_SERVER_URL are required")
	}
	ctrl.SetLogger(zap.New(zap.UseDevMode(false)))
	kubeConfig, err := ctrlconfig.GetConfig()
	if err != nil {
		return errors.New("load Kubernetes configuration")
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		return errors.New("register core Kubernetes types")
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		return errors.New("register Rivergate API types")
	}
	manager, err := ctrl.NewManager(kubeConfig, ctrl.Options{
		Scheme:                 scheme,
		Cache:                  cache.Options{DefaultNamespaces: map[string]cache.Config{watchNamespace: {}}},
		Metrics:                metricsserver.Options{BindAddress: "127.0.0.1:8081"},
		HealthProbeBindAddress: ":8082",
		LeaderElection:         false,
	})
	if err != nil {
		return errors.New("create Rivergate Operator manager")
	}
	httpClient := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	reconciler := &controller.RivergateSecretReconciler{Client: manager.GetClient(), APIReader: manager.GetAPIReader(),
		HTTPClient: httpClient, TokenFile: tokenFile, ServerURL: serverURL}
	if err := reconciler.SetupWithManager(manager); err != nil {
		return errors.New("register RivergateSecret controller")
	}
	certificateReconciler := &controller.RivergateCertificateReconciler{Client: manager.GetClient(), APIReader: manager.GetAPIReader(),
		HTTPClient: httpClient, TokenFile: tokenFile, ServerURL: serverURL}
	if err := certificateReconciler.SetupWithManager(manager); err != nil {
		return errors.New("register RivergateCertificate controller")
	}
	if err := manager.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return errors.New("register liveness check")
	}
	if err := manager.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return errors.New("register readiness check")
	}
	return manager.Start(ctrl.SetupSignalHandler())
}
