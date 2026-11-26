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
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

const (
	// DefaultTemplateBasePath is the directory in the operator image that holds
	// the versioned trustee templates.
	DefaultTemplateBasePath = "/config/templates"

	// DefaultTemplateVersion is the version used when no trustee version is
	// explicitly requested, e.g. for a newly created TrusteeConfig. It resolves
	// to the "default" symlink, which points at the current stable template
	// version.
	DefaultTemplateVersion = "default"

	// VersionMetadataFilename is the name of the metadata file stored in each
	// versioned template directory.
	VersionMetadataFilename = "version.json"
)

// validVersionPattern restricts trustee versions to the layout used for
// template directories (e.g. "v0.23" or "default"). It also prevents path
// traversal through the version component.
const validVersionPattern = `^(v\d+\.\d+|default)$`

var validVersionRegexp = regexp.MustCompile(validVersionPattern)

// VersionMetadata describes a versioned template directory.
type VersionMetadata struct {
	// Version is the template version (e.g. "v0.23").
	Version string `json:"version"`

	// TrusteeImage is the operand image compatible with this template version.
	TrusteeImage string `json:"trusteeImage"`
}

// TemplateManager resolves and loads templates from a versioned template tree.
type TemplateManager struct {
	basePath string
}

// NewTemplateManager creates a TemplateManager rooted at basePath. If basePath
// is empty, DefaultTemplateBasePath is used.
func NewTemplateManager(basePath string) *TemplateManager {
	if basePath == "" {
		basePath = DefaultTemplateBasePath
	}

	return &TemplateManager{basePath: basePath}
}

// LoadTemplate loads templateName for the requested trustee version.
//
// An empty version, or "default", resolves through the "default" symlink to the
// current stable template version. Explicit versions must exist under the
// template base path.
func (tm *TemplateManager) LoadTemplate(version, templateName string) (string, error) {
	if err := validateTemplateName(templateName); err != nil {
		return "", err
	}

	versionDir, err := tm.resolveVersionDir(version)
	if err != nil {
		return "", err
	}

	content, err := os.ReadFile(filepath.Join(versionDir, templateName))
	if err != nil {
		return "", fmt.Errorf("failed to load template %q for trustee version %q: %w", templateName, displayVersion(version), err)
	}

	return string(content), nil
}

// GetVersionMetadata loads and validates the version.json metadata for the
// requested trustee version.
func (tm *TemplateManager) GetVersionMetadata(version string) (*VersionMetadata, error) {
	versionDir, err := tm.resolveVersionDir(version)
	if err != nil {
		return nil, err
	}

	metadataPath := filepath.Join(versionDir, VersionMetadataFilename)
	content, err := os.ReadFile(metadataPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read metadata for trustee version %q: %w", displayVersion(version), err)
	}

	metadata := &VersionMetadata{}
	if err := json.Unmarshal(content, metadata); err != nil {
		return nil, fmt.Errorf("failed to parse metadata for trustee version %q: %w", displayVersion(version), err)
	}

	if metadata.Version == "" {
		return nil, fmt.Errorf("metadata for trustee version %q does not specify a version", displayVersion(version))
	}

	if metadata.TrusteeImage == "" {
		return nil, fmt.Errorf("metadata for trustee version %q does not specify a trusteeImage", displayVersion(version))
	}

	requestedVersion := displayVersion(version)
	if requestedVersion != DefaultTemplateVersion && metadata.Version != requestedVersion {
		return nil, fmt.Errorf("metadata version %q does not match requested trustee version %q", metadata.Version, requestedVersion)
	}

	return metadata, nil
}

// ValidateVersion checks that version is well-formed and that its template
// directory exists.
func (tm *TemplateManager) ValidateVersion(version string) error {
	_, err := tm.resolveVersionDir(version)
	return err
}

// resolveVersionDir validates version and returns the directory that holds its
// templates.
func (tm *TemplateManager) resolveVersionDir(version string) (string, error) {
	resolvedVersion := displayVersion(version)

	if !validVersionRegexp.MatchString(resolvedVersion) {
		return "", fmt.Errorf("invalid trustee version %q: must match %s", resolvedVersion, validVersionPattern)
	}

	versionDir := filepath.Join(tm.basePath, resolvedVersion)
	info, err := os.Stat(versionDir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("trustee version %q not found in template directory %q", resolvedVersion, tm.basePath)
		}

		return "", fmt.Errorf("failed to access trustee version %q: %w", resolvedVersion, err)
	}

	if !info.IsDir() {
		return "", fmt.Errorf("trustee version %q is not a directory", resolvedVersion)
	}

	return versionDir, nil
}

// displayVersion maps an unset version to the default version.
func displayVersion(version string) string {
	if version == "" {
		return DefaultTemplateVersion
	}

	return version
}

// validateTemplateName ensures templateName refers to a file directly inside a
// version directory.
func validateTemplateName(templateName string) error {
	if templateName == "" || templateName == "." || templateName == ".." || filepath.Base(templateName) != templateName {
		return fmt.Errorf("invalid template name %q", templateName)
	}

	return nil
}
