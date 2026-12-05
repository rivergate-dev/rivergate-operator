package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/rivergate-dev/rivergate-operator/api/v1alpha1"
)

func TestReconcileWithAPIServerAndRecoverFromRivergateFailure(t *testing.T) {
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run the controller envtest")
	}

	root := filepath.Join("..", "..", "config", "crd", "bases")
	environment := &envtest.Environment{
		CRDDirectoryPaths:     []string{root},
		BinaryAssetsDirectory: assets,
		ErrorIfCRDPathMissing: true,
	}
	configuration, err := environment.Start()
	if err != nil {
		t.Fatalf("start Kubernetes API test environment: %v", err)
	}
	t.Cleanup(func() {
		if err := environment.Stop(); err != nil {
			t.Errorf("stop Kubernetes API test environment: %v", err)
		}
	})

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kubeClient, err := client.New(configuration, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("create Kubernetes API client: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	const namespace = "rivergate-envtest"
	if err := kubeClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}); err != nil {
		t.Fatalf("create test namespace: %v", err)
	}

	var failValue atomic.Bool
	const expectedValue = "envtest-secret-value"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/auth/workload/token-exchange":
			var body struct {
				ClusterID string `json:"cluster_id"`
				Token     string `json:"service_account_token"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.ClusterID != "envtest-cluster" || body.Token != "projected-test-jwt" {
				http.Error(w, `{"error":{"code":"invalid_request"}}`, http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "rg_wat_envtest", "token_type": "Bearer",
				"expires_at": time.Now().UTC().Add(5 * time.Minute), "expires_in": 300})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/secrets/envtest-secret"):
			_ = json.NewEncoder(w).Encode(map[string]any{"version": 3})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/secrets/envtest-secret/versions/3"):
			if failValue.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"code":"upstream_unavailable","message":"must-not-enter-status-secret"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"value": expectedValue})
		default:
			http.Error(w, `{"error":{"code":"not_found"}}`, http.StatusNotFound)
		}
	}))
	t.Cleanup(api.Close)

	tokenPath := filepath.Join(t.TempDir(), "projected-token")
	if err := os.WriteFile(tokenPath, []byte("projected-test-jwt\n"), 0o600); err != nil {
		t.Fatalf("write projected-token fixture: %v", err)
	}
	reconciler := &RivergateSecretReconciler{Client: kubeClient, APIReader: kubeClient,
		HTTPClient: api.Client(), TokenFile: tokenPath, ServerURL: api.URL}
	store := &v1alpha1.RivergateStore{ObjectMeta: metav1.ObjectMeta{Name: "test-store", Namespace: namespace},
		Spec: v1alpha1.RivergateStoreSpec{ClusterID: "envtest-cluster"}}
	resource := &v1alpha1.RivergateSecret{ObjectMeta: metav1.ObjectMeta{Name: "test-secret", Namespace: namespace},
		Spec: v1alpha1.RivergateSecretSpec{StoreRef: store.Name, Organization: "org", Project: "project",
			Environment: "production", Secret: "envtest-secret", RefreshInterval: metav1.Duration{Duration: 5 * time.Minute},
			Target: v1alpha1.RivergateSecretTarget{Name: "synced-secret", Key: "password"}}}
	if err := kubeClient.Create(ctx, store); err != nil {
		t.Fatalf("create RivergateStore: %v", err)
	}
	if err := kubeClient.Create(ctx, resource); err != nil {
		t.Fatalf("create RivergateSecret: %v", err)
	}
	request := types.NamespacedName{Namespace: namespace, Name: resource.Name}
	if _, err := reconciler.Reconcile(ctx, reconcileRequest(request)); err != nil {
		t.Fatalf("first reconcile adds finalizer: %v", err)
	}
	if _, err := reconciler.Reconcile(ctx, reconcileRequest(request)); err != nil {
		t.Fatalf("reconcile delivers source value: %v", err)
	}

	var target corev1.Secret
	if err := kubeClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "synced-secret"}, &target); err != nil {
		t.Fatalf("read delivered Kubernetes Secret: %v", err)
	}
	if got := string(target.Data["password"]); got != expectedValue {
		t.Fatal("delivered value did not match the configured fixture")
	}
	var observed v1alpha1.RivergateSecret
	if err := kubeClient.Get(ctx, request, &observed); err != nil {
		t.Fatalf("read RivergateSecret status: %v", err)
	}
	if observed.Status.SecretVersion != 3 || observed.Status.LastSyncTime == nil {
		t.Fatalf("successful sync status missing version/time: %#v", observed.Status)
	}
	lastSuccess := observed.Status.LastSyncTime.DeepCopy()

	failValue.Store(true)
	if _, err := reconciler.Reconcile(ctx, reconcileRequest(request)); err == nil {
		t.Fatal("expected Rivergate value failure to be retried")
	}
	if err := kubeClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "synced-secret"}, &target); err != nil {
		t.Fatalf("read last-known-good target after API failure: %v", err)
	}
	if got := string(target.Data["password"]); got != expectedValue {
		t.Fatal("failed refresh changed the last-known-good target value")
	}
	if err := kubeClient.Get(ctx, request, &observed); err != nil {
		t.Fatalf("read failure status: %v", err)
	}
	if observed.Status.LastSyncTime == nil || !observed.Status.LastSyncTime.Time.Equal(lastSuccess.Time) {
		t.Fatal("failed refresh changed last successful sync time")
	}
	failedConditionFound := false
	for _, condition := range observed.Status.Conditions {
		if condition.Type == "Ready" && condition.Status == metav1.ConditionFalse && condition.Reason == "SecretUnavailable" {
			failedConditionFound = true
		}
		if strings.Contains(condition.Message, "must-not-enter-status-secret") {
			t.Fatal("Rivergate error response leaked into status")
		}
	}
	if !failedConditionFound {
		t.Fatalf("sanitized failure condition was not recorded: %#v", observed.Status.Conditions)
	}

	failValue.Store(false)
	if _, err := reconciler.Reconcile(ctx, reconcileRequest(request)); err != nil {
		t.Fatalf("reconcile after Rivergate recovery: %v", err)
	}
	if err := kubeClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "synced-secret"}, &target); err != nil {
		t.Fatalf("read target after recovery: %v", err)
	}
	if string(target.Data["password"]) != expectedValue {
		t.Fatal("successful recovery did not restore the source value")
	}
}

func reconcileRequest(key types.NamespacedName) reconcile.Request {
	return reconcile.Request{NamespacedName: key}
}
