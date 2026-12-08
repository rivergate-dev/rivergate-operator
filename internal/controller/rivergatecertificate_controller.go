package controller

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"net/http"
	"os"
	"sort"
	"strings"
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

const certificateFinalizer = "rivergate.dev/certificate-target-cleanup"

type RivergateCertificateReconciler struct {
	client.Client
	APIReader  client.Reader
	HTTPClient *http.Client
	TokenFile  string
	ServerURL  string
}

func (r *RivergateCertificateReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return builder.ControllerManagedBy(mgr).
		For(&v1alpha1.RivergateCertificate{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&v1alpha1.RivergateStore{}, handler.EnqueueRequestsFromMapFunc(r.certificateStoreDependents), builder.WithPredicates(predicate.Funcs{
			CreateFunc: func(event.CreateEvent) bool { return true },
			UpdateFunc: func(e event.UpdateEvent) bool { return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() },
			DeleteFunc: func(event.DeleteEvent) bool { return true },
		})).Complete(r)
}

func (r *RivergateCertificateReconciler) certificateStoreDependents(ctx context.Context, obj client.Object) []reconcile.Request {
	var resources v1alpha1.RivergateCertificateList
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

func (r *RivergateCertificateReconciler) Reconcile(ctx context.Context, request reconcile.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	var resource v1alpha1.RivergateCertificate
	if err := r.Get(ctx, request.NamespacedName, &resource); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !resource.DeletionTimestamp.IsZero() {
		return r.finalizeCertificate(ctx, &resource)
	}
	if !controllerutil.ContainsFinalizer(&resource, certificateFinalizer) {
		controllerutil.AddFinalizer(&resource, certificateFinalizer)
		if err := r.Update(ctx, &resource); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true}, nil
	}
	if !validCertificateSpec(&resource.Spec) {
		return ctrl.Result{RequeueAfter: 5 * time.Minute}, r.setCertificateCondition(ctx, &resource, metav1.ConditionFalse, "InvalidSpec", "RivergateCertificate fields are invalid.")
	}
	var store v1alpha1.RivergateStore
	if err := r.Get(ctx, types.NamespacedName{Namespace: resource.Namespace, Name: resource.Spec.StoreRef}, &store); err != nil {
		return r.certificateFailure(ctx, &resource, "StoreUnavailable")
	}
	if !validStoreSpec(&store.Spec) || !ValidRivergateOrigin(r.ServerURL) {
		return ctrl.Result{RequeueAfter: retryInterval}, r.setCertificateCondition(ctx, &resource, metav1.ConditionFalse, "InvalidStore", "RivergateStore connection metadata is invalid.")
	}
	var target corev1.Secret
	targetName := certificateTargetName(&resource)
	err := r.Get(ctx, types.NamespacedName{Namespace: resource.Namespace, Name: targetName}, &target)
	if err == nil && !ownedByCertificate(&target, &resource) {
		return ctrl.Result{RequeueAfter: retryInterval}, r.setCertificateCondition(ctx, &resource, metav1.ConditionFalse, "TargetConflict", "Refusing to replace a Secret not owned by this RivergateCertificate.")
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return r.certificateFailure(ctx, &resource, "TargetUnavailable")
	}
	if !shouldIssueCertificate(&resource.Status, resource.Generation, resource.Spec.RenewBefore.Duration, time.Now()) {
		return ctrl.Result{RequeueAfter: certificateRequeueAfter(&resource.Status, resource.Spec.RenewBefore.Duration, time.Now())}, nil
	}
	projectedJWT, err := os.ReadFile(r.TokenFile)
	if err != nil {
		return r.certificateFailure(ctx, &resource, "CredentialUnavailable")
	}
	defer clear(projectedJWT)
	workloadToken, err := rivergate.ExchangeWorkloadToken(ctx, r.ServerURL, store.Spec.ClusterID, string(projectedJWT), r.HTTPClient)
	if err != nil {
		logger.V(1).Info("Rivergate workload token exchange failed", "namespace", resource.Namespace, "name", resource.Name)
		return r.certificateFailure(ctx, &resource, "AuthenticationFailed")
	}
	apiClient, err := rivergate.NewClient(r.ServerURL, workloadToken.AccessToken, rivergate.WithHTTPClient(r.HTTPClient))
	if err != nil {
		return r.certificateFailure(ctx, &resource, "RivergateUnavailable")
	}
	privateKey, csrPEM, privatePEM, err := generateLeafCSR(&resource.Spec)
	if err != nil {
		return r.certificateFailure(ctx, &resource, "KeyGenerationFailed")
	}
	defer privateKey.D.SetInt64(0)
	defer clear(privatePEM)
	defer clear(csrPEM)
	issueInput := rivergate.CertificateIssueInput{CSRPEM: string(csrPEM), Purpose: certificatePurpose(&resource.Spec)}
	var issued rivergate.Certificate
	if resource.Spec.ACMEAccountID != "" {
		if resource.Status.CertificateID != "" && resource.Generation == resource.Status.ObservedGeneration {
			issued, err = apiClient.RenewACMECertificate(ctx, resource.Spec.Organization, resource.Spec.Project, resource.Spec.ACMEAccountID, resource.Spec.DNSProviderID, resource.Status.CertificateID, issueInput)
		} else {
			issued, err = apiClient.IssueACMECertificate(ctx, resource.Spec.Organization, resource.Spec.Project, resource.Spec.ACMEAccountID, resource.Spec.DNSProviderID, issueInput)
		}
	} else if resource.Status.CertificateID != "" && resource.Generation == resource.Status.ObservedGeneration {
		issued, err = apiClient.RenewCertificate(ctx, resource.Spec.Organization, resource.Spec.Project, resource.Status.CertificateID, issueInput)
	} else {
		issued, err = apiClient.IssueCertificate(ctx, resource.Spec.Organization, resource.Spec.Project, resource.Spec.CAID, issueInput)
	}
	if err != nil {
		return r.certificateFailure(ctx, &resource, "CertificateIssuanceFailed")
	}
	parsed, err := x509.ParseCertificate(pemBytes(issued.CertificatePEM))
	if err != nil || !sameCertificatePublicKey(parsed.PublicKey, privateKey.Public()) {
		return r.certificateFailure(ctx, &resource, "CertificateResponseInvalid")
	}
	if !sameDNSNames(parsed.DNSNames, resource.Spec.DNSNames) || !parsed.NotAfter.After(time.Now()) {
		return r.certificateFailure(ctx, &resource, "CertificatePolicyMismatch")
	}
	certificateChain := issued.CertificateChainPEM
	if certificateChain == "" {
		certificateChain = issued.CertificatePEM
	}
	if err := r.writeCertificateSecret(ctx, &resource, certificateChain, privatePEM, issued.ID, issued.SerialNumber); err != nil {
		return r.certificateFailure(ctx, &resource, "TargetUnavailable")
	}
	now := metav1.NewTime(time.Now().UTC())
	expiry := metav1.NewTime(parsed.NotAfter)
	before := resource.DeepCopyObject().(*v1alpha1.RivergateCertificate)
	resource.Status.ObservedGeneration = resource.Generation
	resource.Status.CertificateID = issued.ID
	resource.Status.SerialNumber = issued.SerialNumber
	resource.Status.NotAfter = &expiry
	resource.Status.LastRenewalTime = &now
	apiMeta.SetStatusCondition(&resource.Status.Conditions, metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "CertificateIssued", Message: "Certificate is installed in the target Kubernetes Secret.", ObservedGeneration: resource.Generation, LastTransitionTime: now})
	if err := r.Status().Patch(ctx, &resource, client.MergeFrom(before)); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: certificateRequeueAfter(&resource.Status, resource.Spec.RenewBefore.Duration, time.Now())}, nil
}

func validCertificateSpec(spec *v1alpha1.RivergateCertificateSpec) bool {
	acmeConfigured := spec.ACMEAccountID != "" || spec.DNSProviderID != ""
	if spec.StoreRef == "" || spec.Organization == "" || spec.Project == "" || spec.CommonName == "" || len(spec.CommonName) > 255 || len(spec.DNSNames) == 0 || len(spec.DNSNames) > 64 {
		return false
	}
	if acmeConfigured {
		if len(spec.ACMEAccountID) != 32 || len(spec.DNSProviderID) != 32 || spec.CAID != "" || spec.Purpose != "" && spec.Purpose != "server_auth" {
			return false
		}
	} else if len(spec.CAID) != 32 {
		return false
	}
	if spec.TargetName != "" && len(validation.IsDNS1123Subdomain(spec.TargetName)) > 0 {
		return false
	}
	if spec.Purpose != "" && spec.Purpose != "server_auth" && spec.Purpose != "client_auth" && spec.Purpose != "code_signing" && spec.Purpose != "email_protection" {
		return false
	}
	if spec.DeletionPolicy != "" && spec.DeletionPolicy != "Retain" && spec.DeletionPolicy != "Delete" {
		return false
	}
	if spec.RenewBefore.Duration != 0 && (spec.RenewBefore.Duration < 24*time.Hour || spec.RenewBefore.Duration > 90*24*time.Hour) {
		return false
	}
	for _, name := range spec.DNSNames {
		baseName := strings.TrimPrefix(name, "*.")
		if len(validation.IsDNS1123Subdomain(baseName)) > 0 || strings.Contains(baseName, "*") || strings.HasPrefix(name, "*.") && !acmeConfigured {
			return false
		}
	}
	return true
}

func generateLeafCSR(spec *v1alpha1.RivergateCertificateSpec) (*ecdsa.PrivateKey, []byte, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: spec.CommonName}, DNSNames: append([]string(nil), spec.DNSNames...)}, key)
	if err != nil {
		return nil, nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, nil, err
	}
	csr := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
	private := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	clear(keyDER)
	return key, csr, private, nil
}

func (r *RivergateCertificateReconciler) writeCertificateSecret(ctx context.Context, resource *v1alpha1.RivergateCertificate, certificate string, privateKey []byte, certificateID, serial string) error {
	name := certificateTargetName(resource)
	var target corev1.Secret
	err := r.Get(ctx, types.NamespacedName{Namespace: resource.Namespace, Name: name}, &target)
	if apierrors.IsNotFound(err) {
		target = corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: resource.Namespace}}
	} else if err != nil {
		return err
	} else if !ownedByCertificate(&target, resource) {
		return errors.New("certificate target is not owned by this resource")
	}
	if target.Annotations == nil {
		target.Annotations = map[string]string{}
	}
	target.Annotations[annotationManagedBy] = managedByValue
	target.Annotations[annotationSourceUID] = string(resource.UID)
	target.Annotations["rivergate.dev/certificate-id"] = certificateID
	target.Annotations["rivergate.dev/certificate-serial"] = serial
	target.Type = corev1.SecretTypeTLS
	target.Data = map[string][]byte{corev1.TLSCertKey: []byte(certificate), corev1.TLSPrivateKeyKey: append([]byte(nil), privateKey...)}
	if err := controllerutil.SetControllerReference(resource, &target, r.Scheme()); err != nil {
		return err
	}
	if target.ResourceVersion == "" {
		return r.Create(ctx, &target)
	}
	return r.Update(ctx, &target)
}

func (r *RivergateCertificateReconciler) finalizeCertificate(ctx context.Context, resource *v1alpha1.RivergateCertificate) (ctrl.Result, error) {
	if resource.Spec.DeletionPolicy == "Delete" {
		var target corev1.Secret
		err := r.Get(ctx, types.NamespacedName{Namespace: resource.Namespace, Name: certificateTargetName(resource)}, &target)
		if err == nil && ownedByCertificate(&target, resource) {
			if err := r.Delete(ctx, &target); err != nil && !apierrors.IsNotFound(err) {
				return ctrl.Result{}, err
			}
		} else if err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
	}
	controllerutil.RemoveFinalizer(resource, certificateFinalizer)
	return ctrl.Result{}, r.Update(ctx, resource)
}

func (r *RivergateCertificateReconciler) certificateFailure(ctx context.Context, resource *v1alpha1.RivergateCertificate, reason string) (ctrl.Result, error) {
	err := r.setCertificateCondition(ctx, resource, metav1.ConditionFalse, reason, "Certificate reconciliation could not complete; the last installed certificate is retained.")
	return ctrl.Result{RequeueAfter: retryInterval}, err
}

func (r *RivergateCertificateReconciler) setCertificateCondition(ctx context.Context, resource *v1alpha1.RivergateCertificate, status metav1.ConditionStatus, reason, message string) error {
	before := resource.DeepCopyObject().(*v1alpha1.RivergateCertificate)
	now := metav1.NewTime(time.Now().UTC())
	apiMeta.SetStatusCondition(&resource.Status.Conditions, metav1.Condition{Type: "Ready", Status: status, Reason: reason, Message: message, ObservedGeneration: resource.Generation, LastTransitionTime: now})
	return r.Status().Patch(ctx, resource, client.MergeFrom(before))
}

func shouldIssueCertificate(status *v1alpha1.RivergateCertificateStatus, generation int64, renewBefore time.Duration, now time.Time) bool {
	if status.CertificateID == "" || status.ObservedGeneration != generation || status.NotAfter == nil {
		return true
	}
	if renewBefore == 0 {
		renewBefore = 30 * 24 * time.Hour
	}
	return !now.Add(renewBefore).Before(status.NotAfter.Time)
}
func certificateRequeueAfter(status *v1alpha1.RivergateCertificateStatus, renewBefore time.Duration, now time.Time) time.Duration {
	if status == nil || status.NotAfter == nil {
		return 5 * time.Minute
	}
	if renewBefore == 0 {
		renewBefore = 30 * 24 * time.Hour
	}
	delay := status.NotAfter.Sub(now) - renewBefore
	if delay < time.Minute {
		return time.Minute
	}
	if delay > 24*time.Hour {
		return 24 * time.Hour
	}
	return delay
}
func certificateTargetName(resource *v1alpha1.RivergateCertificate) string {
	if resource.Spec.TargetName != "" {
		return resource.Spec.TargetName
	}
	return resource.Name
}
func certificatePurpose(spec *v1alpha1.RivergateCertificateSpec) string {
	if spec.Purpose != "" {
		return spec.Purpose
	}
	return "server_auth"
}
func ownedByCertificate(secret *corev1.Secret, resource *v1alpha1.RivergateCertificate) bool {
	return secret.Annotations[annotationManagedBy] == managedByValue && secret.Annotations[annotationSourceUID] == string(resource.UID)
}
func pemBytes(value string) []byte {
	block, _ := pem.Decode([]byte(value))
	if block == nil || block.Type != "CERTIFICATE" {
		return nil
	}
	return block.Bytes
}
func sameCertificatePublicKey(certKey, privateKey any) bool {
	left, err1 := x509.MarshalPKIXPublicKey(certKey)
	right, err2 := x509.MarshalPKIXPublicKey(privateKey)
	return err1 == nil && err2 == nil && string(left) == string(right)
}
func sameDNSNames(actual, expected []string) bool {
	if len(actual) != len(expected) {
		return false
	}
	left := append([]string(nil), actual...)
	right := append([]string(nil), expected...)
	sort.Strings(left)
	sort.Strings(right)
	for i := range left {
		if !strings.EqualFold(left[i], right[i]) {
			return false
		}
	}
	return true
}
