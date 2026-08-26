package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// CloudflareTunnelSpec defines the desired state of CloudflareTunnel.
type CloudflareTunnelSpec struct {
	// TunnelName is the name of the tunnel on the Cloudflare side.
	// Defaults to metadata.name when empty.
	// +optional
	TunnelName string `json:"tunnelName,omitempty"`

	// Replicas is the number of cloudflared replicas to run in the cluster.
	// +kubebuilder:default=2
	// +kubebuilder:validation:Minimum=1
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// Image is the cloudflared container image to run.
	// +kubebuilder:default="cloudflare/cloudflared:latest"
	// +optional
	Image string `json:"image,omitempty"`

	// DeleteTunnelOnRemove controls whether the Cloudflare tunnel is deleted
	// when this CR is removed. Defaults to true.
	// +kubebuilder:default=true
	// +optional
	DeleteTunnelOnRemove *bool `json:"deleteTunnelOnRemove,omitempty"`

	// CredentialsSecretRef references a Secret (in this CR's namespace) holding
	// CLOUDFLARE_API_TOKEN and CLOUDFLARE_ACCOUNT_ID keys, overriding the
	// operator-wide credentials for all Cloudflare operations of this tunnel
	// (including Ingresses routed through it).
	// +optional
	CredentialsSecretRef *corev1.LocalObjectReference `json:"credentialsSecretRef,omitempty"`

	// NodeSelector for the cloudflared Deployment.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Tolerations for the cloudflared Deployment.
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// Affinity for the cloudflared Deployment.
	// +optional
	Affinity *corev1.Affinity `json:"affinity,omitempty"`
}

// CloudflareTunnelStatus defines the observed state of CloudflareTunnel.
type CloudflareTunnelStatus struct {
	// TunnelID is the Cloudflare-assigned UUID of the tunnel.
	// +optional
	TunnelID string `json:"tunnelID,omitempty"`

	// TunnelName is the resolved Cloudflare-side tunnel name.
	// +optional
	TunnelName string `json:"tunnelName,omitempty"`

	// Connections is the number of active cloudflared connections
	// reported by the Cloudflare API.
	// +optional
	Connections int32 `json:"connections,omitempty"`

	// TokenSecretName is the name of the Secret holding the tunnel run token.
	// +optional
	TokenSecretName string `json:"tokenSecretName,omitempty"`

	// Conditions represent the latest available observations of the tunnel's state.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Tunnel ID",type=string,JSONPath=`.status.tunnelID`
// +kubebuilder:printcolumn:name="Connections",type=integer,JSONPath=`.status.connections`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// CloudflareTunnel is the Schema for the cloudflaretunnels API.
type CloudflareTunnel struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   CloudflareTunnelSpec   `json:"spec,omitempty"`
	Status CloudflareTunnelStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// CloudflareTunnelList contains a list of CloudflareTunnel.
type CloudflareTunnelList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []CloudflareTunnel `json:"items"`
}

func init() {
	SchemeBuilder.Register(&CloudflareTunnel{}, &CloudflareTunnelList{})
}
