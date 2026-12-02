/*
Copyright Confidential Containers Contributors.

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

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// Deployment Type string determines the way to deploy the KBS
// +enum
type DeploymentType string

const (
	// DeploymentTypeAllInOne: all the KBS components will be deployed in the same container
	DeploymentTypeAllInOne DeploymentType = "AllInOneDeployment"

	// DeploymentTypeMicroservices: all the KBS components will be deployed in separate containers
	DeploymentTypeMicroservices DeploymentType = "MicroservicesDeployment"
)

// IbmSEConfigSpec defines the desired state for IBMSE configuration
type IbmSEConfigSpec struct {
	// certStorePvc is the name of the PeristentVolumeClaim where certificates/keys are mounted
	// +optional
	CertStorePvc string `json:"certStorePvc,omitempty"`
}

// KbsLocalCertCacheEntry defines a single certificate cache entry with secret and mount path
type KbsLocalCertCacheEntry struct {
	// SecretName is the name of the secret that maps to a local directory containing the certificates
	SecretName string `json:"secretName"`
	// MountPath is the destination path in the trustee file system
	// The default path is "/opt/confidential-containers/attestation-service/kds-store/vcek" if not specified by the user
	// +optional
	MountPath string `json:"mountPath"`
}

// KbsLocalCertCacheSpec defines the configuration for mounting local certificates into trustee file system
type KbsLocalCertCacheSpec struct {
	// Secrets is a list of certificate cache entries, each containing a secret name and mount path
	// +optional
	Secrets []KbsLocalCertCacheEntry `json:"secrets,omitempty"`
}

// KbsDeploymentSpec defines the configuration for trustee deployment
type KbsDeploymentSpec struct {
	// Number of desired trustee pods. This is a pointer to distinguish between explicit
	// zero and not specified. Defaults to 1.
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`
}

// TlsConfig defines TLS protocol and cipher configuration for Trustee HTTPS server.
//
// The TLS profile determines which protocol versions and cipher suites are enabled:
//   - old: TLS 1.0+ (legacy compatibility)
//   - intermediate: TLS 1.2+ (default, balanced security)
//   - modern: TLS 1.3 only (PQC-ready)
//   - custom: user-defined configuration
//
// When using the custom profile, all fields (minVersion, maxVersion, ciphers, groups)
// are optional. If not specified, the underlying KBS will use its default values.
//
// Example - Modern profile for PQC:
//
//	tlsConfig:
//	  profile: modern
//
// Example - Custom profile with explicit settings:
//
//	tlsConfig:
//	  profile: custom
//	  minVersion: "1.2"
//	  ciphers:
//	    - TLS_AES_128_GCM_SHA256
//	  groups:
//	    - x25519
//
// +kubebuilder:validation:XValidation:rule="!has(self.minVersion) || !has(self.maxVersion) || self.minVersion <= self.maxVersion",message="minVersion must not be greater than maxVersion"
// +kubebuilder:validation:XValidation:rule="self.profile == 'custom' || (!has(self.minVersion) && !has(self.maxVersion) && !has(self.ciphers) && !has(self.groups))",message="minVersion, maxVersion, ciphers and groups may only be set when profile is custom"
type TlsConfig struct {
	// Profile defines the TLS security profile.
	// Valid values: "old", "intermediate" (default), "modern", "custom"
	// - old: TLS 1.0+ (legacy compatibility)
	// - intermediate: TLS 1.2+ (balanced security, default)
	// - modern: TLS 1.3 only (PQC-ready)
	// - custom: user-defined versions and ciphers
	// +kubebuilder:validation:Enum=old;intermediate;modern;custom
	// +kubebuilder:default=intermediate
	// +optional
	Profile string `json:"profile,omitempty"`

	// MinVersion specifies minimum TLS version (only for custom profile)
	// Valid values: "1.0", "1.1", "1.2", "1.3"
	// +kubebuilder:validation:Pattern=`^1\.[0-3]$`
	// +optional
	MinVersion string `json:"minVersion,omitempty"`

	// MaxVersion specifies maximum TLS version (only for custom profile)
	// Valid values: "1.0", "1.1", "1.2", "1.3"
	// +kubebuilder:validation:Pattern=`^1\.[0-3]$`
	// +optional
	MaxVersion string `json:"maxVersion,omitempty"`

	// Ciphers is a list of cipher suites (only for custom profile)
	// Supports both IANA and OpenSSL formats
	// Example: ["TLS_AES_128_GCM_SHA256", "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256"]
	// +optional
	Ciphers []string `json:"ciphers,omitempty"`

	// Groups specifies TLS key exchange groups (only for custom profile)
	// Example: ["x25519", "secp256r1"]
	// +optional
	Groups []string `json:"groups,omitempty"`
}

// KbsConfigSpec defines the desired state of KbsConfig
type KbsConfigSpec struct {
	// INSERT ADDITIONAL SPEC FIELDS - desired state of cluster
	// Important: Run "make" to regenerate code after modifying this file

	// KbsConfigMapName is the name of the configmap that contains the KBS configuration
	KbsConfigMapName string `json:"kbsConfigMapName,omitempty"`

	// KbsAsConfigMapName is the name of the configmap that contains the KBS AS configuration
	// Required only when MicroservicesDeployment is set
	// +optional
	KbsAsConfigMapName string `json:"kbsAsConfigMapName,omitempty"`

	// KbsRvpsConfigMapName is the name of the configmap that contains the KBS RVPS configuration
	// Required only when MicroservicesDeployment is set
	// +optional
	KbsRvpsConfigMapName string `json:"kbsRvpsConfigMapName,omitempty"`

	// kbsRvpsRefValuesConfigMapName is the name of the configmap that contains the RVPS reference values
	KbsRvpsRefValuesConfigMapName string `json:"kbsRvpsRefValuesConfigMapName,omitempty"`

	// KbsAuthSecretName is the name of the secret that contains the KBS auth secret
	KbsAuthSecretName string `json:"kbsAuthSecretName,omitempty"`

	// KbsServiceType is the type of service to create for KBS
	// Default value is ClusterIP
	// +optional
	KbsServiceType corev1.ServiceType `json:"kbsServiceType,omitempty"`

	// KbsDeploymentType is the type of KBS deployment
	// It can assume one of the following values:
	//    AllInOneDeployment: all the KBS components will be deployed in the same container
	//    MicroservicesDeployment: all the KBS components will be deployed in separate containers
	// +kubebuilder:validation:Enum=AllInOneDeployment;MicroservicesDeployment
	// Default value is AllInOneDeployment
	// +optional
	KbsDeploymentType DeploymentType `json:"kbsDeploymentType,omitempty"`

	// KbsHttpsKeySecretName is the name of the secret that contains the KBS https private key
	KbsHttpsKeySecretName string `json:"kbsHttpsKeySecretName,omitempty"`

	// KbsHttpsCertSecretName is the name of the secret that contains the KBS https certificate
	KbsHttpsCertSecretName string `json:"kbsHttpsCertSecretName,omitempty"`

	// KbsAttestationKeySecretName is the name of the secret that contains the attestation token private key
	// +optional
	KbsAttestationKeySecretName string `json:"kbsAttestationKeySecretName,omitempty"`

	// KbsAttestationCertSecretName is the name of the secret that contains the attestation token certificate
	// +optional
	KbsAttestationCertSecretName string `json:"kbsAttestationCertSecretName,omitempty"`

	// KbsSecretResources is an array of secret names that contain the keys required by clients
	// +optional
	KbsSecretResources []string `json:"kbsSecretResources,omitempty"`

	// KbsAttestationPolicyConfigMapName is the name of the configmap that contains the Attestation Policy
	// +optional
	KbsAttestationPolicyConfigMapName string `json:"kbsAttestationPolicyConfigMapName,omitempty"`

	// KbsGpuAttestationPolicyConfigMapName is the name of the configmap that contains the GPU Attestation Policy
	// +optional
	KbsGpuAttestationPolicyConfigMapName string `json:"kbsGpuAttestationPolicyConfigMapName,omitempty"`

	// KbsResourcePolicyConfigMapName is the name of the configmap that contains the Resource Policy
	// +optional
	KbsResourcePolicyConfigMapName string `json:"kbsResourcePolicyConfigMapName,omitempty"`

	// IbmSEConfigSpec is the struct that hosts the IBMSE specific configuration
	// +optional
	IbmSEConfigSpec IbmSEConfigSpec `json:"ibmSEConfigSpec,omitempty"`

	// KbsEnvVars injects environment variables in the trustee pods
	// For example, RUST_LOG=debug enables logging with DEBUG severity
	// +optional
	KbsEnvVars map[string]string `json:"KbsEnvVars,omitempty"`

	// KbsLocalCertCacheSpec is the struct for mounting local certificates into trustee file system
	KbsLocalCertCacheSpec KbsLocalCertCacheSpec `json:"kbsLocalCertCacheSpec,omitempty"`

	// KbsDeploymentSpec is the struct for trustee deployment options
	KbsDeploymentSpec KbsDeploymentSpec `json:"KbsDeploymentSpec,omitempty"`

	// TrusteeVersion selects the operand (trustee/KBS) image to deploy.
	// The image is resolved from the matching version.json bundled with the
	// operator. When created from a TrusteeConfig, this is set to the resolved
	// version. When creating a KbsConfig directly, it may be set to pin a
	// specific operand version. If left empty on an existing KbsConfig, the
	// operator pins the already-running operand image (legacy behavior) while
	// still reconciling other changes; a newly created KbsConfig without a
	// version uses "default".
	// Set "default" to explicitly select the current stable version.
	// An explicit trusteeVersion is authoritative and takes precedence over the
	// KBS_IMAGE_NAME environment variable. If that version is not bundled with
	// the operator, the existing operand image is pinned instead of rolled.
	// Examples: "v0.23", "default"
	// +optional
	// +kubebuilder:validation:Pattern=`^(v\d+\.\d+|default)$`
	TrusteeVersion string `json:"trusteeVersion,omitempty"`
}

// KbsConfigStatus defines the observed state of KbsConfig
type KbsConfigStatus struct {
	// INSERT ADDITIONAL STATUS FIELD - define observed state of cluster
	// Important: Run "make" to regenerate code after modifying this file

	// IsReady is true when the KBS configuration is ready
	IsReady bool `json:"isReady"`
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status

// KbsConfig is the Schema for the kbsconfigs API
type KbsConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   KbsConfigSpec   `json:"spec,omitempty"`
	Status KbsConfigStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// KbsConfigList contains a list of KbsConfig
type KbsConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []KbsConfig `json:"items"`
}

// HttpsSpec defines the desired state for HTTPS configuration
type HttpsSpec struct {
	// TlsSecretName is the name of the Kubernetes TLS secret (type: kubernetes.io/tls)
	// that contains the TLS certificate and private key
	TlsSecretName string `json:"tlsSecretName,omitempty"`
}

// AttestationTokenVerificationSpec token validation using trusted certificate authorities
type AttestationTokenVerificationSpec struct {
	// TlsSecretName is the name of the Kubernetes TLS secret (type: kubernetes.io/tls)
	// that contains the TLS certificate for attestation token verification
	TlsSecretName string `json:"tlsSecretName,omitempty"`
}

// Profile Type string determines the trustee profile
// +enum
// +kubebuilder:validation:Enum=Permissive;Restricted
type ProfileType string

const (
	// ProfileTypePermissive: permissive mode is enabled
	// - resource-policy is permissive
	// - debug log enabled by default
	ProfileTypePermissive ProfileType = "Permissive"

	// ProfileTypeRestricted: restricted mode is enabled
	// - resource-policy is restricted
	// - https configuration is enforced
	// - insecure_api enforced to false
	// - insecure_header_jwk enforced to false
	ProfileTypeRestrictive ProfileType = "Restricted"
)

// IbmSETeeConfig holds IBM Secure Execution specific configuration.
// Its presence in the spec enables IBM SE mode.
type IbmSETeeConfig struct {
	// PVName is the name of the pre-existing PersistentVolume that holds the IBM SE
	// certificates and keys (mounted at /opt/confidential-containers/ibmse on worker nodes).
	// The PV must be created by the cluster administrator before the TrusteeConfig is applied.
	// The operator creates a PVC that binds to this PV and wires it into the KbsConfig.
	PVName string `json:"pvName"`
}

// TrusteeConfigSpec defines the desired state of TrusteeConfig
type TrusteeConfigSpec struct {
	// HttpsSpec is the struct that hosts the HTTPS configuration
	// +optional
	HttpsSpec HttpsSpec `json:"httpsSpec,omitempty"`

	// AttestationTokenVerificationSpec token validation using trusted certificate authorities
	// +optional
	AttestationTokenVerificationSpec AttestationTokenVerificationSpec `json:"attestationTokenVerificationSpec,omitempty"`

	// ProfileType determines how to configure trustee, e.g. in permissive/restricted mode etc.
	// It is required and must be exactly "Permissive" or "Restricted"; any other value,
	// including an omitted field, is rejected by the CRD validation and by the reconciler.
	// Changing profileType on an existing TrusteeConfig is not applied in place:
	// delete and recreate the TrusteeConfig to switch profiles.
	Profile ProfileType `json:"profileType"`

	// IbmSE enables IBM Secure Execution mode when set.
	// The operator will create a PVC bound to the named PV and wire it into the KbsConfig.
	// CPU/GPU attestation policy ConfigMaps are skipped when this field is set.
	// +optional
	IbmSE *IbmSETeeConfig `json:"ibmSE,omitempty"`

	// KbsServiceType is the type of service to create for KBS
	// Default value is ClusterIP
	// +optional
	KbsServiceType corev1.ServiceType `json:"kbsServiceType,omitempty"`

	// TlsConfig defines TLS protocol and cipher configuration for KBS HTTPS server
	// If not specified, defaults to "intermediate" profile (TLS 1.2+)
	// +optional
	TlsConfig *TlsConfig `json:"tlsConfig,omitempty"`

	// TrusteeVersion specifies which trustee version to use for this deployment.
	// Templates bundle configuration files and compatible operand images.
	// If not specified on an existing TrusteeConfig, the operator pins the
	// existing operand image and does not report a version (legacy behavior,
	// e.g. after an operator upgrade); other changes still reconcile. Set
	// "default" to explicitly use the current stable version. A newly created
	// TrusteeConfig without a version uses "default".
	// An explicit version is authoritative: its image is preserved across
	// operator upgrades even if a newer operator no longer bundles its
	// templates. In that case the existing operand image is pinned and the
	// situation is reported in status instead of rolling to the new default.
	// Examples: "v0.23", "default"
	// +optional
	// +kubebuilder:validation:Pattern=`^(v\d+\.\d+|default)$`
	TrusteeVersion string `json:"trusteeVersion,omitempty"`
}

// TrusteeConfigStatus defines the observed state of TrusteeConfig
type TrusteeConfigStatus struct {
	// IsReady is true when the TrusteeConfig configuration is ready
	IsReady bool `json:"isReady,omitempty"`

	// KbsConfigRef is a reference to the associated KbsConfig object
	// +optional
	KbsConfigRef *corev1.ObjectReference `json:"kbsConfigRef,omitempty"`

	// StatusDescription provides a human-readable description of the current status
	// +optional
	StatusDescription string `json:"statusDescription,omitempty"`

	// AppliedProfile is the profile that was used to generate the currently
	// deployed KbsConfig. In-place profileType transitions are not applied to an
	// existing deployment: delete and recreate the TrusteeConfig to switch
	// profiles. A mismatch between appliedProfile and spec.profileType is
	// surfaced in statusDescription.
	// +optional
	AppliedProfile ProfileType `json:"appliedProfile,omitempty"`

	// TrusteeVersion indicates the trustee version currently deployed by this
	// operator. It is empty when the version is unknown, e.g. for a legacy
	// TrusteeConfig created before version selection was introduced, or when a
	// legacy operand is preserved after an operator upgrade.
	// +optional
	TrusteeVersion string `json:"trusteeVersion,omitempty"`
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status

// TrusteeConfig is the Schema for the trusteeconfigs API
type TrusteeConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   TrusteeConfigSpec   `json:"spec,omitempty"`
	Status TrusteeConfigStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// TrusteeConfigList contains a list of TrusteeConfig
type TrusteeConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []TrusteeConfig `json:"items"`
}

func init() {
	SchemeBuilder.Register(&KbsConfig{}, &KbsConfigList{}, &TrusteeConfig{}, &TrusteeConfigList{})
}
