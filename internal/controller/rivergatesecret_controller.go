package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/rivergate-dev/rivergate-operator/api/v1alpha1"
	rivergate "github.com/rivergate-dev/rivergate-sdk-go"
)

const targetFinalizer = "rivergate.dev/secret-target-cleanup"

const (
	annotationManagedBy = "rivergate.dev/managed-by"
	annotationSourceUID = "rivergate.dev/source-uid"
	annotationVersion   = "rivergate.dev/source-version"
	managedByValue      = "rivergate-operator"
)

var secretKeyPattern = regexp.MustCompile(`^[-._A-Za-z0-9]{1,253}$`)

type RivergateSecretReconciler struct {
	client.Client
	APIReader  client.Reader
	HTTPClient *http.Client
	TokenFile  string
	ServerURL  string
}

func (r *RivergateSecretReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return builder.ControllerManagedBy(mgr).
		For(&v1alpha1.RivergateSecret{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&v1alpha1.RivergateStore{}, handler.EnqueueRequestsFromMapFunc(r.storeDependents), builder.WithPredicates(predicate.Funcs{
			CreateFunc: func(event.CreateEvent) bool { return true },
			UpdateFunc: func(e event.UpdateEvent) bool { return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() },
			DeleteFunc: func(event.DeleteEvent) bool { return true },
		})).Complete(r)
}

func (r *RivergateSecretReconciler) storeDependents(ctx context.Context, obj client.Object) []reconcile.Request {
	var resources v1alpha1.RivergateSecretList
	if err := r.List(ctx, &resources, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0)
	for i := range resources.Items {
		item := &resources.Items[i]
		if item.Spec.StoreRef == obj.GetName() {
			requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: item.Namespace, Name: item.Name}})
		}
	}
	return requests
}

func (r *RivergateSecretReconciler) Reconcile(ctx context.Context, request reconcile.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	var resource v1alpha1.RivergateSecret
	if err := r.Get(ctx, request.NamespacedName, &resource); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !resource.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &resource)
	}
	if !controllerutil.ContainsFinalizer(&resource, targetFinalizer) {
		controllerutil.AddFinalizer(&resource, targetFinalizer)
		if err := r.Update(ctx, &resource); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true}, nil
	}

	interval, valid := effectiveRefreshInterval(resource.Spec.RefreshInterval.Duration)
	if !valid || !validSecretSpec(&resource.Spec) {
		return ctrl.Result{RequeueAfter: 5 * time.Minute}, r.setCondition(ctx, &resource, metav1.ConditionFalse,
			"InvalidSpec", "RivergateSecret fields or refresh interval are invalid.")
	}
	var store v1alpha1.RivergateStore
	if err := r.Get(ctx, types.NamespacedName{Namespace: resource.Namespace, Name: resource.Spec.StoreRef}, &store); err != nil {
		return r.reconcileFailure(ctx, &resource, "StoreUnavailable", nil)
	}
	if !validStoreSpec(&store.Spec) || !ValidRivergateOrigin(r.ServerURL) {
		return ctrl.Result{RequeueAfter: retryInterval}, r.setCondition(ctx, &resource, metav1.ConditionFalse,
			"InvalidStore", "RivergateStore connection metadata is invalid.")
	}
	projectedJWT, err := r.readProjectedToken()
	if err != nil {
		logger.V(1).Info("projected workload credential unavailable", "namespace", resource.Namespace, "name", resource.Name)
		return r.reconcileFailure(ctx, &resource, "CredentialUnavailable", nil)
	}
	defer clear(projectedJWT)
	workloadToken, err := rivergate.ExchangeWorkloadToken(ctx, r.ServerURL, store.Spec.ClusterID, string(projectedJWT), r.HTTPClient)
	if err != nil {
		logger.V(1).Info("Rivergate workload token exchange failed", "namespace", resource.Namespace, "name", resource.Name)
		return r.reconcileFailure(ctx, &resource, "AuthenticationFailed", err)
	}
	apiClient, err := rivergate.NewClient(r.ServerURL, workloadToken.AccessToken, rivergate.WithHTTPClient(r.HTTPClient))
	if err != nil {
		return r.reconcileFailure(ctx, &resource, "RivergateUnavailable", err)
	}
	metadata, err := apiClient.GetSecret(ctx, resource.Spec.Organization, resource.Spec.Project,
		resource.Spec.Environment, resource.Spec.Secret)
	if err != nil {
		return r.reconcileFailure(ctx, &resource, "SecretUnavailable", err)
	}
	value, err := apiClient.GetSecretValue(ctx, resource.Spec.Organization, resource.Spec.Project,
		resource.Spec.Environment, resource.Spec.Secret, metadata.Version)
	if err != nil {
		return r.reconcileFailure(ctx, &resource, "SecretUnavailable", err)
	}
	if err := r.writeTarget(ctx, &resource, metadata.Version, value); err != nil {
		return r.reconcileFailure(ctx, &resource, "TargetUnavailable", nil)
	}
	if err := r.setSuccess(ctx, &resource, metadata.Version); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: interval}, nil
}

const retryInterval = 30 * time.Second

func effectiveRefreshInterval(value time.Duration) (time.Duration, bool) {
	if value == 0 {
		return 5 * time.Minute, true
	}
	return value, value >= 30*time.Second && value <= 24*time.Hour
}

func validSecretSpec(spec *v1alpha1.RivergateSecretSpec) bool {
	if spec == nil || spec.StoreRef == "" || spec.Organization == "" || spec.Project == "" || spec.Environment == "" ||
		spec.Secret == "" || spec.Target.Name == "" || len(validation.IsDNS1123Subdomain(spec.Target.Name)) > 0 ||
		!secretKeyPattern.MatchString(spec.Target.Key) {
		return false
	}
	return spec.DeletionPolicy == "" || spec.DeletionPolicy == "Retain" || spec.DeletionPolicy == "Delete"
}

func validStoreSpec(spec *v1alpha1.RivergateStoreSpec) bool {
	return spec != nil && spec.ClusterID != "" && len(spec.ClusterID) <= 128
}

func ValidRivergateOrigin(serverURL string) bool {
	parsed, err := url.Parse(serverURL)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" ||
		(parsed.Path != "" && parsed.Path != "/") {
		return false
	}
	return parsed.Scheme == "https" || (parsed.Scheme == "http" && (parsed.Hostname() == "localhost" || parsed.Hostname() == "127.0.0.1" || parsed.Hostname() == "::1"))
}

func (r *RivergateSecretReconciler) readProjectedToken() ([]byte, error) {
	if r.TokenFile == "" {
		return nil, errors.New("projected token file is not configured")
	}
	file, err := os.Open(r.TokenFile)
	if err != nil {
		return nil, errors.New("projected token is unavailable")
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 16*1024+1))
	if err != nil || len(data) == 0 || len(data) > 16*1024 {
		clear(data)
		return nil, errors.New("projected token is invalid")
	}
	token := append([]byte(nil), bytes.TrimSpace(data)...)
	clear(data)
	if len(token) == 0 {
		return nil, errors.New("projected token is invalid")
	}
	return token, nil
}

func (r *RivergateSecretReconciler) writeTarget(ctx context.Context, source *v1alpha1.RivergateSecret, version int, value string) error {
	key := types.NamespacedName{Namespace: source.Namespace, Name: source.Spec.Target.Name}
	var target corev1.Secret
	err := r.APIReader.Get(ctx, key, &target)
	if apierrors.IsNotFound(err) {
		target = corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}
	} else if err != nil {
		return errors.New("read target Secret")
	} else if target.Annotations[annotationManagedBy] != managedByValue || target.Annotations[annotationSourceUID] != string(source.UID) {
		return errors.New("refuse to replace a Secret not owned by this RivergateSecret")
	}
	if target.Annotations == nil {
		target.Annotations = make(map[string]string)
	}
	valueBytes := []byte(value)
	defer clear(valueBytes)
	if target.Annotations[annotationManagedBy] == managedByValue &&
		target.Annotations[annotationSourceUID] == string(source.UID) &&
		target.Annotations[annotationVersion] == fmt.Sprint(version) && target.Type == corev1.SecretTypeOpaque &&
		len(target.Data) == 1 && bytes.Equal(target.Data[source.Spec.Target.Key], valueBytes) {
		return nil
	}
	target.Annotations[annotationManagedBy] = managedByValue
	target.Annotations[annotationSourceUID] = string(source.UID)
	target.Annotations[annotationVersion] = fmt.Sprint(version)
	target.Type = corev1.SecretTypeOpaque
	target.Data = map[string][]byte{source.Spec.Target.Key: valueBytes}
	if apierrors.IsNotFound(err) {
		if err := r.Create(ctx, &target); err != nil {
			return errors.New("create target Secret")
		}
		return nil
	}
	if err := r.Update(ctx, &target); err != nil {
		return errors.New("update target Secret")
	}
	return nil
}

func (r *RivergateSecretReconciler) setSuccess(ctx context.Context, resource *v1alpha1.RivergateSecret, version int) error {
	before := resource.DeepCopyObject().(*v1alpha1.RivergateSecret)
	now := metav1.Now()
	resource.Status.ObservedGeneration = resource.Generation
	resource.Status.LastSyncTime = &now
	resource.Status.SecretVersion = version
	apiMeta.SetStatusCondition(&resource.Status.Conditions, metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue,
		Reason: "Synced", Message: "Rivergate secret value synchronized.", ObservedGeneration: resource.Generation})
	return r.Status().Patch(ctx, resource, client.MergeFrom(before))
}

func (r *RivergateSecretReconciler) reconcileFailure(ctx context.Context, resource *v1alpha1.RivergateSecret, reason string, cause error) (ctrl.Result, error) {
	if err := r.setCondition(ctx, resource, metav1.ConditionFalse, reason, "Rivergate secret synchronization failed; details are omitted to avoid leaking secret material."); err != nil {
		return ctrl.Result{}, err
	}
	var apiErr *rivergate.APIError
	if errors.As(cause, &apiErr) && apiErr.RetryAfter > 0 {
		delay := apiErr.RetryAfter
		if delay < time.Second {
			delay = time.Second
		}
		if delay > time.Hour {
			delay = time.Hour
		}
		return ctrl.Result{RequeueAfter: delay}, nil
	}
	return ctrl.Result{}, errors.New("Rivergate secret synchronization failed")
}

func (r *RivergateSecretReconciler) setCondition(ctx context.Context, resource *v1alpha1.RivergateSecret, status metav1.ConditionStatus, reason, message string) error {
	before := resource.DeepCopyObject().(*v1alpha1.RivergateSecret)
	resource.Status.ObservedGeneration = resource.Generation
	apiMeta.SetStatusCondition(&resource.Status.Conditions, metav1.Condition{Type: "Ready", Status: status,
		Reason: reason, Message: message, ObservedGeneration: resource.Generation})
	return r.Status().Patch(ctx, resource, client.MergeFrom(before))
}

func (r *RivergateSecretReconciler) finalize(ctx context.Context, resource *v1alpha1.RivergateSecret) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(resource, targetFinalizer) {
		return ctrl.Result{}, nil
	}
	if resource.Spec.DeletionPolicy == "Delete" {
		if len(validation.IsDNS1123Subdomain(resource.Spec.Target.Name)) > 0 {
			controllerutil.RemoveFinalizer(resource, targetFinalizer)
			return ctrl.Result{}, r.Update(ctx, resource)
		}
		key := types.NamespacedName{Namespace: resource.Namespace, Name: resource.Spec.Target.Name}
		var target corev1.Secret
		if err := r.APIReader.Get(ctx, key, &target); err == nil {
			if target.Annotations[annotationManagedBy] == managedByValue && target.Annotations[annotationSourceUID] == string(resource.UID) {
				if err := r.Delete(ctx, &target); err != nil && !apierrors.IsNotFound(err) {
					return ctrl.Result{}, err
				}
			}
		} else if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
	}
	controllerutil.RemoveFinalizer(resource, targetFinalizer)
	return ctrl.Result{}, r.Update(ctx, resource)
}
