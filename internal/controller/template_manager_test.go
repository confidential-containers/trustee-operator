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
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testTrusteeImageV022 = "registry.example.com/kbs:v0.22"
	testTrusteeImageV023 = "registry.example.com/kbs:v0.23"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("failed to create directory for %s: %v", path, err)
	}

	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("failed to write %s: %v", path, err)
	}
}

// newTestTemplateTree builds a template tree that mirrors the layout packaged
// in the operator image:
//
//	<base>/v0.22/...
//	<base>/v0.23/...
//	<base>/default -> v0.23
func newTestTemplateTree(t *testing.T) string {
	t.Helper()

	basePath := t.TempDir()

	writeTestFile(t, filepath.Join(basePath, "v0.22", VersionMetadataFilename),
		`{"version":"v0.22","trusteeImage":"`+testTrusteeImageV022+`"}`)
	writeTestFile(t, filepath.Join(basePath, "v0.22", "kbs-config-permissive.toml"), "v0.22 permissive config")

	writeTestFile(t, filepath.Join(basePath, "v0.23", VersionMetadataFilename),
		`{"version":"v0.23","trusteeImage":"`+testTrusteeImageV023+`"}`)
	writeTestFile(t, filepath.Join(basePath, "v0.23", "kbs-config-permissive.toml"), "v0.23 permissive config")

	if err := os.Symlink("v0.23", filepath.Join(basePath, DefaultTemplateVersion)); err != nil {
		t.Fatalf("failed to create default symlink: %v", err)
	}

	return basePath
}

func assertErrorContains(t *testing.T, err error, substring string) {
	t.Helper()

	if err == nil {
		t.Fatalf("expected an error containing %q, got nil", substring)
	}

	if !strings.Contains(err.Error(), substring) {
		t.Fatalf("expected an error containing %q, got %q", substring, err.Error())
	}
}

func TestNewTemplateManagerDefaultBasePath(t *testing.T) {
	manager := NewTemplateManager("")

	if manager.basePath != DefaultTemplateBasePath {
		t.Fatalf("expected default base path %q, got %q", DefaultTemplateBasePath, manager.basePath)
	}
}

func TestTemplateManagerLoadTemplate(t *testing.T) {
	manager := NewTemplateManager(newTestTemplateTree(t))

	tests := []struct {
		name         string
		version      string
		templateName string
		expected     string
	}{
		{
			name:         "explicit version",
			version:      "v0.22",
			templateName: "kbs-config-permissive.toml",
			expected:     "v0.22 permissive config",
		},
		{
			name:         "default version by name",
			version:      "default",
			templateName: "kbs-config-permissive.toml",
			expected:     "v0.23 permissive config",
		},
		{
			name:         "empty version falls back to default",
			version:      "",
			templateName: "kbs-config-permissive.toml",
			expected:     "v0.23 permissive config",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content, err := manager.LoadTemplate(tt.version, tt.templateName)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if content != tt.expected {
				t.Fatalf("expected %q, got %q", tt.expected, content)
			}
		})
	}
}

func TestTemplateManagerLoadTemplateErrors(t *testing.T) {
	manager := NewTemplateManager(newTestTemplateTree(t))

	tests := []struct {
		name         string
		version      string
		templateName string
		errorSubstr  string
	}{
		{
			name:         "missing version",
			version:      "v0.99",
			templateName: "kbs-config-permissive.toml",
			errorSubstr:  "not found",
		},
		{
			name:         "invalid version format",
			version:      "latest",
			templateName: "kbs-config-permissive.toml",
			errorSubstr:  "invalid trustee version",
		},
		{
			name:         "version path traversal",
			version:      "../v0.22",
			templateName: "kbs-config-permissive.toml",
			errorSubstr:  "invalid trustee version",
		},
		{
			name:         "missing template",
			version:      "v0.22",
			templateName: "does-not-exist.toml",
			errorSubstr:  "failed to load template",
		},
		{
			name:         "empty template name",
			version:      "v0.22",
			templateName: "",
			errorSubstr:  "invalid template name",
		},
		{
			name:         "template path traversal",
			version:      "v0.22",
			templateName: "../version.json",
			errorSubstr:  "invalid template name",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := manager.LoadTemplate(tt.version, tt.templateName)
			assertErrorContains(t, err, tt.errorSubstr)
		})
	}
}

func TestTemplateManagerGetVersionMetadata(t *testing.T) {
	manager := NewTemplateManager(newTestTemplateTree(t))

	tests := []struct {
		name            string
		version         string
		expectedVersion string
		expectedImage   string
	}{
		{
			name:            "explicit version",
			version:         "v0.22",
			expectedVersion: "v0.22",
			expectedImage:   testTrusteeImageV022,
		},
		{
			name:            "default version by name",
			version:         "default",
			expectedVersion: "v0.23",
			expectedImage:   testTrusteeImageV023,
		},
		{
			name:            "empty version falls back to default",
			version:         "",
			expectedVersion: "v0.23",
			expectedImage:   testTrusteeImageV023,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metadata, err := manager.GetVersionMetadata(tt.version)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if metadata.Version != tt.expectedVersion {
				t.Fatalf("expected version %q, got %q", tt.expectedVersion, metadata.Version)
			}

			if metadata.TrusteeImage != tt.expectedImage {
				t.Fatalf("expected trustee image %q, got %q", tt.expectedImage, metadata.TrusteeImage)
			}
		})
	}
}

func TestTemplateManagerGetVersionMetadataErrors(t *testing.T) {
	basePath := newTestTemplateTree(t)
	writeTestFile(t, filepath.Join(basePath, "v0.21", VersionMetadataFilename),
		`{"version":"v0.20","trusteeImage":"`+testTrusteeImageV022+`"}`)
	writeTestFile(t, filepath.Join(basePath, "v0.20", VersionMetadataFilename), `{not json}`)
	writeTestFile(t, filepath.Join(basePath, "v0.19", VersionMetadataFilename), `{"trusteeImage":"`+testTrusteeImageV022+`"}`)
	writeTestFile(t, filepath.Join(basePath, "v0.18", "unrelated.txt"), "no metadata")
	writeTestFile(t, filepath.Join(basePath, "v0.17", VersionMetadataFilename), `{"version":"v0.17"}`)
	manager := NewTemplateManager(basePath)

	tests := []struct {
		name        string
		version     string
		errorSubstr string
	}{
		{
			name:        "missing version",
			version:     "v0.99",
			errorSubstr: "not found",
		},
		{
			name:        "metadata version mismatch",
			version:     "v0.21",
			errorSubstr: "does not match requested trustee version",
		},
		{
			name:        "malformed metadata",
			version:     "v0.20",
			errorSubstr: "failed to parse metadata",
		},
		{
			name:        "missing version field",
			version:     "v0.19",
			errorSubstr: "does not specify a version",
		},
		{
			name:        "missing trustee image",
			version:     "v0.17",
			errorSubstr: "does not specify a trusteeImage",
		},
		{
			name:        "missing metadata file",
			version:     "v0.18",
			errorSubstr: "failed to read metadata",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := manager.GetVersionMetadata(tt.version)
			assertErrorContains(t, err, tt.errorSubstr)
		})
	}
}

func TestTemplateManagerValidateVersion(t *testing.T) {
	basePath := newTestTemplateTree(t)
	writeTestFile(t, filepath.Join(basePath, "v0.21"), "not a directory")
	manager := NewTemplateManager(basePath)

	tests := []struct {
		name        string
		version     string
		expectError bool
		errorSubstr string
	}{
		{name: "explicit version", version: "v0.22"},
		{name: "default version", version: "default"},
		{name: "empty version", version: ""},
		{name: "missing version", version: "v0.99", expectError: true, errorSubstr: "not found"},
		{name: "invalid version", version: "v0.22.0", expectError: true, errorSubstr: "invalid trustee version"},
		{name: "path traversal", version: "../v0.22", expectError: true, errorSubstr: "invalid trustee version"},
		{name: "version is not a directory", version: "v0.21", expectError: true, errorSubstr: "not a directory"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := manager.ValidateVersion(tt.version)

			if !tt.expectError {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}

			assertErrorContains(t, err, tt.errorSubstr)
		})
	}
}
