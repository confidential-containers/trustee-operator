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
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	confidentialcontainersorgv1alpha1 "github.com/confidential-containers/trustee-operator/api/v1alpha1"
)

// finalizeKbsConfig must tolerate the operand Deployment already being gone
// (for example, deleted by owner-reference garbage collection while the
// namespace is terminating). Otherwise the finalizer cannot be removed and the
// KbsConfig, and its namespace, get stuck.
func TestFinalizeKbsConfig_MissingDeploymentIsNotAnError(t *testing.T) {
	scheme := pinnedVersionTestScheme(t)

	kbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kbsconfig-sample",
			Namespace: testVANamespace,
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(kbsConfig).
		Build()

	r := &KbsConfigReconciler{
		Client:    fakeClient,
		Scheme:    scheme,
		Recorder:  &events.FakeRecorder{},
		kbsConfig: kbsConfig,
		log:       logr.Discard(),
		namespace: testVANamespace,
	}

	if err := r.finalizeKbsConfig(context.Background()); err != nil {
		t.Fatalf("expected finalize to succeed when the deployment is missing, got %v", err)
	}
}

func pinnedVersionTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add appsv1 to scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add corev1 to scheme: %v", err)
	}
	if err := confidentialcontainersorgv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add v1alpha1 to scheme: %v", err)
	}

	return scheme
}

func writeVersionMetadata(t *testing.T, base, version, image string) {
	t.Helper()

	writeTestFile(t, filepath.Join(base, version, VersionMetadataFilename),
		`{"version":"`+version+`","trusteeImage":"`+image+`"}`)
}

// An explicit trusteeVersion must take precedence over the operator-wide
// KBS_IMAGE_NAME override, otherwise a new operator release would roll a
// pinned operand to its own default image.
func TestBuildKbsContainer_ExplicitVersionWinsOverEnv(t *testing.T) {
	base := t.TempDir()
	writeVersionMetadata(t, base, "v0.23", "registry.example.com/kbs:v0.23")
	t.Setenv("KBS_IMAGE_NAME", "registry.example.com/kbs:v0.24")

	kbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{
		Spec: confidentialcontainersorgv1alpha1.KbsConfigSpec{
			TrusteeVersion: "v0.23",
		},
	}

	r := &KbsConfigReconciler{
		kbsConfig:       kbsConfig,
		templateManager: NewTemplateManager(base),
		log:             logr.Discard(),
	}

	container := r.buildKbsContainer(nil, nil, nil, confidentialcontainersorgv1alpha1.DeploymentTypeAllInOne)
	if container.Image != "registry.example.com/kbs:v0.23" {
		t.Fatalf("explicit trusteeVersion must win over KBS_IMAGE_NAME, got %q", container.Image)
	}
}

// When no trusteeVersion is selected, the historical env override still
// applies. This preserves the dev/airgap workflow for unversioned KbsConfigs.
func TestBuildKbsContainer_UnversionedHonorsEnv(t *testing.T) {
	base := t.TempDir()
	writeVersionMetadata(t, base, "v0.23", "registry.example.com/kbs:v0.23")
	t.Setenv("KBS_IMAGE_NAME", "registry.example.com/kbs:override")

	kbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{}
	r := &KbsConfigReconciler{
		kbsConfig:       kbsConfig,
		templateManager: NewTemplateManager(base),
		log:             logr.Discard(),
	}

	container := r.buildKbsContainer(nil, nil, nil, confidentialcontainersorgv1alpha1.DeploymentTypeAllInOne)
	if container.Image != "registry.example.com/kbs:override" {
		t.Fatalf("expected KBS_IMAGE_NAME override for unversioned KbsConfig, got %q", container.Image)
	}
}

// Simulate a v0.24 operator that no longer bundles v0.23 templates, with the
// operator-wide KBS_IMAGE_NAME pointing at v0.24. A KbsConfig pinned to v0.23
// must keep its existing operand image instead of rolling to v0.24, while other
// KbsConfig changes still reconcile.
func TestPinnedUnavailableVersion_ImageIsPinnedButReconciles(t *testing.T) {
	t.Setenv("KBS_IMAGE_NAME", "registry.example.com/kbs:v0.24")

	kbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pinned-kbsconfig",
			Namespace: testVANamespace,
		},
		Spec: confidentialcontainersorgv1alpha1.KbsConfigSpec{
			TrusteeVersion: "v0.23",
		},
	}

	existing := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      KbsDeploymentName,
			Namespace: testVANamespace,
			Annotations: map[string]string{
				KbsDeploymentVersionSelectionAnnotation: "true",
			},
		},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "kbs", Image: "registry.example.com/kbs:v0.23"},
					},
				},
			},
		},
	}

	// The "v0.24 operator" image bundles no v0.23 template directory.
	r := &KbsConfigReconciler{
		kbsConfig:       kbsConfig,
		templateManager: NewTemplateManager(t.TempDir()),
		log:             logr.Discard(),
		namespace:       testVANamespace,
	}

	preserve, reason := r.shouldPreserveOperandImage(existing)
	if !preserve {
		t.Fatalf("expected a pinned-but-unavailable operand image to be preserved")
	}
	if reason != preserveReasonVersionUnavailable {
		t.Fatalf("expected reason %q, got %q", preserveReasonVersionUnavailable, reason)
	}

	r.pinnedKbsImage = existingKbsImage(existing)
	container := r.buildKbsContainer(nil, nil, nil, confidentialcontainersorgv1alpha1.DeploymentTypeAllInOne)
	if container.Image != "registry.example.com/kbs:v0.23" {
		t.Fatalf("pinned operand image must be preserved over KBS_IMAGE_NAME, got %q", container.Image)
	}
}

// A newly created KbsConfig pinned to a version that is not bundled with the
// operator must fail instead of silently using KBS_IMAGE_NAME or :latest.
func TestDeployOrUpdateKbsDeployment_RejectsUnavailablePinnedVersionForNewDeployment(t *testing.T) {
	scheme := pinnedVersionTestScheme(t)
	t.Setenv("KBS_IMAGE_NAME", "registry.example.com/kbs:v0.24")

	kbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pinned-kbsconfig",
			Namespace: testVANamespace,
			UID:       "pinned-uid",
		},
		Spec: confidentialcontainersorgv1alpha1.KbsConfigSpec{
			TrusteeVersion: "v0.23",
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(kbsConfig).
		Build()

	r := &KbsConfigReconciler{
		Client:          fakeClient,
		Scheme:          scheme,
		Recorder:        &events.FakeRecorder{},
		kbsConfig:       kbsConfig,
		templateManager: NewTemplateManager(t.TempDir()),
		log:             logr.Discard(),
		namespace:       testVANamespace,
	}

	if _, err := r.deployOrUpdateKbsDeployment(context.Background()); err == nil {
		t.Fatalf("expected an error for an unavailable pinned version")
	}

	got := &appsv1.Deployment{}
	err := r.Get(context.Background(), client.ObjectKey{Namespace: testVANamespace, Name: KbsDeploymentName}, got)
	if err == nil {
		t.Fatalf("expected no deployment to be created for an unavailable pinned version")
	}
}

// On an operator upgrade that drops v0.23 templates, a TrusteeConfig pinned to
// v0.23 must preserve its KbsConfig and report the situation in status instead
// of failing reconciliation or rolling the operand.
func TestReconcile_PinnedVersionRemoved_PreservesKbsConfigAndReports(t *testing.T) {
	scheme := pinnedVersionTestScheme(t)

	trusteeConfig := &confidentialcontainersorgv1alpha1.TrusteeConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "trusteeconfig",
			Namespace: testVANamespace,
			UID:       "test-uid",
		},
		Spec: confidentialcontainersorgv1alpha1.TrusteeConfigSpec{
			Profile:        confidentialcontainersorgv1alpha1.ProfileTypePermissive,
			TrusteeVersion: "v0.23",
		},
	}

	kbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      trusteeConfig.Name + "-kbs-config",
			Namespace: testVANamespace,
			UID:       "kbs-uid",
		},
		Spec: confidentialcontainersorgv1alpha1.KbsConfigSpec{
			TrusteeVersion:   "v0.23",
			KbsConfigMapName: "existing-kbs-config",
			KbsEnvVars:       map[string]string{"RUST_LOG": "debug"},
		},
		Status: confidentialcontainersorgv1alpha1.KbsConfigStatus{IsReady: true},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(trusteeConfig, kbsConfig).
		WithStatusSubresource(trusteeConfig).
		Build()

	r := &TrusteeConfigReconciler{
		Client:          fakeClient,
		Scheme:          scheme,
		templateManager: NewTemplateManager(t.TempDir()), // no v0.23 templates
		log:             logr.Discard(),
		namespace:       testVANamespace,
	}

	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: testVANamespace, Name: trusteeConfig.Name},
	})
	if err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}

	gotKbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{}
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: testVANamespace, Name: kbsConfig.Name}, gotKbsConfig); err != nil {
		t.Fatalf("failed to get KbsConfig: %v", err)
	}
	if !apiequality.Semantic.DeepEqual(gotKbsConfig.Spec, kbsConfig.Spec) {
		t.Fatalf("pinned KbsConfig spec was modified: %#v", gotKbsConfig.Spec)
	}

	gotTrusteeConfig := &confidentialcontainersorgv1alpha1.TrusteeConfig{}
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: testVANamespace, Name: trusteeConfig.Name}, gotTrusteeConfig); err != nil {
		t.Fatalf("failed to get TrusteeConfig: %v", err)
	}
	if gotTrusteeConfig.Status.TrusteeVersion != "v0.23" {
		t.Fatalf("expected the preserved pinned version in status, got %q", gotTrusteeConfig.Status.TrusteeVersion)
	}
	if !strings.Contains(gotTrusteeConfig.Status.StatusDescription, "not available") {
		t.Fatalf("expected status to report the unavailable version, got %q", gotTrusteeConfig.Status.StatusDescription)
	}
	if !gotTrusteeConfig.Status.IsReady {
		t.Fatalf("expected status readiness to follow the preserved KbsConfig")
	}
}

// A new TrusteeConfig that selects a version which is not bundled and has no
// existing operand to preserve must surface the error.
func TestReconcile_UnavailableVersionWithoutExistingOperandReturnsError(t *testing.T) {
	scheme := pinnedVersionTestScheme(t)

	trusteeConfig := &confidentialcontainersorgv1alpha1.TrusteeConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "trusteeconfig",
			Namespace: testVANamespace,
			UID:       "test-uid",
		},
		Spec: confidentialcontainersorgv1alpha1.TrusteeConfigSpec{
			TrusteeVersion: "v0.23",
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(trusteeConfig).
		WithStatusSubresource(trusteeConfig).
		Build()

	r := &TrusteeConfigReconciler{
		Client:          fakeClient,
		Scheme:          scheme,
		templateManager: NewTemplateManager(t.TempDir()),
		log:             logr.Discard(),
		namespace:       testVANamespace,
	}

	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: testVANamespace, Name: trusteeConfig.Name},
	})
	if err == nil {
		t.Fatalf("expected reconcile to fail when the selected version is unavailable and no operand exists")
	}
	if !strings.Contains(err.Error(), "not available") {
		t.Fatalf("unexpected error: %v", err)
	}
}
