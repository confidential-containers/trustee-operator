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

package controllers

const (

	// KbsFinalizerName for KbsConfig
	KbsFinalizerName = "kbsconfig.confidentialcontainers.org/finalizer"

	// KBS Deployment name
	KbsDeploymentName = "trustee-deployment"

	// KbsDeploymentVersionSelectionAnnotation marks a KBS Deployment created by
	// an operator that understands trusteeVersion. Deployments without this
	// annotation were created before version selection existed and must be
	// preserved when the operator is upgraded.
	KbsDeploymentVersionSelectionAnnotation = "trustee.confidentialcontainers.org/version-selection"

	// LegacyOperandAnnotation durably records that a TrusteeConfig is backed by
	// a legacy operand, i.e. one created before version selection existed. It is
	// stamped the first time the operator observes a pre-existing, unversioned
	// operand whose Deployment lacks the version-selection marker. Once set, the
	// operator always treats the operand as legacy (pinning its image) and never
	// re-images it, regardless of later Deployment state. This makes legacy
	// detection sticky and immune to reconcile races that could otherwise add
	// the version-selection marker and flip the operand to version-managed.
	LegacyOperandAnnotation = "trustee.confidentialcontainers.org/legacy"

	// TrusteeNamespaceLabel is the namespace label that opts a namespace into
	// trustee management when the operator runs in multi-namespace watch mode.
	TrusteeNamespaceLabel = "trustee.confidentialcontainers.org/enabled"

	// WatchModeSingleNamespace makes the operator watch only its own namespace
	// (POD_NAMESPACE). This is the default and preserves backward compatibility.
	WatchModeSingleNamespace = "single-namespace"

	// WatchModeMultiNamespace makes the operator watch every namespace labelled
	// with TrusteeNamespaceLabel=true.
	WatchModeMultiNamespace = "multi-namespace"

	// Default KBS image name
	DefaultKbsImageName = "ghcr.io/confidential-containers/key-broker-service:latest"

	// Default AS image name
	DefaultAsImageName = "ghcr.io/confidential-containers/attestation-service:latest"

	// Default RVPS image name
	DefaultRvpsImageName = "ghcr.io/confidential-containers/reference-value-provider-service:latest"

	// KBS service name
	KbsServiceName = "kbs-service"

	// Root path for KBS file system
	rootPath = "/opt"

	confidentialContainers = "confidential-containers"

	confidentialContainersPath = rootPath + "/" + confidentialContainers

	RepositoryPath = confidentialContainersPath + "/storage/repository"

	// Base storage path
	baseStoragePath = confidentialContainersPath + "/storage"

	// Base storage directory volume name
	baseStorageDirVolume = "base-storage-dir"

	// Temporary path for mounting secrets before conversion
	KbsSecretsMountPath = "/tmp/kbs-secrets"

	// KBS storage path
	kbsStoragePath = confidentialContainersPath + "/storage/kbs"

	// Resource policy directory volume name
	resourcePolicyDirVolume = "resource-policy-dir"

	repositoryDir = "repository-dir"

	// Resource policy filename
	resourcePolicyFilename = "resource-policy.rego"

	// Default KBS config path
	kbsDefaultConfigPath = "/etc"

	// Default AS config path
	asDefaultConfigPath = "/etc"

	// Default RVPS config path
	rvpsDefaultConfigPath = "/etc"

	// Default RVPS reference values Path
	rvpsReferenceValuesPath = confidentialContainersPath + "/storage/local_json"

	// IBM SE path
	ibmSePath = "/run/confidential-containers/ibmse/"

	// Attestation policy path
	attestationPolicyPath = confidentialContainersPath + "/storage/attestation_service_policy"

	// default attestation policy filename for cpu
	defaultAttestationCpuPolicy = "default_cpu.rego"

	// default attestation policy filename for gpu
	defaultAttestationGpuPolicy = "default_gpu.rego"

	// default directory for locally cached certificates
	kbsDefaultLocalCacheDir = "/opt/confidential-containers/attestation-service/kds-store/vcek"
)

// standardLabels returns the common app.kubernetes.io labels applied to
// operator-managed resources. When version is non-empty, it is added as the
// app.kubernetes.io/version label to record the trustee template/operand version
// (e.g. "v0.23" or "default").
func standardLabels(instanceName, component, version string) map[string]string {
	labels := map[string]string{
		"app.kubernetes.io/managed-by": "trustee-operator",
		"app.kubernetes.io/part-of":    "trustee",
		"app.kubernetes.io/instance":   instanceName,
		"app.kubernetes.io/component":  component,
	}
	if version != "" {
		labels["app.kubernetes.io/version"] = version
	}
	return labels
}

func hasStandardLabels(existing map[string]string, expected map[string]string) bool {
	for k, v := range expected {
		if existing[k] != v {
			return false
		}
	}
	return true
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// Add remove method to remove element from slice
func remove(slice []string, s string) []string {
	var result []string
	for _, v := range slice {
		if v != s {
			result = append(result, v)
		}
	}
	return result
}
