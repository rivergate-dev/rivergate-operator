package controller

import (
	"testing"
	"time"

	v1alpha1 "github.com/rivergate-dev/rivergate-operator/api/v1alpha1"
)

func TestEffectiveRefreshInterval(t *testing.T) {
	if got, ok := effectiveRefreshInterval(0); !ok || got != 5*time.Minute {
		t.Fatalf("default interval = %s, valid=%v", got, ok)
	}
	for _, test := range []struct {
		value time.Duration
		valid bool
	}{
		{30 * time.Second, true},
		{24 * time.Hour, true},
		{29 * time.Second, false},
		{24*time.Hour + time.Second, false},
	} {
		_, ok := effectiveRefreshInterval(test.value)
		if ok != test.valid {
			t.Errorf("effectiveRefreshInterval(%s) valid=%v, want %v", test.value, ok, test.valid)
		}
	}
}

func TestResourceValidation(t *testing.T) {
	spec := v1alpha1.RivergateSecretSpec{StoreRef: "store", Organization: "org", Project: "project",
		Environment: "production", Secret: "secret-id", Target: v1alpha1.RivergateSecretTarget{Name: "app-secret", Key: "password"}}
	if !validSecretSpec(&spec) {
		t.Fatal("valid RivergateSecret spec was rejected")
	}
	spec.Target.Key = "invalid/key"
	if validSecretSpec(&spec) {
		t.Fatal("invalid Kubernetes Secret key was accepted")
	}
	if !validStoreSpec(&v1alpha1.RivergateStoreSpec{ClusterID: "production-cluster"}) {
		t.Fatal("valid RivergateStore spec was rejected")
	}
}

func TestRivergateOriginValidation(t *testing.T) {
	for _, test := range []struct {
		origin string
		valid  bool
	}{
		{"https://rivergate.example.com", true},
		{"http://127.0.0.1:8080", true},
		{"http://rivergate.example.com", false},
		{"https://user:pass@rivergate.example.com", false},
		{"https://rivergate.example.com/api", false},
		{"", false},
	} {
		if got := ValidRivergateOrigin(test.origin); got != test.valid {
			t.Errorf("ValidRivergateOrigin(%q)=%v, want %v", test.origin, got, test.valid)
		}
	}
}
