package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// RivergateStore contains only public connection metadata. The Rivergate API
// origin is pinned by operator deployment configuration, not user-controlled
// CRD data, to prevent projected JWT exfiltration. It must never
// contain an access token, projected JWT, client secret, or secret value.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=rgstore
type RivergateStore struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              RivergateStoreSpec `json:"spec"`
}

type RivergateStoreSpec struct {
	// ClusterID names the explicitly trusted Kubernetes issuer configuration in Rivergate.
	// +kubebuilder:validation:MaxLength=128
	ClusterID string `json:"clusterID"`
}

// +kubebuilder:object:root=true
type RivergateStoreList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RivergateStore `json:"items"`
}

// RivergateSecret synchronizes one authorized Rivergate secret value into
// one key in a Kubernetes Secret in the same namespace.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=rgsecret
type RivergateSecret struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              RivergateSecretSpec   `json:"spec"`
	Status            RivergateSecretStatus `json:"status,omitempty"`
}

type RivergateSecretSpec struct {
	// StoreRef identifies a RivergateStore in the same namespace.
	StoreRef     string                `json:"storeRef"`
	Organization string                `json:"organization"`
	Project      string                `json:"project"`
	Environment  string                `json:"environment"`
	Secret       string                `json:"secret"`
	Target       RivergateSecretTarget `json:"target"`
	// RefreshInterval defaults to five minutes and is limited to 30 seconds through 24 hours.
	// +kubebuilder:default="5m"
	RefreshInterval metav1.Duration `json:"refreshInterval,omitempty"`
	// DeletionPolicy may be Retain or Delete. Delete applies only to a target carrying this resource's UID marker.
	// +kubebuilder:validation:Enum=Retain;Delete
	// +kubebuilder:default=Retain
	DeletionPolicy string `json:"deletionPolicy,omitempty"`
}

type RivergateSecretTarget struct {
	// Name is the target Kubernetes Secret name in this resource's namespace.
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// Key is the single data key written in the target Secret.
	// +kubebuilder:validation:MaxLength=253
	Key string `json:"key"`
}

type RivergateSecretStatus struct {
	ObservedGeneration int64              `json:"observedGeneration,omitempty"`
	LastSyncTime       *metav1.Time       `json:"lastSyncTime,omitempty"`
	SecretVersion      int                `json:"secretVersion,omitempty"`
	Conditions         []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
type RivergateSecretList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RivergateSecret `json:"items"`
}

func (in *RivergateStore) DeepCopyObject() runtime.Object {
	if in == nil {
		return nil
	}
	out := *in
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	return &out
}

func (in *RivergateStoreList) DeepCopyObject() runtime.Object {
	if in == nil {
		return nil
	}
	out := *in
	in.ListMeta.DeepCopyInto(&out.ListMeta)
	out.Items = make([]RivergateStore, len(in.Items))
	for i := range in.Items {
		out.Items[i] = *in.Items[i].DeepCopyObject().(*RivergateStore)
	}
	return &out
}

func (in *RivergateSecret) DeepCopyObject() runtime.Object {
	if in == nil {
		return nil
	}
	out := *in
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	if in.Status.LastSyncTime != nil {
		out.Status.LastSyncTime = in.Status.LastSyncTime.DeepCopy()
	}
	if in.Status.Conditions != nil {
		out.Status.Conditions = append([]metav1.Condition(nil), in.Status.Conditions...)
	}
	return &out
}

func (in *RivergateSecretList) DeepCopyObject() runtime.Object {
	if in == nil {
		return nil
	}
	out := *in
	in.ListMeta.DeepCopyInto(&out.ListMeta)
	out.Items = make([]RivergateSecret, len(in.Items))
	for i := range in.Items {
		out.Items[i] = *in.Items[i].DeepCopyObject().(*RivergateSecret)
	}
	return &out
}
