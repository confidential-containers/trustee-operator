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

import (
	confidentialcontainersorgv1alpha1 "github.com/confidential-containers/trustee-operator/api/v1alpha1"
)

// generateResourcePolicyRego generates the Rego policy content based on tee type and profile type.
// For IBM SE, the IBM SE-specific template is always used regardless of profile.
// Templates are loaded from the directory for the resolved trustee version.
func generateResourcePolicyRego(tm *TemplateManager, version string, isIBMSE bool, profileType string) (string, error) {
	var templateName string

	// IBM SE requires its own resource policy template regardless of profile.
	if isIBMSE {
		templateName = "resource-policy-ibm.rego"
	} else {
		// Select template file based on profile type
		switch profileType {
		case "Restricted":
			templateName = "resource-policy-restrictive.rego"
		case "Permissive":
			templateName = "resource-policy-permissive.rego"
		default:
			return "", validateProfileType(confidentialcontainersorgv1alpha1.ProfileType(profileType))
		}
	}

	return tm.LoadTemplate(version, templateName)
}

// generateCpuAttestationPolicyRego generates the Rego policy content for CPU attestation policy
// Uses the same policy template for both permissive and restrictive profiles
func generateCpuAttestationPolicyRego(tm *TemplateManager, version string, profileType string) (string, error) {
	// Use the same attestation policy template for all profiles
	return tm.LoadTemplate(version, "ear_default_attestation_policy_cpu.rego")
}

// generateGpuAttestationPolicyRego generates the Rego policy content for GPU attestation policy
// Uses the same policy template for both permissive and restrictive profiles
func generateGpuAttestationPolicyRego(tm *TemplateManager, version string, profileType string) (string, error) {
	// Use the GPU attestation policy template for all profiles
	return tm.LoadTemplate(version, "ear_default_attestation_policy_gpu.rego")
}
