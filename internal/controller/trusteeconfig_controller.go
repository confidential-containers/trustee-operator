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
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"text/template"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	confidentialcontainersorgv1alpha1 "github.com/confidential-containers/trustee-operator/api/v1alpha1"
)

// TrusteeConfigReconciler reconciles a TrusteeConfig object
type TrusteeConfigReconciler struct {
	client.Client
	Scheme          *runtime.Scheme
	trusteeConfig   *confidentialcontainersorgv1alpha1.TrusteeConfig
	templateManager *TemplateManager
	// trusteeVersion is the resolved template version for the TrusteeConfig
	// currently being reconciled (e.g. "v0.23"). It is empty for a legacy
	// TrusteeConfig whose version is unknown; see Reconcile.
	trusteeVersion string
	log            logr.Logger
	namespace      string
	// WatchMode selects how many namespaces the operator reconciles:
	// WatchModeSingleNamespace (default) or WatchModeMultiNamespace.
	WatchMode string
	// WatchNamespace is the single namespace to watch when WatchMode is
	// WatchModeSingleNamespace. It is ignored in multi-namespace mode.
	WatchNamespace string
}

//+kubebuilder:rbac:groups=confidentialcontainers.org,resources=trusteeconfigs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=confidentialcontainers.org,resources=trusteeconfigs/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=confidentialcontainers.org,resources=trusteeconfigs/finalizers,verbs=update
//+kubebuilder:rbac:groups=confidentialcontainers.org,resources=kbsconfigs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=confidentialcontainers.org,resources=kbsconfigs/status,verbs=get;update;patch
//+kubebuilder:rbac:groups="",resources=persistentvolumes,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;update;delete
//+kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *TrusteeConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	r.log = log.FromContext(ctx)
	r.log.Info("Reconciling TrusteeConfig", "TrusteeConfig.Namespace", req.Namespace, "TrusteeConfig.Name", req.Name)

	// Fetch the TrusteeConfig instance
	r.trusteeConfig = &confidentialcontainersorgv1alpha1.TrusteeConfig{}
	err := r.Get(ctx, req.NamespacedName, r.trusteeConfig)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			r.log.Info("TrusteeConfig resource not found. Ignoring since object must be deleted.")
			return ctrl.Result{}, nil
		}
		// Error reading the object - requeue the request.
		r.log.Error(err, "Failed to get TrusteeConfig")
		return ctrl.Result{}, err
	}

	// Set the namespace
	r.namespace = req.Namespace

	// Check if the TrusteeConfig is being deleted
	if r.trusteeConfig.DeletionTimestamp != nil {
		r.log.Info("TrusteeConfig is being deleted")
		return ctrl.Result{}, nil
	}

	// Resolve the trustee version from the spec.
	//
	// An empty version on a TrusteeConfig whose operand predates version
	// selection means the object was created by an older operator. Its operand
	// image must be preserved: an operator upgrade must not implicitly roll the
	// operand or claim to know its version. Use the legacy reconciliation path
	// in that case.
	//
	// Legacy status is sticky: the first time we observe a pre-existing,
	// unversioned operand whose Deployment lacks the version-selection marker,
	// we durably stamp the TrusteeConfig with LegacyOperandAnnotation. All later
	// reconciles trust that annotation. This makes the decision immune to
	// reconcile races that could otherwise add the marker to the Deployment and
	// permanently flip the operand to version-managed.
	requestedVersion := r.trusteeConfig.Spec.TrusteeVersion
	if requestedVersion == "" {
		legacy, err := r.resolveLegacy(ctx)
		if err != nil {
			r.log.Error(err, "Failed to determine whether the operand is legacy")
			return ctrl.Result{}, err
		}
		if legacy {
			return r.reconcileLegacyTrusteeConfig(ctx)
		}

		requestedVersion = DefaultTemplateVersion
		r.log.Info("No trusteeVersion specified; using default",
			"default", DefaultTemplateVersion)
	}

	trusteeMetadata, err := r.resolveTrusteeVersion(requestedVersion)
	if err != nil {
		// An explicitly pinned version may have been removed from a newer
		// operator release. In that case preserve the existing operand and
		// configuration and report it, rather than failing reconciliation and
		// leaving the status stale. Only surface the error when there is no
		// existing operand to preserve.
		if handled, reconcileErr := r.reconcileUnavailableTrusteeVersion(ctx, requestedVersion, err); handled {
			return ctrl.Result{}, reconcileErr
		}
		r.log.Error(err, "Failed to resolve trustee version")
		return ctrl.Result{}, err
	}
	r.trusteeVersion = trusteeMetadata.Version
	r.log.Info("Resolved trustee version", "requested", requestedVersion, "resolved", r.trusteeVersion)

	// Build the KbsConfigSpec based on TrusteeConfig
	kbsConfigSpec, err := r.buildKbsConfigSpec(ctx)
	if err != nil {
		r.log.Error(err, "Failed to build KbsConfig spec")
		return ctrl.Result{}, err
	}

	// Create or update the KbsConfig
	kbsConfig := r.createOrUpdateKbsConfig(ctx, kbsConfigSpec)
	if kbsConfig == nil {
		r.log.Info("Failed to create or update KbsConfig")
		return ctrl.Result{}, fmt.Errorf("failed to create or update KbsConfig")
	}

	// Set the KbsConfig reference
	r.trusteeConfig.Status.KbsConfigRef = &corev1.ObjectReference{
		APIVersion: "confidentialcontainers.org/v1alpha1",
		Kind:       "KbsConfig",
		Name:       kbsConfig.Name,
		Namespace:  kbsConfig.Namespace,
	}

	// Record the resolved trustee version actually deployed (not the raw user
	// input, which may be empty or "default").
	r.trusteeConfig.Status.TrusteeVersion = r.trusteeVersion
	// TrusteeConfig is only considered ready when the underlying KbsConfig
	// deployment is also ready. The Watches(&KbsConfig{}) in SetupWithManager
	// will re-trigger this reconcile when KbsConfig.Status.IsReady transitions
	// to true, so there is no need to poll with RequeueAfter.
	r.log.V(1).Info("KbsConfig status check", "KbsConfig.IsReady", kbsConfig.Status.IsReady, "KbsConfig.Name", kbsConfig.Name)
	r.trusteeConfig.Status.IsReady = kbsConfig.Status.IsReady
	if kbsConfig.Status.IsReady {
		r.trusteeConfig.Status.StatusDescription = "TrusteeConfig is ready and KbsConfig is deployed successfully"
	} else {
		r.trusteeConfig.Status.StatusDescription = "TrusteeConfig reconciled but KbsConfig deployment is in progress"
		r.log.Info("KbsConfig not ready yet, waiting for KbsConfig status update")
	}

	// Surface in-place profileType transitions. Generated KbsConfig and
	// resource-policy ConfigMaps are deliberately preserved during
	// reconciliation, so changing profileType on an existing TrusteeConfig does
	// not change the deployed profile. Record the applied profile only while it
	// matches the spec, so that a transition keeps the warning in the status
	// until the TrusteeConfig is deleted and recreated.
	if r.trusteeConfig.Status.AppliedProfile != "" &&
		r.trusteeConfig.Status.AppliedProfile != r.trusteeConfig.Spec.Profile {
		r.trusteeConfig.Status.StatusDescription = profileTransitionDescription(
			r.trusteeConfig.Status.AppliedProfile, r.trusteeConfig.Spec.Profile)
		r.log.Info("Profile change detected; in-place transitions are not applied",
			"appliedProfile", r.trusteeConfig.Status.AppliedProfile,
			"desiredProfile", r.trusteeConfig.Spec.Profile)
	} else {
		r.trusteeConfig.Status.AppliedProfile = r.trusteeConfig.Spec.Profile
	}

	err = r.Status().Update(ctx, r.trusteeConfig)
	if err != nil {
		r.log.Error(err, "Failed to update TrusteeConfig status")
		return ctrl.Result{}, err
	}

	r.log.Info("Successfully reconciled TrusteeConfig")
	return ctrl.Result{}, nil
}

// resolveLegacy reports whether this (unversioned) TrusteeConfig is backed by a
// legacy operand, using a sticky annotation so the decision is stable across
// reconciles and races.
//
//   - If LegacyOperandAnnotation is already set on the TrusteeConfig, trust it.
//   - Otherwise detect legacy from current cluster state (detectLegacyOperand).
//     If legacy, durably stamp the annotation so it can never flip back.
func (r *TrusteeConfigReconciler) resolveLegacy(ctx context.Context) (bool, error) {
	if value, ok := r.trusteeConfig.Annotations[LegacyOperandAnnotation]; ok {
		return value == "true", nil
	}

	legacy, err := r.detectLegacyOperand(ctx)
	if err != nil {
		return false, err
	}

	if legacy {
		if err := r.stampLegacyAnnotation(ctx); err != nil {
			return false, err
		}
	}

	return legacy, nil
}

// detectLegacyOperand reports whether a pre-existing operand predates version
// selection, based on current cluster state.
//
//   - No operand Deployment yet (fresh install): not legacy.
//   - Deployment carries the marker annotation (created by a version-aware
//     operator): not legacy; keep managing it.
//   - Deployment lacks the marker (created by an older operator): legacy.
func (r *TrusteeConfigReconciler) detectLegacyOperand(ctx context.Context) (bool, error) {
	// Without an owned KbsConfig there is nothing deployed yet.
	kbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{}
	err := r.Get(ctx, client.ObjectKey{
		Namespace: r.namespace,
		Name:      r.getKbsConfigName(),
	}, kbsConfig)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}

	deployment := &appsv1.Deployment{}
	err = r.Get(ctx, client.ObjectKey{
		Namespace: r.namespace,
		Name:      KbsDeploymentName,
	}, deployment)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			// A KbsConfig exists but its operand has not been created yet. This
			// happens in the window between this controller creating the
			// KbsConfig and the KbsConfig controller creating the Deployment.
			// A version-aware KbsConfig (one with an explicit trusteeVersion) is
			// never legacy. An unversioned one at this stage is a config this
			// operator just created, so treat it as non-legacy too.
			return false, nil
		}
		return false, err
	}

	_, versionAware := deployment.Annotations[KbsDeploymentVersionSelectionAnnotation]
	return !versionAware, nil
}

// stampLegacyAnnotation durably records that this TrusteeConfig is legacy.
func (r *TrusteeConfigReconciler) stampLegacyAnnotation(ctx context.Context) error {
	if r.trusteeConfig.Annotations[LegacyOperandAnnotation] == "true" {
		return nil
	}
	if r.trusteeConfig.Annotations == nil {
		r.trusteeConfig.Annotations = make(map[string]string)
	}
	r.trusteeConfig.Annotations[LegacyOperandAnnotation] = "true"
	r.log.Info("Marking TrusteeConfig as legacy to preserve the existing operand image across reconciles and upgrades",
		"TrusteeConfig.Namespace", r.namespace, "TrusteeConfig.Name", r.trusteeConfig.Name)
	return r.Update(ctx, r.trusteeConfig)
}

// reconcileLegacyTrusteeConfig handles a TrusteeConfig that was created before
// the trusteeVersion field existed. The KbsConfig, operand image, and generated
// configuration are left untouched so that upgrading the operator does not
// implicitly upgrade the operand. The status deliberately does not report a
// trustee version because it cannot be inferred from the cluster state.
func (r *TrusteeConfigReconciler) reconcileLegacyTrusteeConfig(ctx context.Context) (ctrl.Result, error) {
	kbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{}
	err := r.Get(ctx, client.ObjectKey{
		Namespace: r.namespace,
		Name:      r.getKbsConfigName(),
	}, kbsConfig)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			// Raced with deletion: reconcile again as a new TrusteeConfig.
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		r.log.Error(err, "Failed to get KbsConfig for legacy TrusteeConfig")
		return ctrl.Result{}, err
	}

	// No version means "unknown": the object predates version selection.
	r.trusteeVersion = ""

	r.log.Info("TrusteeConfig has no trusteeVersion and an existing KbsConfig; preserving existing operand and configuration",
		"KbsConfig.Namespace", kbsConfig.Namespace, "KbsConfig.Name", kbsConfig.Name)

	previousStatus := r.trusteeConfig.Status.DeepCopy()
	r.trusteeConfig.Status.KbsConfigRef = &corev1.ObjectReference{
		APIVersion: "confidentialcontainers.org/v1alpha1",
		Kind:       "KbsConfig",
		Name:       kbsConfig.Name,
		Namespace:  kbsConfig.Namespace,
	}
	r.trusteeConfig.Status.TrusteeVersion = ""
	r.trusteeConfig.Status.IsReady = kbsConfig.Status.IsReady
	if kbsConfig.Status.IsReady {
		r.trusteeConfig.Status.StatusDescription = "Legacy configuration preserved; set spec.trusteeVersion to manage the operand"
	} else {
		r.trusteeConfig.Status.StatusDescription = "Legacy configuration preserved; KbsConfig deployment is in progress"
	}

	if apiequality.Semantic.DeepEqual(*previousStatus, r.trusteeConfig.Status) {
		return ctrl.Result{}, nil
	}

	if err := r.Status().Update(ctx, r.trusteeConfig); err != nil {
		r.log.Error(err, "Failed to update legacy TrusteeConfig status")
		return ctrl.Result{}, err
	}

	r.log.Info("Successfully reconciled legacy TrusteeConfig")
	return ctrl.Result{}, nil
}

// reconcileUnavailableTrusteeVersion handles a TrusteeConfig that selects a
// trustee version whose templates/version.json are not bundled with this
// operator release (for example, a v0.23 operand pinned before upgrading to a
// v0.24 operator that no longer ships v0.23 templates). When an operand already
// exists, its KbsConfig, generated configuration, and Deployment are left
// untouched and the situation is reported in the status. The bool reports
// whether the situation was handled; false means there is no existing operand
// and the caller should surface the resolution error.
func (r *TrusteeConfigReconciler) reconcileUnavailableTrusteeVersion(ctx context.Context, requestedVersion string, resolveErr error) (bool, error) {
	kbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{}
	err := r.Get(ctx, client.ObjectKey{
		Namespace: r.namespace,
		Name:      r.getKbsConfigName(),
	}, kbsConfig)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return false, nil
		}
		return true, err
	}

	// Report the version that the frozen KbsConfig still selects, which is what
	// the operand Deployment is expected to be running. If the KbsConfig was
	// legacy/unversioned, the deployed version remains unknown.
	r.trusteeVersion = kbsConfig.Spec.TrusteeVersion

	r.log.Info("Requested trustee version is not bundled with this operator release; preserving existing operand and configuration",
		"requested", requestedVersion, "preserved", kbsConfig.Spec.TrusteeVersion, "err", resolveErr)

	previousStatus := r.trusteeConfig.Status.DeepCopy()
	r.trusteeConfig.Status.KbsConfigRef = &corev1.ObjectReference{
		APIVersion: "confidentialcontainers.org/v1alpha1",
		Kind:       "KbsConfig",
		Name:       kbsConfig.Name,
		Namespace:  kbsConfig.Namespace,
	}
	r.trusteeConfig.Status.TrusteeVersion = kbsConfig.Spec.TrusteeVersion
	r.trusteeConfig.Status.IsReady = kbsConfig.Status.IsReady
	r.trusteeConfig.Status.StatusDescription = fmt.Sprintf(
		"Requested trustee version %q is not available in this operator release; preserving existing operand and configuration",
		requestedVersion)

	if apiequality.Semantic.DeepEqual(*previousStatus, r.trusteeConfig.Status) {
		return true, nil
	}

	if err := r.Status().Update(ctx, r.trusteeConfig); err != nil {
		r.log.Error(err, "Failed to update TrusteeConfig status for unavailable trustee version")
		return true, err
	}

	return true, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *TrusteeConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Initialize the template manager used to resolve versioned templates and
	// operand image metadata.
	r.getTemplateManager()

	// Select the namespace filter based on the watch mode:
	//   single-namespace: restrict to WatchNamespace (the operator's namespace)
	//   multi-namespace:  restrict to namespaces labelled TrusteeNamespaceLabel=true
	var watchPredicate predicate.Predicate
	if r.WatchMode == WatchModeMultiNamespace {
		watchPredicate = labeledNamespacePredicate(mgr.GetClient())
	} else {
		watchPredicate = namespacePredicate(r.WatchNamespace)
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&confidentialcontainersorgv1alpha1.TrusteeConfig{}, builder.WithPredicates(watchPredicate)).
		// Watch the KbsConfig this controller creates so that a status change
		// (e.g. IsReady transitioning to true) re-triggers TrusteeConfig reconcile.
		Watches(
			&confidentialcontainersorgv1alpha1.KbsConfig{},
			handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(), &confidentialcontainersorgv1alpha1.TrusteeConfig{}),
		).
		// Watch owned ConfigMaps, Secrets, and PVCs so that accidental deletion
		// triggers reconcile and the controller recreates them. Updates may still
		// occur (e.g., PVC adoption); reconciliation is idempotent so any watch-
		// triggered update loops converge quickly.
		Owns(&corev1.ConfigMap{}).
		Owns(&corev1.Secret{}).
		Owns(&corev1.PersistentVolumeClaim{}).
		Complete(r)
}

// createOrUpdateKbsConfig creates or updates a KbsConfig based on TrusteeConfig
func (r *TrusteeConfigReconciler) createOrUpdateKbsConfig(ctx context.Context, spec confidentialcontainersorgv1alpha1.KbsConfigSpec) *confidentialcontainersorgv1alpha1.KbsConfig {
	kbsConfigName := r.getKbsConfigName()

	// Check if KbsConfig already exists
	found := &confidentialcontainersorgv1alpha1.KbsConfig{}
	err := r.Get(ctx, client.ObjectKey{
		Namespace: r.namespace,
		Name:      kbsConfigName,
	}, found)

	if err != nil && k8serrors.IsNotFound(err) {
		// Create new KbsConfig
		r.log.Info("Creating new KbsConfig", "KbsConfig.Namespace", r.namespace, "KbsConfig.Name", kbsConfigName)
		kbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      kbsConfigName,
				Namespace: r.namespace,
			},
			Spec: spec,
		}

		// Set TrusteeConfig as the owner
		err = ctrl.SetControllerReference(r.trusteeConfig, kbsConfig, r.Scheme)
		if err != nil {
			r.log.Error(err, "Failed to set controller reference")
			return nil
		}

		err = r.Create(ctx, kbsConfig)
		if err != nil {
			r.log.Error(err, "Failed to create KbsConfig")
			return nil
		}

		return kbsConfig
	} else if err != nil {
		r.log.Error(err, "Failed to get KbsConfig")
		return nil
	}

	// Compute the desired spec, preserving any manual overrides.
	var desiredSpec confidentialcontainersorgv1alpha1.KbsConfigSpec
	if r.detectManualChanges(found.Spec, spec) {
		r.log.Info("Manual changes detected in KbsConfig, performing smart merge",
			"KbsConfig.Namespace", r.namespace, "KbsConfig.Name", kbsConfigName)
		desiredSpec = r.mergeKbsConfigSpecs(spec, found.Spec)
	} else {
		r.log.Info("No manual changes detected, applying generated spec")
		desiredSpec = spec
	}

	// Only call r.Update when the spec has actually changed. An unconditional
	// Update increments resourceVersion which fires the Watches(&KbsConfig{})
	// handler in SetupWithManager, enqueuing another TrusteeConfig reconcile,
	// which would update KbsConfig again — an infinite reconcile loop.
	if !apiequality.Semantic.DeepEqual(found.Spec, desiredSpec) {
		found.Spec = desiredSpec
		r.log.Info("Updating existing KbsConfig", "KbsConfig.Namespace", r.namespace, "KbsConfig.Name", kbsConfigName)
		err = r.Update(ctx, found)
		if err != nil {
			r.log.Error(err, "Failed to update KbsConfig")
			return nil
		}
	}

	// Refresh to pick up the latest status written by the KbsConfig controller.
	err = r.Get(ctx, client.ObjectKey{
		Namespace: r.namespace,
		Name:      kbsConfigName,
	}, found)
	if err != nil {
		r.log.Error(err, "Failed to refresh KbsConfig after update")
	}

	return found
}

// detectManualChanges detects if user has made manual changes to configurable fields
func (r *TrusteeConfigReconciler) detectManualChanges(current, generated confidentialcontainersorgv1alpha1.KbsConfigSpec) bool {
	// Check user-configurable fields that should be preserved
	userConfigurableFields := []bool{
		// Deployment spec
		current.KbsDeploymentSpec.Replicas != nil &&
			(generated.KbsDeploymentSpec.Replicas == nil || *current.KbsDeploymentSpec.Replicas != *generated.KbsDeploymentSpec.Replicas),

		// Custom environment variables
		len(current.KbsEnvVars) > 0 && !r.mapsEqual(current.KbsEnvVars, generated.KbsEnvVars),

		// Custom secret resources
		len(current.KbsSecretResources) > 0 && !r.stringSlicesEqual(current.KbsSecretResources, generated.KbsSecretResources),

		// Custom local cert cache
		len(current.KbsLocalCertCacheSpec.Secrets) > 0 && !r.certCacheSpecsEqual(current.KbsLocalCertCacheSpec, generated.KbsLocalCertCacheSpec),

		// Custom IBM SE PVC: treat as a manual override only when the user has
		// set a PVC name that is neither empty nor the one auto-provisioned by
		// this operator, so our own writes are never mistaken for user edits.
		current.IbmSEConfigSpec.CertStorePvc != "" &&
			current.IbmSEConfigSpec.CertStorePvc != generated.IbmSEConfigSpec.CertStorePvc &&
			current.IbmSEConfigSpec.CertStorePvc != r.getIBMSEPVCName(),
	}

	// Return true if any user-configurable field has been modified
	for _, hasChange := range userConfigurableFields {
		if hasChange {
			return true
		}
	}
	return false
}

// mapsEqual compares two string maps for equality
func (r *TrusteeConfigReconciler) mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for key, value := range a {
		if bValue, exists := b[key]; !exists || bValue != value {
			return false
		}
	}
	return true
}

// stringSlicesEqual compares two string slices for equality
func (r *TrusteeConfigReconciler) stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// certCacheSpecsEqual compares two KbsLocalCertCacheSpec for equality
func (r *TrusteeConfigReconciler) certCacheSpecsEqual(a, b confidentialcontainersorgv1alpha1.KbsLocalCertCacheSpec) bool {
	if len(a.Secrets) != len(b.Secrets) {
		return false
	}
	for i := range a.Secrets {
		if a.Secrets[i].SecretName != b.Secrets[i].SecretName || a.Secrets[i].MountPath != b.Secrets[i].MountPath {
			return false
		}
	}
	return true
}

// mergeKbsConfigSpecs intelligently merges TrusteeConfig-generated spec with manually modified spec
func (r *TrusteeConfigReconciler) mergeKbsConfigSpecs(generatedSpec, manualSpec confidentialcontainersorgv1alpha1.KbsConfigSpec) confidentialcontainersorgv1alpha1.KbsConfigSpec {
	merged := generatedSpec

	// Preserve user-configurable fields from manual edits
	// KbsDeploymentSpec.Replicas: preserve user override if different from generated default
	if manualSpec.KbsDeploymentSpec.Replicas != nil &&
		(generatedSpec.KbsDeploymentSpec.Replicas == nil || *manualSpec.KbsDeploymentSpec.Replicas != *generatedSpec.KbsDeploymentSpec.Replicas) {
		merged.KbsDeploymentSpec.Replicas = manualSpec.KbsDeploymentSpec.Replicas
	}

	// Merge environment variables - preserve manual ones, add generated ones
	if merged.KbsEnvVars == nil {
		merged.KbsEnvVars = make(map[string]string)
	}
	if manualSpec.KbsEnvVars != nil {
		for key, value := range manualSpec.KbsEnvVars {
			merged.KbsEnvVars[key] = value
		}
	}

	// Preserve manual secret resources
	if len(manualSpec.KbsSecretResources) > 0 {
		merged.KbsSecretResources = manualSpec.KbsSecretResources
	}

	// Preserve manual local cert cache configuration
	if len(manualSpec.KbsLocalCertCacheSpec.Secrets) > 0 {
		merged.KbsLocalCertCacheSpec.Secrets = manualSpec.KbsLocalCertCacheSpec.Secrets
	}

	// Only preserve a user-supplied IBM SE PVC name — skip the auto-provisioned
	// one so the operator can clear IBM SE wiring when ibmSE is removed from the spec.
	if manualSpec.IbmSEConfigSpec.CertStorePvc != "" &&
		manualSpec.IbmSEConfigSpec.CertStorePvc != r.getIBMSEPVCName() {
		merged.IbmSEConfigSpec.CertStorePvc = manualSpec.IbmSEConfigSpec.CertStorePvc
	}

	r.log.Info("Merged KbsConfig specs", "preservedFields", []string{
		"KbsDeploymentSpec", "KbsEnvVars",
		"KbsSecretResources", "KbsLocalCertCacheSpec", "IbmSEConfigSpec",
	})

	return merged
}

// ensureSecretLabels patches standard labels onto an existing secret if missing.
func (r *TrusteeConfigReconciler) ensureSecretLabels(ctx context.Context, secret *corev1.Secret, component string) error {
	expected := standardLabels(r.trusteeConfig.Name, component, r.trusteeVersion)
	if hasStandardLabels(secret.Labels, expected) {
		return nil
	}
	if secret.Labels == nil {
		secret.Labels = make(map[string]string)
	}
	for k, v := range expected {
		secret.Labels[k] = v
	}
	r.log.Info("Patching standard labels onto existing secret", "Secret.Name", secret.Name)
	return r.Update(ctx, secret)
}

// validateProfileType rejects any profileType that is not exactly Permissive or
// Restricted. The CRD schema enforces the same constraint at admission time;
// this is the reconciler-side fail-closed check so that an unknown value can
// never silently select the Permissive (test-only) configuration.
func validateProfileType(profile confidentialcontainersorgv1alpha1.ProfileType) error {
	switch profile {
	case confidentialcontainersorgv1alpha1.ProfileTypePermissive, confidentialcontainersorgv1alpha1.ProfileTypeRestrictive:
		return nil
	default:
		return fmt.Errorf("invalid profileType %q: must be exactly %q or %q",
			profile,
			confidentialcontainersorgv1alpha1.ProfileTypePermissive,
			confidentialcontainersorgv1alpha1.ProfileTypeRestrictive)
	}
}

// profileTransitionDescription builds the status message surfaced when
// spec.profileType no longer matches the profile the deployed configuration
// was generated for. In-place profile changes are not applied; the
// TrusteeConfig must be deleted and recreated to switch profiles.
func profileTransitionDescription(applied, desired confidentialcontainersorgv1alpha1.ProfileType) string {
	return fmt.Sprintf(
		"WARNING: profileType is %q but the deployed configuration was generated for profile %q. "+
			"In-place profile changes are not applied: delete and recreate this TrusteeConfig to switch profiles",
		desired, applied)
}

// getTemplateManager returns the reconciler's template manager, creating it with
// the default base path if it has not been initialized yet.
func (r *TrusteeConfigReconciler) getTemplateManager() *TemplateManager {
	if r.templateManager == nil {
		r.templateManager = NewTemplateManager("")
	}

	return r.templateManager
}

// resolveTrusteeVersion validates the requested trustee version and returns its
// metadata. The caller resolves an unset version explicitly; this function
// expects a concrete version such as "v0.23" or "default".
func (r *TrusteeConfigReconciler) resolveTrusteeVersion(requestedVersion string) (*VersionMetadata, error) {
	if err := r.getTemplateManager().ValidateVersion(requestedVersion); err != nil {
		return nil, fmt.Errorf("trustee version %q is not available: %w", requestedVersion, err)
	}

	metadata, err := r.getTemplateManager().GetVersionMetadata(requestedVersion)
	if err != nil {
		return nil, err
	}

	return metadata, nil
}

// buildKbsConfigSpec builds the KbsConfigSpec based on TrusteeConfig.
// Returns an error if any required resource cannot be created so that
// Reconcile can return the error and let controller-runtime retry rather
// than silently applying a partial spec to KbsConfig.
func (r *TrusteeConfigReconciler) buildKbsConfigSpec(ctx context.Context) (confidentialcontainersorgv1alpha1.KbsConfigSpec, error) {
	spec := confidentialcontainersorgv1alpha1.KbsConfigSpec{}

	// Set service type from TrusteeConfig
	if r.trusteeConfig.Spec.KbsServiceType != "" {
		spec.KbsServiceType = r.trusteeConfig.Spec.KbsServiceType
	}

	spec.KbsDeploymentType = confidentialcontainersorgv1alpha1.DeploymentTypeAllInOne

	// Propagate the resolved trustee version so the KbsConfig controller selects
	// the matching operand image from version.json.
	spec.TrusteeVersion = r.trusteeVersion

	// Set default replicas to 1
	defaultReplicas := int32(1)
	spec.KbsDeploymentSpec.Replicas = &defaultReplicas

	// Configure based on profile type
	var err error
	switch r.trusteeConfig.Spec.Profile {
	case confidentialcontainersorgv1alpha1.ProfileTypePermissive:
		r.log.Info("Configuring KbsConfig for Permissive profile")
		spec, err = r.configurePermissiveProfile(ctx, spec)
	case confidentialcontainersorgv1alpha1.ProfileTypeRestrictive:
		r.log.Info("Configuring KbsConfig for Restricted profile")
		spec, err = r.configureRestrictedProfile(ctx, spec)
	default:
		err = validateProfileType(r.trusteeConfig.Spec.Profile)
		r.log.Error(err, "Refusing to configure TrusteeConfig with invalid profileType",
			"profileType", r.trusteeConfig.Spec.Profile)
		r.trusteeConfig.Status.IsReady = false
		r.trusteeConfig.Status.StatusDescription = err.Error()
		if statusErr := r.Status().Update(ctx, r.trusteeConfig); statusErr != nil {
			r.log.Error(statusErr, "Failed to update TrusteeConfig status")
		}
		return spec, err
	}
	if err != nil {
		return spec, err
	}

	// Configure IBM SE PVC after profile configuration (applies to all profiles).
	// The PV must be pre-created by the cluster administrator and named in spec.ibmSEPVName.
	if r.isIBMSE() {
		if err = r.createOrUpdateIBMSEPVC(ctx); err != nil {
			return spec, fmt.Errorf("IBM SE PVC: %w", err)
		}
		spec.IbmSEConfigSpec.CertStorePvc = r.getIBMSEPVCName()
	}

	// Configure HTTPS if specified
	if r.trusteeConfig.Spec.HttpsSpec.TlsSecretName != "" {
		if err = r.createOrUpdateHttpsSecrets(ctx); err != nil {
			return spec, fmt.Errorf("HTTPS secrets: %w", err)
		}
		spec = r.configureHttps(spec)
	}

	// Configure attestation token verification if specified
	if r.trusteeConfig.Spec.AttestationTokenVerificationSpec.TlsSecretName != "" {
		if err = r.createOrUpdateAttestationSecrets(ctx); err != nil {
			return spec, fmt.Errorf("attestation secrets: %w", err)
		}
		spec = r.configureAttestationTokenVerification(spec)
	}

	return spec, nil
}

// configurePermissiveProfile configures KbsConfig for permissive mode
func (r *TrusteeConfigReconciler) configurePermissiveProfile(ctx context.Context, spec confidentialcontainersorgv1alpha1.KbsConfigSpec) (confidentialcontainersorgv1alpha1.KbsConfigSpec, error) {
	// Set environment variables for permissive mode
	if spec.KbsEnvVars == nil {
		spec.KbsEnvVars = make(map[string]string)
	}
	spec.KbsEnvVars["RUST_LOG"] = "debug"

	if err := r.createOrUpdateKbsConfigMap(ctx); err != nil {
		return spec, fmt.Errorf("KBS ConfigMap: %w", err)
	}
	if err := r.createOrUpdateKbsAuthSecret(ctx); err != nil {
		return spec, fmt.Errorf("KBS auth Secret: %w", err)
	}
	if err := r.createOrUpdateKbsSampleSecret(ctx); err != nil {
		return spec, fmt.Errorf("KBS sample Secret: %w", err)
	}
	if err := r.createOrUpdateResourcePolicyConfigMap(ctx); err != nil {
		return spec, fmt.Errorf("resource policy ConfigMap: %w", err)
	}

	spec.KbsConfigMapName = r.getKbsConfigMapName()
	spec.KbsAuthSecretName = r.getKbsAuthSecretName()
	spec.KbsResourcePolicyConfigMapName = r.getResourcePolicyConfigMapName()
	spec.KbsSecretResources = append(spec.KbsSecretResources, r.getKbsSampleSecretName())

	if err := r.createOrUpdateRvpsReferenceValuesConfigMap(ctx); err != nil {
		return spec, fmt.Errorf("RVPS reference values ConfigMap: %w", err)
	}
	spec.KbsRvpsRefValuesConfigMapName = r.getRvpsReferenceValuesConfigMapName()

	// CPU/GPU attestation policies are not applicable to IBM SE deployments.
	if !r.isIBMSE() {
		if err := r.createOrUpdateAttestationPolicyConfigMap(ctx); err != nil {
			return spec, fmt.Errorf("CPU attestation policy ConfigMap: %w", err)
		}
		spec.KbsAttestationPolicyConfigMapName = r.getCpuAttestationPolicyConfigMapName()
		if err := r.createOrUpdateGpuAttestationPolicyConfigMap(ctx); err != nil {
			return spec, fmt.Errorf("GPU attestation policy ConfigMap: %w", err)
		}
		spec.KbsGpuAttestationPolicyConfigMapName = r.getGpuAttestationPolicyConfigMapName()
	}

	return spec, nil
}

// configureRestrictedProfile configures KbsConfig for restricted mode
func (r *TrusteeConfigReconciler) configureRestrictedProfile(ctx context.Context, spec confidentialcontainersorgv1alpha1.KbsConfigSpec) (confidentialcontainersorgv1alpha1.KbsConfigSpec, error) {
	if spec.KbsEnvVars == nil {
		spec.KbsEnvVars = make(map[string]string)
	}

	if err := r.createOrUpdateKbsConfigMap(ctx); err != nil {
		return spec, fmt.Errorf("KBS ConfigMap: %w", err)
	}
	if err := r.createOrUpdateKbsAuthSecret(ctx); err != nil {
		return spec, fmt.Errorf("KBS auth Secret: %w", err)
	}
	if err := r.createOrUpdateKbsSampleSecret(ctx); err != nil {
		return spec, fmt.Errorf("KBS sample Secret: %w", err)
	}

	spec.KbsConfigMapName = r.getKbsConfigMapName()
	spec.KbsAuthSecretName = r.getKbsAuthSecretName()
	spec.KbsSecretResources = append(spec.KbsSecretResources, r.getKbsSampleSecretName())

	if err := r.createOrUpdateResourcePolicyConfigMap(ctx); err != nil {
		return spec, fmt.Errorf("resource policy ConfigMap: %w", err)
	}
	spec.KbsResourcePolicyConfigMapName = r.getResourcePolicyConfigMapName()

	if err := r.createOrUpdateRvpsReferenceValuesConfigMap(ctx); err != nil {
		return spec, fmt.Errorf("RVPS reference values ConfigMap: %w", err)
	}
	spec.KbsRvpsRefValuesConfigMapName = r.getRvpsReferenceValuesConfigMapName()

	// CPU/GPU attestation policies are not applicable to IBM SE deployments.
	if !r.isIBMSE() {
		if err := r.createOrUpdateAttestationPolicyConfigMap(ctx); err != nil {
			return spec, fmt.Errorf("CPU attestation policy ConfigMap: %w", err)
		}
		spec.KbsAttestationPolicyConfigMapName = r.getCpuAttestationPolicyConfigMapName()
		if err := r.createOrUpdateGpuAttestationPolicyConfigMap(ctx); err != nil {
			return spec, fmt.Errorf("GPU attestation policy ConfigMap: %w", err)
		}
		spec.KbsGpuAttestationPolicyConfigMapName = r.getGpuAttestationPolicyConfigMapName()
	}

	return spec, nil
}

// configureHttps configures HTTPS settings for KbsConfig
func (r *TrusteeConfigReconciler) configureHttps(spec confidentialcontainersorgv1alpha1.KbsConfigSpec) confidentialcontainersorgv1alpha1.KbsConfigSpec {
	// Set the secret names for key and certificate
	spec.KbsHttpsKeySecretName = r.getHttpsKeySecretName()
	spec.KbsHttpsCertSecretName = r.getHttpsCertSecretName()

	return spec
}

// configureAttestationTokenVerification configures attestation token verification for KbsConfig
func (r *TrusteeConfigReconciler) configureAttestationTokenVerification(spec confidentialcontainersorgv1alpha1.KbsConfigSpec) confidentialcontainersorgv1alpha1.KbsConfigSpec {
	// Set the secret names for key and certificate
	spec.KbsAttestationKeySecretName = r.getAttestationKeySecretName()
	spec.KbsAttestationCertSecretName = r.getAttestationCertSecretName()

	return spec
}

// getKbsConfigName returns the name for the KbsConfig created by this TrusteeConfig
func (r *TrusteeConfigReconciler) getKbsConfigName() string {
	return r.trusteeConfig.Name + "-kbs-config"
}

// getHttpsKeySecretName returns the name for the HTTPS key secret
func (r *TrusteeConfigReconciler) getHttpsKeySecretName() string {
	return r.trusteeConfig.Name + "-https-key-secret"
}

// getHttpsCertSecretName returns the name for the HTTPS certificate secret
func (r *TrusteeConfigReconciler) getHttpsCertSecretName() string {
	return r.trusteeConfig.Name + "-https-cert-secret"
}

// generateKbsTomlConfig generates the TOML configuration for KBS
func (r *TrusteeConfigReconciler) generateKbsTomlConfig() (string, error) {
	var templateName string

	// Select template file based on profile type
	switch r.trusteeConfig.Spec.Profile {
	case confidentialcontainersorgv1alpha1.ProfileTypeRestrictive:
		templateName = "kbs-config-restricted.toml"
		r.log.Info("Using restricted configuration template")
	case confidentialcontainersorgv1alpha1.ProfileTypePermissive:
		templateName = "kbs-config-permissive.toml"
		r.log.Info("Using permissive configuration template")
	default:
		return "", validateProfileType(r.trusteeConfig.Spec.Profile)
	}

	// Read the template file for the resolved trustee version
	templateContent, err := r.getTemplateManager().LoadTemplate(r.trusteeVersion, templateName)
	if err != nil {
		r.log.Error(err, "Failed to read config template", "template", templateName, "trusteeVersion", r.trusteeVersion)
		return "", err
	}

	// Get TLS configuration data for template rendering
	tlsData := GetTLSConfigFromTlsConfig(r.trusteeConfig.Spec.TlsConfig)

	// Parse template
	tmpl, err := template.New("kbs-config").Parse(templateContent)
	if err != nil {
		r.log.Error(err, "Failed to parse template")
		return "", fmt.Errorf("failed to parse template: %w", err)
	}

	// Execute template with TLS data
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, tlsData); err != nil {
		r.log.Error(err, "Failed to execute template")
		return "", fmt.Errorf("failed to execute template: %w", err)
	}

	r.log.Info("Rendered KBS configuration", "tlsProfile", tlsData.TlsProfile)
	return buf.String(), nil
}

// generateKbsConfigMap creates a ConfigMap for KBS configuration
func (r *TrusteeConfigReconciler) generateKbsConfigMap(ctx context.Context) (*corev1.ConfigMap, error) {
	configToml, err := r.generateKbsTomlConfig()
	if err != nil {
		return nil, err
	}

	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      r.getKbsConfigMapName(),
			Namespace: r.namespace,
			Labels:    standardLabels(r.trusteeConfig.Name, "kbs-config", r.trusteeVersion),
		},
		Data: map[string]string{
			"kbs-config.toml": configToml,
		},
	}

	err = ctrl.SetControllerReference(r.trusteeConfig, configMap, r.Scheme)
	if err != nil {
		return nil, err
	}

	return configMap, nil
}

// getKbsConfigMapName returns the name for the KBS config map
func (r *TrusteeConfigReconciler) getKbsConfigMapName() string {
	return r.trusteeConfig.Name + "-kbs-config"
}

// createOrUpdateKbsConfigMap creates or updates the KBS ConfigMap
func (r *TrusteeConfigReconciler) createOrUpdateKbsConfigMap(ctx context.Context) error {
	configMapName := r.getKbsConfigMapName()
	found := &corev1.ConfigMap{}
	err := r.Get(ctx, client.ObjectKey{Namespace: r.namespace, Name: configMapName}, found)

	if err != nil && k8serrors.IsNotFound(err) {
		r.log.Info("Creating KBS config map", "ConfigMap.Namespace", r.namespace, "ConfigMap.Name", configMapName)
		configMap, err := r.generateKbsConfigMap(ctx)
		if err != nil {
			return err
		}
		return r.Create(ctx, configMap)
	} else if err != nil {
		return err
	}

	// ConfigMap exists - generate new config with current TLS settings
	newConfigMap, err := r.generateKbsConfigMap(ctx)
	if err != nil {
		return err
	}

	newConfig := newConfigMap.Data["kbs-config.toml"]
	existingConfig := found.Data["kbs-config.toml"]

	// Merge TLS settings from new config into existing config
	mergedConfig := mergeTlsSettings(existingConfig, newConfig)

	if mergedConfig != existingConfig {
		r.log.Info("Updating KBS config map with new TLS settings", "ConfigMap.Namespace", r.namespace, "ConfigMap.Name", configMapName)
		found.Data["kbs-config.toml"] = mergedConfig
		return r.Update(ctx, found)
	}

	r.log.V(1).Info("KBS config map TLS settings unchanged", "ConfigMap.Namespace", r.namespace, "ConfigMap.Name", configMapName)
	return nil
}

// generateKbsAuthSecret creates a Secret for KBS authentication
func (r *TrusteeConfigReconciler) generateKbsAuthSecret(ctx context.Context) (*corev1.Secret, error) {
	secretName := r.getKbsAuthSecretName()

	// Generate Ed25519 key pair
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		r.log.Error(err, "Failed to generate Ed25519 key pair")
		return nil, err
	}

	// Encode private key to PEM format
	privateKeyPEM, err := encodeEd25519PrivateKeyToPEM(privateKey)
	if err != nil {
		r.log.Error(err, "Failed to encode private key to PEM")
		return nil, err
	}

	// Encode public key to PEM format
	publicKeyPEM, err := encodeEd25519PublicKeyToPEM(publicKey)
	if err != nil {
		r.log.Error(err, "Failed to encode public key to PEM")
		return nil, err
	}

	// Prepare secret data
	data := make(map[string][]byte)
	data["publicKey"] = publicKeyPEM
	data["privateKey"] = privateKeyPEM

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: r.namespace,
			Labels:    standardLabels(r.trusteeConfig.Name, "auth", r.trusteeVersion),
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}

	// Set TrusteeConfig as the owner
	err = ctrl.SetControllerReference(r.trusteeConfig, secret, r.Scheme)
	if err != nil {
		return nil, err
	}

	return secret, nil
}

// generateKbsSampleSecret creates a sample Secret for KBS
func (r *TrusteeConfigReconciler) generateKbsSampleSecret(ctx context.Context) (*corev1.Secret, error) {
	secretName := r.getKbsSampleSecretName()

	// Prepare secret data
	data := make(map[string][]byte)
	data["status"] = []byte("success")

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: r.namespace,
			Labels:    standardLabels(r.trusteeConfig.Name, "sample", r.trusteeVersion),
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}

	// Set TrusteeConfig as the owner
	err := ctrl.SetControllerReference(r.trusteeConfig, secret, r.Scheme)
	if err != nil {
		return nil, err
	}

	return secret, nil
}

// getKbsAuthSecretName returns the name for the KBS auth secret
func (r *TrusteeConfigReconciler) getKbsAuthSecretName() string {
	return r.trusteeConfig.Name + "-auth-secret"
}

// getKbsSampleSecretName returns the name for the KBS sample secret
func (r *TrusteeConfigReconciler) getKbsSampleSecretName() string {
	return "attestation-status"
}

// createOrUpdateKbsAuthSecret creates or updates the KBS auth secret
func (r *TrusteeConfigReconciler) createOrUpdateKbsAuthSecret(ctx context.Context) error {
	secretName := r.getKbsAuthSecretName()

	// Check if the secret already exists
	found := &corev1.Secret{}
	err := r.Get(ctx, client.ObjectKey{
		Namespace: r.namespace,
		Name:      secretName,
	}, found)

	if err != nil && k8serrors.IsNotFound(err) {
		// Create the secret
		r.log.Info("Creating KBS auth secret", "Secret.Namespace", r.namespace, "Secret.Name", secretName)
		secret, err := r.generateKbsAuthSecret(ctx)
		if err != nil {
			return err
		}
		err = r.Create(ctx, secret)
		if err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else {
		// Secret already exists, preserve its content and ensure labels are added
		r.log.Info("KBS auth secret already exists, preserving existing content", "Secret.Namespace", r.namespace, "Secret.Name", secretName)
		if err := r.ensureSecretLabels(ctx, found, "auth"); err != nil {
			return err
		}
	}

	return nil
}

// createOrUpdateKbsSampleSecret creates or updates the KBS sample secret
func (r *TrusteeConfigReconciler) createOrUpdateKbsSampleSecret(ctx context.Context) error {
	secretName := r.getKbsSampleSecretName()

	// Check if the secret already exists
	found := &corev1.Secret{}
	err := r.Get(ctx, client.ObjectKey{
		Namespace: r.namespace,
		Name:      secretName,
	}, found)

	if err != nil && k8serrors.IsNotFound(err) {
		// Create the secret
		r.log.Info("Creating KBS sample secret", "Secret.Namespace", r.namespace, "Secret.Name", secretName)
		secret, err := r.generateKbsSampleSecret(ctx)
		if err != nil {
			return err
		}
		err = r.Create(ctx, secret)
		if err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else {
		// Secret already exists, preserve its content and ensure labels are added
		r.log.Info("KBS sample secret already exists, preserving existing content", "Secret.Namespace", r.namespace, "Secret.Name", secretName)
		if err := r.ensureSecretLabels(ctx, found, "sample"); err != nil {
			return err
		}
	}

	return nil
}

// createOrUpdateHttpsSecrets creates or updates the HTTPS key and certificate secrets from the TLS secret
func (r *TrusteeConfigReconciler) createOrUpdateHttpsSecrets(ctx context.Context) error {
	// Read the TLS secret
	tlsSecret := &corev1.Secret{}
	tlsSecretName := r.trusteeConfig.Spec.HttpsSpec.TlsSecretName
	err := r.Get(ctx, client.ObjectKey{
		Namespace: r.namespace,
		Name:      tlsSecretName,
	}, tlsSecret)
	if err != nil {
		r.log.Error(err, "Failed to get TLS secret", "Secret.Namespace", r.namespace, "Secret.Name", tlsSecretName)
		return err
	}

	// Verify it's a TLS secret
	if tlsSecret.Type != corev1.SecretTypeTLS {
		err := fmt.Errorf("secret %s is not of type %s, got %s", tlsSecretName, corev1.SecretTypeTLS, tlsSecret.Type)
		r.log.Error(err, "Invalid secret type")
		return err
	}

	// Extract tls.key and tls.crt
	tlsKey, exists := tlsSecret.Data["tls.key"]
	if !exists {
		err := fmt.Errorf("tls.key not found in TLS secret %s", tlsSecretName)
		r.log.Error(err, "Missing tls.key")
		return err
	}

	tlsCert, exists := tlsSecret.Data["tls.crt"]
	if !exists {
		err := fmt.Errorf("tls.crt not found in TLS secret %s", tlsSecretName)
		r.log.Error(err, "Missing tls.crt")
		return err
	}

	// Create or update the key secret
	err = r.createOrUpdateHttpsKeySecret(ctx, tlsKey)
	if err != nil {
		return err
	}

	// Create or update the cert secret
	err = r.createOrUpdateHttpsCertSecret(ctx, tlsCert)
	if err != nil {
		return err
	}

	return nil
}

// createOrUpdateHttpsKeySecret creates or updates the HTTPS key secret
func (r *TrusteeConfigReconciler) createOrUpdateHttpsKeySecret(ctx context.Context, keyData []byte) error {
	secretName := r.getHttpsKeySecretName()

	// Check if the secret already exists
	found := &corev1.Secret{}
	err := r.Get(ctx, client.ObjectKey{
		Namespace: r.namespace,
		Name:      secretName,
	}, found)

	if err != nil && k8serrors.IsNotFound(err) {
		// Create the secret
		r.log.Info("Creating HTTPS key secret", "Secret.Namespace", r.namespace, "Secret.Name", secretName)
		secret, err := r.generateHttpsKeySecret(keyData)
		if err != nil {
			return err
		}
		if err = r.Create(ctx, secret); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else {
		// Secret already exists, preserve its content and ensure labels are added
		r.log.Info("HTTPS key secret already exists, preserving existing content", "Secret.Namespace", r.namespace, "Secret.Name", secretName)
		if err := r.ensureSecretLabels(ctx, found, "https"); err != nil {
			return err
		}
	}

	return nil
}

// createOrUpdateHttpsCertSecret creates or updates the HTTPS certificate secret
func (r *TrusteeConfigReconciler) createOrUpdateHttpsCertSecret(ctx context.Context, certData []byte) error {
	secretName := r.getHttpsCertSecretName()

	// Check if the secret already exists
	found := &corev1.Secret{}
	err := r.Get(ctx, client.ObjectKey{
		Namespace: r.namespace,
		Name:      secretName,
	}, found)

	if err != nil && k8serrors.IsNotFound(err) {
		// Create the secret
		r.log.Info("Creating HTTPS certificate secret", "Secret.Namespace", r.namespace, "Secret.Name", secretName)
		secret, err := r.generateHttpsCertSecret(certData)
		if err != nil {
			return err
		}
		if err = r.Create(ctx, secret); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else {
		// Secret already exists, preserve its content and ensure labels are added
		r.log.Info("HTTPS certificate secret already exists, preserving existing content", "Secret.Namespace", r.namespace, "Secret.Name", secretName)
		if err := r.ensureSecretLabels(ctx, found, "https"); err != nil {
			return err
		}
	}

	return nil
}

// generateHttpsKeySecret creates a Secret for HTTPS private key
func (r *TrusteeConfigReconciler) generateHttpsKeySecret(keyData []byte) (*corev1.Secret, error) {
	secretName := r.getHttpsKeySecretName()

	data := make(map[string][]byte)
	data["privateKey"] = keyData

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: r.namespace,
			Labels:    standardLabels(r.trusteeConfig.Name, "https", r.trusteeVersion),
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}

	if err := ctrl.SetControllerReference(r.trusteeConfig, secret, r.Scheme); err != nil {
		return nil, err
	}
	return secret, nil
}

// generateHttpsCertSecret creates a Secret for HTTPS certificate
func (r *TrusteeConfigReconciler) generateHttpsCertSecret(certData []byte) (*corev1.Secret, error) {
	secretName := r.getHttpsCertSecretName()

	data := make(map[string][]byte)
	data["certificate"] = certData

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: r.namespace,
			Labels:    standardLabels(r.trusteeConfig.Name, "https", r.trusteeVersion),
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}

	if err := ctrl.SetControllerReference(r.trusteeConfig, secret, r.Scheme); err != nil {
		return nil, err
	}
	return secret, nil
}

// createOrUpdateAttestationSecrets creates or updates the attestation key and certificate secrets from the TLS secret
func (r *TrusteeConfigReconciler) createOrUpdateAttestationSecrets(ctx context.Context) error {
	// Read the TLS secret
	tlsSecret := &corev1.Secret{}
	tlsSecretName := r.trusteeConfig.Spec.AttestationTokenVerificationSpec.TlsSecretName
	err := r.Get(ctx, client.ObjectKey{
		Namespace: r.namespace,
		Name:      tlsSecretName,
	}, tlsSecret)
	if err != nil {
		r.log.Error(err, "Failed to get TLS secret", "Secret.Namespace", r.namespace, "Secret.Name", tlsSecretName)
		return err
	}

	// Verify it's a TLS secret
	if tlsSecret.Type != corev1.SecretTypeTLS {
		err := fmt.Errorf("secret %s is not of type %s, got %s", tlsSecretName, corev1.SecretTypeTLS, tlsSecret.Type)
		r.log.Error(err, "Invalid secret type")
		return err
	}

	// Extract tls.key and tls.crt
	tlsKey, exists := tlsSecret.Data["tls.key"]
	if !exists {
		err := fmt.Errorf("tls.key not found in TLS secret %s", tlsSecretName)
		r.log.Error(err, "Missing tls.key")
		return err
	}

	tlsCert, exists := tlsSecret.Data["tls.crt"]
	if !exists {
		err := fmt.Errorf("tls.crt not found in TLS secret %s", tlsSecretName)
		r.log.Error(err, "Missing tls.crt")
		return err
	}

	// Create or update the key secret
	err = r.createOrUpdateAttestationKeySecret(ctx, tlsKey)
	if err != nil {
		return err
	}

	// Create or update the cert secret
	err = r.createOrUpdateAttestationCertSecret(ctx, tlsCert)
	if err != nil {
		return err
	}

	return nil
}

// createOrUpdateAttestationKeySecret creates or updates the attestation key secret
func (r *TrusteeConfigReconciler) createOrUpdateAttestationKeySecret(ctx context.Context, keyData []byte) error {
	secretName := r.getAttestationKeySecretName()

	// Check if the secret already exists
	found := &corev1.Secret{}
	err := r.Get(ctx, client.ObjectKey{
		Namespace: r.namespace,
		Name:      secretName,
	}, found)

	if err != nil && k8serrors.IsNotFound(err) {
		// Create the secret
		r.log.Info("Creating attestation key secret", "Secret.Namespace", r.namespace, "Secret.Name", secretName)
		secret, err := r.generateAttestationKeySecret(keyData)
		if err != nil {
			return err
		}
		if err = r.Create(ctx, secret); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else {
		// Secret already exists, preserve its content and ensure labels are added
		r.log.Info("Attestation key secret already exists, preserving existing content", "Secret.Namespace", r.namespace, "Secret.Name", secretName)
		if err := r.ensureSecretLabels(ctx, found, "attestation"); err != nil {
			return err
		}
	}

	return nil
}

// createOrUpdateAttestationCertSecret creates or updates the attestation certificate secret
func (r *TrusteeConfigReconciler) createOrUpdateAttestationCertSecret(ctx context.Context, certData []byte) error {
	secretName := r.getAttestationCertSecretName()

	// Check if the secret already exists
	found := &corev1.Secret{}
	err := r.Get(ctx, client.ObjectKey{
		Namespace: r.namespace,
		Name:      secretName,
	}, found)

	if err != nil && k8serrors.IsNotFound(err) {
		// Create the secret
		r.log.Info("Creating attestation certificate secret", "Secret.Namespace", r.namespace, "Secret.Name", secretName)
		secret, err := r.generateAttestationCertSecret(certData)
		if err != nil {
			return err
		}
		if err = r.Create(ctx, secret); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else {
		// Secret already exists, preserve its content and ensure labels are added
		r.log.Info("Attestation certificate secret already exists, preserving existing content", "Secret.Namespace", r.namespace, "Secret.Name", secretName)
		if err := r.ensureSecretLabels(ctx, found, "attestation"); err != nil {
			return err
		}
	}

	return nil
}

// generateAttestationCertSecret creates a Secret for attestation certificate
func (r *TrusteeConfigReconciler) generateAttestationCertSecret(certData []byte) (*corev1.Secret, error) {
	secretName := r.getAttestationCertSecretName()

	data := make(map[string][]byte)
	data["token.crt"] = certData

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: r.namespace,
			Labels:    standardLabels(r.trusteeConfig.Name, "attestation", r.trusteeVersion),
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}

	if err := ctrl.SetControllerReference(r.trusteeConfig, secret, r.Scheme); err != nil {
		return nil, err
	}
	return secret, nil
}

// getAttestationKeySecretName returns the name for the attestation key secret
func (r *TrusteeConfigReconciler) getAttestationKeySecretName() string {
	return r.trusteeConfig.Name + "-attestation-key-secret"
}

// getAttestationCertSecretName returns the name for the attestation certificate secret
func (r *TrusteeConfigReconciler) getAttestationCertSecretName() string {
	return r.trusteeConfig.Name + "-attestation-cert-secret"
}

// generateAttestationKeySecret creates a Secret for attestation private key
func (r *TrusteeConfigReconciler) generateAttestationKeySecret(keyData []byte) (*corev1.Secret, error) {
	secretName := r.getAttestationKeySecretName()

	data := make(map[string][]byte)
	data["token.key"] = keyData

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: r.namespace,
			Labels:    standardLabels(r.trusteeConfig.Name, "attestation", r.trusteeVersion),
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}

	if err := ctrl.SetControllerReference(r.trusteeConfig, secret, r.Scheme); err != nil {
		return nil, err
	}
	return secret, nil
}

// generateResourcePolicyConfigMap creates a ConfigMap for resource policy
func (r *TrusteeConfigReconciler) generateResourcePolicyConfigMap(ctx context.Context) (*corev1.ConfigMap, error) {
	policyRego, err := generateResourcePolicyRego(r.getTemplateManager(), r.trusteeVersion, r.isIBMSE(), string(r.trusteeConfig.Spec.Profile))
	if err != nil {
		return nil, err
	}

	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      r.getResourcePolicyConfigMapName(),
			Namespace: r.namespace,
			Labels:    standardLabels(r.trusteeConfig.Name, "resource-policy", r.trusteeVersion),
		},
		Data: map[string]string{
			resourcePolicyFilename: policyRego,
		},
	}

	err = ctrl.SetControllerReference(r.trusteeConfig, configMap, r.Scheme)
	if err != nil {
		return nil, err
	}

	return configMap, nil
}

// getResourcePolicyConfigMapName returns the name for the resource policy config map
func (r *TrusteeConfigReconciler) getResourcePolicyConfigMapName() string {
	return r.trusteeConfig.Name + "-resource-policy"
}

// createOrUpdateResourcePolicyConfigMap creates or updates the resource policy ConfigMap
func (r *TrusteeConfigReconciler) createOrUpdateResourcePolicyConfigMap(ctx context.Context) error {
	configMapName := r.getResourcePolicyConfigMapName()
	found := &corev1.ConfigMap{}
	err := r.Get(ctx, client.ObjectKey{Namespace: r.namespace, Name: configMapName}, found)

	if err != nil && k8serrors.IsNotFound(err) {
		r.log.Info("Creating resource policy config map", "ConfigMap.Namespace", r.namespace, "ConfigMap.Name", configMapName)
		configMap, err := r.generateResourcePolicyConfigMap(ctx)
		if err != nil {
			return err
		}
		return r.Create(ctx, configMap)
	} else if err != nil {
		return err
	}

	// ConfigMap already exists, preserve its content
	r.log.Info("Resource policy config map already exists, preserving existing content", "ConfigMap.Namespace", r.namespace, "ConfigMap.Name", configMapName)
	return nil
}

// generateRvpsReferenceValuesConfigMap creates a ConfigMap for RVPS reference values
func (r *TrusteeConfigReconciler) generateRvpsReferenceValuesConfigMap(ctx context.Context) (*corev1.ConfigMap, error) {
	referenceValuesJson, err := generateRvpsReferenceValues(r.getTemplateManager(), r.trusteeVersion)
	if err != nil {
		return nil, err
	}

	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      r.getRvpsReferenceValuesConfigMapName(),
			Namespace: r.namespace,
			Labels:    standardLabels(r.trusteeConfig.Name, "rvps-reference-values", r.trusteeVersion),
		},
		Data: map[string]string{
			"reference_value": referenceValuesJson,
		},
	}

	err = ctrl.SetControllerReference(r.trusteeConfig, configMap, r.Scheme)
	if err != nil {
		return nil, err
	}

	return configMap, nil
}

// getRvpsReferenceValuesConfigMapName returns the name for the RVPS reference values config map
func (r *TrusteeConfigReconciler) getRvpsReferenceValuesConfigMapName() string {
	return r.trusteeConfig.Name + "-rvps-reference-values"
}

// createOrUpdateRvpsReferenceValuesConfigMap creates or updates the RVPS reference values ConfigMap
func (r *TrusteeConfigReconciler) createOrUpdateRvpsReferenceValuesConfigMap(ctx context.Context) error {
	configMapName := r.getRvpsReferenceValuesConfigMapName()
	found := &corev1.ConfigMap{}
	err := r.Get(ctx, client.ObjectKey{Namespace: r.namespace, Name: configMapName}, found)

	if err != nil && k8serrors.IsNotFound(err) {
		r.log.Info("Creating RVPS reference values config map", "ConfigMap.Namespace", r.namespace, "ConfigMap.Name", configMapName)
		configMap, err := r.generateRvpsReferenceValuesConfigMap(ctx)
		if err != nil {
			return err
		}
		return r.Create(ctx, configMap)
	} else if err != nil {
		return err
	}

	// ConfigMap already exists, preserve its content
	r.log.Info("RVPS reference values config map already exists, preserving existing content", "ConfigMap.Namespace", r.namespace, "ConfigMap.Name", configMapName)
	return nil
}

// generateAttestationPolicyConfigMap creates a ConfigMap for CPU attestation policy
func (r *TrusteeConfigReconciler) generateAttestationPolicyConfigMap(ctx context.Context) (*corev1.ConfigMap, error) {
	policyRego, err := generateCpuAttestationPolicyRego(r.getTemplateManager(), r.trusteeVersion, string(r.trusteeConfig.Spec.Profile))
	if err != nil {
		return nil, err
	}

	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      r.getCpuAttestationPolicyConfigMapName(),
			Namespace: r.namespace,
			Labels:    standardLabels(r.trusteeConfig.Name, "attestation-policy-cpu", r.trusteeVersion),
		},
		Data: map[string]string{
			"default_cpu.rego": policyRego,
		},
	}

	err = ctrl.SetControllerReference(r.trusteeConfig, configMap, r.Scheme)
	if err != nil {
		return nil, err
	}

	return configMap, nil
}

// generateGpuAttestationPolicyConfigMap creates a ConfigMap for GPU attestation policy
func (r *TrusteeConfigReconciler) generateGpuAttestationPolicyConfigMap(ctx context.Context) (*corev1.ConfigMap, error) {
	policyRegoGPU, err := generateGpuAttestationPolicyRego(r.getTemplateManager(), r.trusteeVersion, string(r.trusteeConfig.Spec.Profile))
	if err != nil {
		return nil, err
	}

	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      r.getGpuAttestationPolicyConfigMapName(),
			Namespace: r.namespace,
			Labels:    standardLabels(r.trusteeConfig.Name, "attestation-policy-gpu", r.trusteeVersion),
		},
		Data: map[string]string{
			"default_gpu.rego": policyRegoGPU,
		},
	}

	err = ctrl.SetControllerReference(r.trusteeConfig, configMap, r.Scheme)
	if err != nil {
		return nil, err
	}

	return configMap, nil
}

// getCpuAttestationPolicyConfigMapName returns the name for the CPU attestation policy config map
func (r *TrusteeConfigReconciler) getCpuAttestationPolicyConfigMapName() string {
	return r.trusteeConfig.Name + "-attestation-policy-cpu"
}

// getGpuAttestationPolicyConfigMapName returns the name for the GPU attestation policy config map
func (r *TrusteeConfigReconciler) getGpuAttestationPolicyConfigMapName() string {
	return r.trusteeConfig.Name + "-attestation-policy-gpu"
}

// createOrUpdateAttestationPolicyConfigMap creates or updates the CPU attestation policy ConfigMap
func (r *TrusteeConfigReconciler) createOrUpdateAttestationPolicyConfigMap(ctx context.Context) error {
	configMapName := r.getCpuAttestationPolicyConfigMapName()
	found := &corev1.ConfigMap{}
	err := r.Get(ctx, client.ObjectKey{Namespace: r.namespace, Name: configMapName}, found)

	if err != nil && k8serrors.IsNotFound(err) {
		r.log.Info("Creating CPU attestation policy config map", "ConfigMap.Namespace", r.namespace, "ConfigMap.Name", configMapName)
		configMap, err := r.generateAttestationPolicyConfigMap(ctx)
		if err != nil {
			return err
		}
		return r.Create(ctx, configMap)
	} else if err != nil {
		return err
	}

	// ConfigMap already exists, preserve its content
	r.log.Info("CPU attestation policy config map already exists, preserving existing content", "ConfigMap.Namespace", r.namespace, "ConfigMap.Name", configMapName)
	return nil
}

// createOrUpdateGpuAttestationPolicyConfigMap creates or updates the GPU attestation policy ConfigMap
func (r *TrusteeConfigReconciler) createOrUpdateGpuAttestationPolicyConfigMap(ctx context.Context) error {
	configMapName := r.getGpuAttestationPolicyConfigMapName()
	found := &corev1.ConfigMap{}
	err := r.Get(ctx, client.ObjectKey{Namespace: r.namespace, Name: configMapName}, found)

	if err != nil && k8serrors.IsNotFound(err) {
		r.log.Info("Creating GPU attestation policy config map", "ConfigMap.Namespace", r.namespace, "ConfigMap.Name", configMapName)
		configMap, err := r.generateGpuAttestationPolicyConfigMap(ctx)
		if err != nil {
			return err
		}
		return r.Create(ctx, configMap)
	} else if err != nil {
		return err
	}

	// ConfigMap already exists, preserve its content
	r.log.Info("GPU attestation policy config map already exists, preserving existing content", "ConfigMap.Namespace", r.namespace, "ConfigMap.Name", configMapName)
	return nil
}
