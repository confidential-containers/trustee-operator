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
	"testing"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	confidentialcontainersorgv1alpha1 "github.com/confidential-containers/trustee-operator/api/v1alpha1"
)

// A legacy operand is one whose Deployment predates version selection (it has
// no version-selection marker annotation). detectLegacyOperand must key off that
// marker, not the mere existence of a KbsConfig, otherwise a brand-new
// unversioned TrusteeConfig would be misclassified as legacy on its second
// reconcile (once this controller has created the KbsConfig/Deployment).
func TestDetectLegacyOperand(t *testing.T) {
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

	trusteeConfig := &confidentialcontainersorgv1alpha1.TrusteeConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "trusteeconfig-sample",
			Namespace: testVANamespace,
		},
	}
	kbsConfigName := trusteeConfig.Name + "-kbs-config"

	newKbsConfig := func() *confidentialcontainersorgv1alpha1.KbsConfig {
		return &confidentialcontainersorgv1alpha1.KbsConfig{
			ObjectMeta: metav1.ObjectMeta{Name: kbsConfigName, Namespace: testVANamespace},
		}
	}
	newDeployment := func(annotations map[string]string) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:        KbsDeploymentName,
				Namespace:   testVANamespace,
				Annotations: annotations,
			},
		}
	}

	tests := []struct {
		name    string
		objects []client.Object
		want    bool
	}{
		{
			name:    "fresh install, no KbsConfig",
			objects: nil,
			want:    false,
		},
		{
			name:    "KbsConfig created but operand not deployed yet",
			objects: []client.Object{newKbsConfig()},
			want:    false,
		},
		{
			name: "version-aware operand",
			objects: []client.Object{
				newKbsConfig(),
				newDeployment(map[string]string{KbsDeploymentVersionSelectionAnnotation: "true"}),
			},
			want: false,
		},
		{
			name: "pre-upgrade operand without marker",
			objects: []client.Object{
				newKbsConfig(),
				newDeployment(nil),
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(tt.objects...).
				Build()

			r := &TrusteeConfigReconciler{
				Client:        fakeClient,
				Scheme:        scheme,
				trusteeConfig: trusteeConfig,
				log:           logr.Discard(),
				namespace:     testVANamespace,
			}

			got, err := r.detectLegacyOperand(context.Background())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("detectLegacyOperand() = %v, want %v", got, tt.want)
			}
		})
	}
}

// resolveLegacy must be sticky: once a legacy operand is detected it stamps the
// TrusteeConfig, and a later reconcile keeps returning legacy even if the
// operand Deployment has since gained the version-selection marker (which can
// happen during a reconcile race).
func TestResolveLegacy_IsSticky(t *testing.T) {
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

	trusteeConfig := &confidentialcontainersorgv1alpha1.TrusteeConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "trusteeconfig", Namespace: testVANamespace},
	}
	kbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{
		ObjectMeta: metav1.ObjectMeta{Name: trusteeConfig.Name + "-kbs-config", Namespace: testVANamespace},
	}
	// A pre-upgrade Deployment: no version-selection marker.
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: KbsDeploymentName, Namespace: testVANamespace},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(trusteeConfig, kbsConfig, deployment).
		Build()

	r := &TrusteeConfigReconciler{
		Client:        fakeClient,
		Scheme:        scheme,
		trusteeConfig: trusteeConfig,
		log:           logr.Discard(),
		namespace:     testVANamespace,
	}

	// First pass: detected as legacy and stamped.
	legacy, err := r.resolveLegacy(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !legacy {
		t.Fatalf("expected the pre-upgrade operand to be detected as legacy")
	}
	if r.trusteeConfig.Annotations[LegacyOperandAnnotation] != "true" {
		t.Fatalf("expected the legacy annotation to be stamped on the TrusteeConfig")
	}

	// Simulate a race that added the version-selection marker to the Deployment.
	got := &appsv1.Deployment{}
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: testVANamespace, Name: KbsDeploymentName}, got); err != nil {
		t.Fatalf("failed to get deployment: %v", err)
	}
	got.Annotations = map[string]string{KbsDeploymentVersionSelectionAnnotation: "true"}
	if err := r.Update(context.Background(), got); err != nil {
		t.Fatalf("failed to update deployment: %v", err)
	}

	// Second pass: still legacy because the stamp is authoritative.
	legacy, err = r.resolveLegacy(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !legacy {
		t.Fatalf("expected resolveLegacy to stay legacy after the marker appeared")
	}
}

// A legacy TrusteeConfig must not rewrite its owned KbsConfig (and therefore
// must not trigger an operand rollout). Its status reports readiness but no
// trustee version, because the running version is unknown.
func TestReconcileLegacyTrusteeConfig_PreservesKbsConfig(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add corev1 to scheme: %v", err)
	}
	if err := confidentialcontainersorgv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add v1alpha1 to scheme: %v", err)
	}

	trusteeConfig := &confidentialcontainersorgv1alpha1.TrusteeConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "trusteeconfig",
			Namespace: testVANamespace,
			UID:       "test-uid",
		},
		Spec: confidentialcontainersorgv1alpha1.TrusteeConfigSpec{
			Profile: confidentialcontainersorgv1alpha1.ProfileTypePermissive,
		},
	}

	kbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "trusteeconfig-kbs-config",
			Namespace: testVANamespace,
			UID:       "kbs-uid",
		},
		Spec: confidentialcontainersorgv1alpha1.KbsConfigSpec{
			KbsConfigMapName: "legacy-kbs-config",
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
		Client:        fakeClient,
		Scheme:        scheme,
		trusteeConfig: trusteeConfig,
		log:           logr.Discard(),
		namespace:     testVANamespace,
	}

	if _, err := r.reconcileLegacyTrusteeConfig(context.Background()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	gotKbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{}
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: testVANamespace, Name: kbsConfig.Name}, gotKbsConfig); err != nil {
		t.Fatalf("failed to get KbsConfig: %v", err)
	}
	if !apiequality.Semantic.DeepEqual(gotKbsConfig.Spec, kbsConfig.Spec) {
		t.Fatalf("legacy KbsConfig spec was modified: %#v", gotKbsConfig.Spec)
	}

	gotTrusteeConfig := &confidentialcontainersorgv1alpha1.TrusteeConfig{}
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: testVANamespace, Name: trusteeConfig.Name}, gotTrusteeConfig); err != nil {
		t.Fatalf("failed to get TrusteeConfig: %v", err)
	}
	if gotTrusteeConfig.Status.TrusteeVersion != "" {
		t.Fatalf("expected unknown trustee version, got %q", gotTrusteeConfig.Status.TrusteeVersion)
	}
	if !gotTrusteeConfig.Status.IsReady {
		t.Fatalf("expected legacy TrusteeConfig to report readiness")
	}
}

// A legacy operand (unversioned KbsConfig whose Deployment predates version
// selection) must keep its image across an operator upgrade. Other KbsConfig
// changes still reconcile; only the image is pinned. shouldPreserveOperandImage
// must flag this, and buildKbsContainer must then reuse the existing image even
// when KBS_IMAGE_NAME points elsewhere.
func TestLegacyOperand_ImageIsPinnedButReconciles(t *testing.T) {
	t.Setenv("KBS_IMAGE_NAME", "registry.example.com/kbs:v0.23")

	kbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "legacy-kbsconfig",
			Namespace: testVANamespace,
		},
		// No TrusteeVersion: legacy object.
	}

	// A pre-upgrade Deployment has no version-selection marker annotation.
	existing := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      KbsDeploymentName,
			Namespace: testVANamespace,
		},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "kbs", Image: "registry.example.com/kbs:v0.22"},
					},
				},
			},
		},
	}

	r := &KbsConfigReconciler{
		kbsConfig: kbsConfig,
		log:       logr.Discard(),
		namespace: testVANamespace,
	}

	preserve, reason := r.shouldPreserveOperandImage(existing)
	if !preserve {
		t.Fatalf("expected a legacy operand image to be preserved")
	}
	if reason != preserveReasonLegacy {
		t.Fatalf("expected reason %q, got %q", preserveReasonLegacy, reason)
	}

	// Simulate deployOrUpdateKbsDeployment pinning the existing image.
	r.pinnedKbsImage = existingKbsImage(existing)
	if r.pinnedKbsImage != "registry.example.com/kbs:v0.22" {
		t.Fatalf("expected to pin the existing image, got %q", r.pinnedKbsImage)
	}

	container := r.buildKbsContainer(nil, nil, nil, confidentialcontainersorgv1alpha1.DeploymentTypeAllInOne)
	if container.Image != "registry.example.com/kbs:v0.22" {
		t.Fatalf("legacy operand image must be preserved over KBS_IMAGE_NAME, got %q", container.Image)
	}
}

// A version-aware unversioned operand (Deployment created by this operator, so
// it carries the marker annotation) is not legacy and must not have its image
// pinned.
func TestVersionAwareUnversionedOperand_IsNotPreserved(t *testing.T) {
	kbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "kbsconfig", Namespace: testVANamespace},
	}
	existing := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      KbsDeploymentName,
			Namespace: testVANamespace,
			Annotations: map[string]string{
				KbsDeploymentVersionSelectionAnnotation: "true",
			},
		},
	}

	r := &KbsConfigReconciler{
		kbsConfig: kbsConfig,
		log:       logr.Discard(),
		namespace: testVANamespace,
	}

	if preserve, _ := r.shouldPreserveOperandImage(existing); preserve {
		t.Fatalf("a version-aware unversioned operand must not be preserved")
	}
}
