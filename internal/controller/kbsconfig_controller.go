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
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	confidentialcontainersorgv1alpha1 "github.com/confidential-containers/trustee-operator/api/v1alpha1"
	"github.com/go-logr/logr"
)

// KbsConfigReconciler reconciles a KbsConfig object
type KbsConfigReconciler struct {
	client.Client
	Scheme          *runtime.Scheme
	Recorder        events.EventRecorder
	kbsConfig       *confidentialcontainersorgv1alpha1.KbsConfig
	templateManager *TemplateManager
	// pinnedKbsImage, when non-empty, forces the all-in-one KBS container to use
	// this exact image instead of resolving one. It is set per-reconcile when an
	// existing operand's image must be preserved (e.g. a legacy, unversioned
	// operand created before version selection, or an explicitly pinned version
	// whose templates are no longer bundled). User edits to the rest of the
	// KbsConfig still reconcile; only the image is held steady.
	pinnedKbsImage string
	log            logr.Logger
	// namespace holds the namespace of the KbsConfig currently being reconciled.
	// It is set per-reconcile from req.Namespace so the controller works in both
	// single- and multi-namespace watch modes.
	namespace string
	// WatchMode selects how many namespaces the operator reconciles:
	// WatchModeSingleNamespace (default) or WatchModeMultiNamespace.
	WatchMode string
	// WatchNamespace is the single namespace to watch when WatchMode is
	// WatchModeSingleNamespace. It is ignored in multi-namespace mode.
	WatchNamespace string
	// IsOpenShift toggles OpenShift-specific NetworkPolicy peers (openshift-dns
	// namespace, ingress router). It defaults to false, i.e. vanilla Kubernetes behavior.
	IsOpenShift bool
}

//+kubebuilder:rbac:groups=confidentialcontainers.org,resources=kbsconfigs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=confidentialcontainers.org,resources=kbsconfigs/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=confidentialcontainers.org,resources=kbsconfigs/finalizers,verbs=update
//+kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;update
//+kubebuilder:rbac:groups=core,resources=services,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=config.openshift.io,resources=proxies,verbs=get;list;watch
//+kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the KbsConfig object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.

// We log the error using log.Info, instead of calling log.Error to avoid dumping the logs with
// unnecessary stack details. We follow this pattern for all the logs in this code
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.14.1/pkg/reconcile
func (r *KbsConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	r.log.Info("Reconciling KbsConfig", "name", req.Name, "namespace", req.Namespace)

	// Reconcile against the namespace of the request so the controller handles
	// resources in any watched namespace, not just the operator's own.
	r.namespace = req.Namespace

	// Get the KbsConfig instance
	r.kbsConfig = &confidentialcontainersorgv1alpha1.KbsConfig{}
	err := r.Get(ctx, req.NamespacedName, r.kbsConfig)
	// If the KbsConfig instance is not found, then just return
	// and do nothing
	if err != nil && k8serrors.IsNotFound(err) {
		r.log.Info("KbsConfig not found")
		return ctrl.Result{}, nil
	}
	// If there is an error other than the KbsConfig instance not found,
	// then return with the error
	if err != nil {
		r.log.Info("Getting KbsConfig failed with error", "err", err)
		return ctrl.Result{}, err
	}

	// KbsConfig instance is found, so continue with rest of the processing

	// Check if the KbsConfig object is marked to be deleted, which is
	// indicated by the deletion timestamp being set.
	isKbsConfigMarkedToBeDeleted := r.kbsConfig.GetDeletionTimestamp() != nil
	if isKbsConfigMarkedToBeDeleted {
		if contains(r.kbsConfig.GetFinalizers(), KbsFinalizerName) {
			// Run finalization logic for kbsFinalizer. If the
			// finalization logic fails, don't remove the finalizer so
			// that we can retry during the next reconciliation.
			err := r.finalizeKbsConfig(ctx)
			if err != nil {
				r.log.Info("Error in finalizeKbsConfig", "err", err)
				return ctrl.Result{}, err
			}
		}
		// Remove kbsFinalizer. Once all finalizers have been
		// removed, the object will be deleted.
		r.log.Info("Removing kbsFinalizer")
		r.kbsConfig.SetFinalizers(remove(r.kbsConfig.GetFinalizers(), KbsFinalizerName))
		err := r.Update(ctx, r.kbsConfig)
		if err != nil {
			r.log.Info("Failed to update KbsConfig after removing kbsFinalizer", "err", err)
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// Create or update the NetworkPolicies that isolate the KBS operand pods
	err = r.deployOrUpdateKbsNetworkPolicies(ctx)
	if err != nil {
		r.log.Info("Error in creating/updating KBS network policies", "err", err)
		return ctrl.Result{}, err
	}

	// Create or update the KBS deployment
	created, err := r.deployOrUpdateKbsDeployment(ctx)
	if err != nil {
		r.log.Info("Error in creating/updating KBS deployment", "err", err)
		return ctrl.Result{}, err
	}
	// On a fresh creation the deployment replicas will not be ready yet; requeue
	// after a short delay so the status check reflects the actual pod state.
	if created {
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	// Create or update the KBS service
	err = r.deployOrUpdateKbsService(ctx)
	if err != nil {
		r.log.Info("Error in creating/updating KBS service", "err", err)
		return ctrl.Result{}, err
	}

	// Update KbsConfig status based on deployment readiness
	err = r.updateKbsConfigStatus(ctx)
	if err != nil {
		r.log.Info("Error updating KbsConfig status", "err", err)
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// finalizeKbsConfig deletes the KBS deployment
// Errors are logged by the callee and hence no error is logged in this method
func (r *KbsConfigReconciler) finalizeKbsConfig(ctx context.Context) error {
	// Delete the deployment
	r.log.Info("Deleting the KBS deployment")
	// Get the KbsDeploymentName deployment
	deployment := &appsv1.Deployment{}
	err := r.Get(ctx, client.ObjectKey{
		Namespace: r.namespace,
		Name:      KbsDeploymentName,
	}, deployment)
	if err != nil {
		// The Deployment may already be gone, e.g. deleted by owner-reference
		// garbage collection when the namespace is terminating. Treat that as
		// success so the finalizer can be removed; otherwise the KbsConfig (and
		// its namespace) would be stuck.
		if k8serrors.IsNotFound(err) {
			r.log.Info("KBS deployment already deleted; nothing to finalize")
			return nil
		}
		return err
	}
	err = r.Delete(ctx, deployment)
	if err != nil && !k8serrors.IsNotFound(err) {
		return err
	}
	return nil
}

// deployOrUpdateKbsService returns a new service for the KBS instance
// Errors are logged by the callee and hence no error is logged in this method
func (r *KbsConfigReconciler) deployOrUpdateKbsService(ctx context.Context) error {

	// Check if the service name kbs-service in r.namespace already exists
	// If it does, update the service
	// If it does not, create the service
	found := &corev1.Service{}

	err := r.Get(ctx, client.ObjectKey{
		Namespace: r.namespace,
		Name:      KbsServiceName,
	}, found)

	if err != nil && k8serrors.IsNotFound(err) {
		// Create the service
		r.log.Info("Creating a new service", "Service.Namespace", r.namespace, "Service.Name", KbsServiceName)
		service := r.newKbsService(ctx)
		// If service object is nil, return error
		if service == nil {
			// Create an return new error object
			return fmt.Errorf("failed to get KBS service definition")
		}
		err = r.Create(ctx, service)
		if err != nil {
			r.Recorder.Eventf(r.kbsConfig, nil, corev1.EventTypeWarning, "ServiceCreateFailed", "ServiceCreateFailed", err.Error())
			return err
		}
		// Service created successfully - return and requeue
		r.Recorder.Eventf(r.kbsConfig, nil, corev1.EventTypeNormal, "ServiceCreated", "ServiceCreated", "KBS service created successfully")
		return nil
	} else if err != nil {
		return err
	}

	// Service already exists, so update the service
	r.log.Info("Updating the service", "Service.Namespace", r.namespace, "Service.Name", KbsServiceName)
	service := r.newKbsService(ctx)
	// If service object is nil, return error
	if service == nil {
		return fmt.Errorf("failed to get KBS service definition")
	}
	err = r.Update(ctx, service)
	if err != nil {
		r.Recorder.Eventf(r.kbsConfig, nil, corev1.EventTypeWarning, "ServiceUpdateFailed", "ServiceUpdateFailed", err.Error())
		return err
	}
	// Service updated successfully - ret
	return nil
}

// newKbsService returns a new service for the KBS instance
// Errors are logged by the callee and hence no error is logged in this method
func (r *KbsConfigReconciler) newKbsService(ctx context.Context) *corev1.Service {
	// Get the service type from the KbsConfig instance
	serviceType := r.kbsConfig.Spec.KbsServiceType
	// if the service type is not provided, default to ClusterIP
	if serviceType == "" {
		serviceType = corev1.ServiceTypeClusterIP
	}

	// Create a new service
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: r.namespace,
			Name:      KbsServiceName,
			Labels:    standardLabels(r.kbsConfig.Name, "service", r.kbsConfig.Spec.TrusteeVersion),
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{
				"app": "kbs",
			},
			Type: serviceType,
			Ports: []corev1.ServicePort{
				{
					Name:       "kbs-port",
					Protocol:   corev1.ProtocolTCP,
					Port:       8080,
					TargetPort: intstr.FromInt(8080),
				},
			},
		},
	}
	// Set KbsConfig instance as the owner and controller
	err := ctrl.SetControllerReference(r.kbsConfig, service, r.Scheme)
	if err != nil {
		r.log.Info("Error in setting the controller reference for the KBS service", "err", err)
		return nil
	}
	return service
}

// deployOrUpdateKbsDeployment creates or updates the KBS deployment.
// Returns (created, error) where created is true when a new deployment was just made.
// Errors are logged by the callee and hence no error is logged in this method
func (r *KbsConfigReconciler) deployOrUpdateKbsDeployment(ctx context.Context) (bool, error) {

	// Reset any image pin from a previous reconcile; it is recomputed below for
	// the current Deployment.
	r.pinnedKbsImage = ""

	// Check if the deployment name kbs-deployment in r.namespace already exists
	// If it does, update the deployment
	// If it does not, create the deployment
	found := &appsv1.Deployment{}

	err := r.Get(ctx, client.ObjectKey{
		Namespace: r.namespace,
		Name:      KbsDeploymentName,
	}, found)

	if err != nil && k8serrors.IsNotFound(err) {
		// An explicit trusteeVersion must resolve before a new operand can be
		// created. Do not silently fall back to KBS_IMAGE_NAME or :latest when
		// the pinned version is not bundled with this operator release.
		if _, pinned, err := r.pinnedVersionMetadata(); pinned && err != nil {
			r.Recorder.Eventf(r.kbsConfig, nil, corev1.EventTypeWarning,
				"TrusteeVersionUnavailable", "TrusteeVersionUnavailable",
				"Trustee version %q is not bundled with this operator release", r.kbsConfig.Spec.TrusteeVersion)
			return false, fmt.Errorf("cannot create trustee deployment: %w", err)
		}

		// Create the deployment
		r.log.Info("Creating a new deployment", "Deployment.Namespace", r.namespace, "Deployment.Name", KbsDeploymentName)
		deployment, err := r.newKbsDeployment(ctx)
		if err != nil {
			return false, err
		}
		err = r.Create(ctx, deployment)
		if err != nil {
			r.Recorder.Eventf(r.kbsConfig, nil, corev1.EventTypeWarning, "DeploymentCreateFailed", "DeploymentCreateFailed", err.Error())
			return false, err
		}
		// Deployment created successfully
		r.log.Info("Created a new deployment", "Deployment.Namespace", r.namespace, "Deployment.Name", KbsDeploymentName)
		r.Recorder.Eventf(r.kbsConfig, nil, corev1.EventTypeNormal, "DeploymentCreated", "DeploymentCreated", "Trustee deployment created successfully")
		// Add the kbsFinalizer to the KbsConfig if it doesn't already exist
		return true, r.addKbsConfigFinalizer(ctx)
	} else if err != nil {
		// Unknown error
		return false, err
	}

	// Determine whether the operand image must be held steady for this existing
	// Deployment. The image is pinned (preserved) in two cases, but the rest of
	// the KbsConfig still reconciles so user edits (replicas, env, config, etc.)
	// roll out normally:
	//
	//   - Legacy/unversioned operand: a KbsConfig with no trusteeVersion whose
	//     Deployment predates version selection (no marker annotation). An
	//     operator upgrade must not change its image.
	//   - Pinned-but-unavailable version: an explicit trusteeVersion whose
	//     templates/version.json are no longer bundled with this operator
	//     release. The pinned image must survive the upgrade.
	//
	// Deployments created by a version-aware operator carry a marker annotation
	// even when no version is selected, so brand-new unversioned configurations
	// are not treated as legacy.
	preserveImage, reason := r.shouldPreserveOperandImage(found)
	r.pinnedKbsImage = ""
	if preserveImage {
		r.pinnedKbsImage = existingKbsImage(found)
		r.log.Info("Preserving the existing operand image while reconciling other KbsConfig changes",
			"Deployment.Namespace", r.namespace, "Deployment.Name", KbsDeploymentName,
			"pinnedImage", r.pinnedKbsImage, "reason", reason)
		if reason == preserveReasonVersionUnavailable {
			r.Recorder.Eventf(r.kbsConfig, nil, corev1.EventTypeWarning,
				"TrusteeVersionUnavailable", "TrusteeVersionUnavailable",
				"Trustee version %q is not bundled with this operator release; preserving the existing operand image", r.kbsConfig.Spec.TrusteeVersion)
		}

		// Durably record a legacy operand so later reconciles and races never
		// flip it to version-managed (e.g. after the Deployment gets the
		// version-selection marker).
		if reason == preserveReasonLegacy {
			if err := r.stampKbsConfigLegacyAnnotation(ctx); err != nil {
				return false, err
			}
		}

		// If there is no resolvable existing image to pin to, leave the
		// Deployment untouched rather than risk rolling to a different image.
		if r.pinnedKbsImage == "" {
			r.log.Info("Cannot determine the existing operand image to preserve; leaving the deployment untouched",
				"Deployment.Namespace", r.namespace, "Deployment.Name", KbsDeploymentName)
			return false, r.addKbsConfigFinalizer(ctx)
		}
	}

	// Update the found deployment and write the result back if there are any changes
	updated, err := r.updateKbsDeployment(ctx, found)
	if err != nil {
		r.Recorder.Eventf(r.kbsConfig, nil, corev1.EventTypeWarning, "DeploymentUpdateFailed", "DeploymentUpdateFailed", err.Error())
		return false, err
	}
	if updated {
		r.log.Info("Updated Deployment", "Deployment.Namespace", r.namespace, "Deployment.Name", KbsDeploymentName)
		r.Recorder.Eventf(r.kbsConfig, nil, corev1.EventTypeNormal, "DeploymentUpdated", "DeploymentUpdated", "Trustee deployment updated successfully")
	}

	return false, nil
}

func (r *KbsConfigReconciler) addKbsConfigFinalizer(ctx context.Context) error {
	if !contains(r.kbsConfig.GetFinalizers(), KbsFinalizerName) {
		r.log.Info("Adding kbsFinalizer to KbsConfig")
		r.kbsConfig.SetFinalizers(append(r.kbsConfig.GetFinalizers(), KbsFinalizerName))
		err := r.Update(ctx, r.kbsConfig)
		if err != nil {
			return err
		}
	}
	return nil
}

// newKbsDeployment returns a new deployment for the KBS instance
func (r *KbsConfigReconciler) newKbsDeployment(ctx context.Context) (*appsv1.Deployment, error) {
	// Refuse to build a deployment for an explicitly pinned version whose
	// templates/version.json are not bundled with this operator release, unless
	// the caller has pinned the image to preserve (updating an existing
	// Deployment). For a brand-new deployment there is no image to preserve, so
	// surface the error instead of falling back to another image.
	if r.pinnedKbsImage == "" {
		if _, pinned, err := r.pinnedVersionMetadata(); pinned && err != nil {
			return nil, err
		}
	}

	// Set replica count
	replicas := int32(1)
	if r.kbsConfig.Spec.KbsDeploymentSpec.Replicas != nil {
		replicas = *r.kbsConfig.Spec.KbsDeploymentSpec.Replicas
	}

	// Set rolling update strategy
	rollingUpdate := &appsv1.RollingUpdateDeployment{
		MaxUnavailable: &intstr.IntOrString{
			Type:   intstr.Int,
			IntVal: 1,
		},
	}
	// Set labels
	labels := map[string]string{
		"app": "kbs",
	}

	// deployment type defaulted to microservices
	kbsDeploymentType := r.kbsConfig.Spec.KbsDeploymentType
	if kbsDeploymentType == "" {
		kbsDeploymentType = confidentialcontainersorgv1alpha1.DeploymentTypeMicroservices
	}

	var volumes []corev1.Volume
	var kbsVM []corev1.VolumeMount
	var asVM []corev1.VolumeMount
	var rvpsVM []corev1.VolumeMount

	// kbs-config
	volume, err := r.createConfigMapVolume(ctx, "kbs-config", r.kbsConfig.Spec.KbsConfigMapName)
	if err != nil {
		return nil, err
	}
	volumeMount := createVolumeMount(volume.Name, filepath.Join(kbsDefaultConfigPath, volume.Name))
	volumes = append(volumes, *volume)
	kbsVM = append(kbsVM, volumeMount)

	// base storage directory - create empty writable directory for session storage
	volume, err = r.createEmptyDirVolume(baseStorageDirVolume)
	if err != nil {
		return nil, err
	}
	volumes = append(volumes, *volume)
	volumeMount = createVolumeMount(volume.Name, baseStoragePath)
	kbsVM = append(kbsVM, volumeMount)

	// attestation policy directory - create empty writable directory
	volume, err = r.createEmptyDirVolume("attestation-policy-dir")
	if err != nil {
		return nil, err
	}
	volumes = append(volumes, *volume)
	volumeMount = createVolumeMount(volume.Name, attestationPolicyPath)
	if r.kbsConfig.Spec.KbsDeploymentType == confidentialcontainersorgv1alpha1.DeploymentTypeAllInOne {
		kbsVM = append(kbsVM, volumeMount)
	} else {
		asVM = append(asVM, volumeMount)
	}

	// attestation policy
	if r.kbsConfig.Spec.KbsAttestationPolicyConfigMapName != "" {
		volume, err = r.createConfigMapVolume(ctx, "attestation-policy", r.kbsConfig.Spec.KbsAttestationPolicyConfigMapName)
		if err != nil {
			return nil, err
		}
		// attestation policy file is "/opt/confidential-containers/storage/attestation_service_policy/default_cpu.rego"
		volumeMount = createVolumeMountWithSubpath(volume.Name, filepath.Join(attestationPolicyPath, defaultAttestationCpuPolicy), defaultAttestationCpuPolicy)
		volumes = append(volumes, *volume)
		if r.kbsConfig.Spec.KbsDeploymentType == confidentialcontainersorgv1alpha1.DeploymentTypeAllInOne {
			kbsVM = append(kbsVM, volumeMount)
		} else {
			asVM = append(asVM, volumeMount)
		}
	}

	// GPU attestation policy
	if r.kbsConfig.Spec.KbsGpuAttestationPolicyConfigMapName != "" {
		volume, err = r.createConfigMapVolume(ctx, "attestation-policy-gpu", r.kbsConfig.Spec.KbsGpuAttestationPolicyConfigMapName)
		if err != nil {
			return nil, err
		}
		// GPU attestation policy file is "/opt/confidential-containers/storage/attestation_service_policy/default_gpu.rego"
		volumeMount = createVolumeMountWithSubpath(volume.Name, filepath.Join(attestationPolicyPath, defaultAttestationGpuPolicy), defaultAttestationGpuPolicy)
		volumes = append(volumes, *volume)
		if r.kbsConfig.Spec.KbsDeploymentType == confidentialcontainersorgv1alpha1.DeploymentTypeAllInOne {
			kbsVM = append(kbsVM, volumeMount)
		} else {
			asVM = append(asVM, volumeMount)
		}
	}

	// resource policy directory - create empty writable directory
	volume, err = r.createEmptyDirVolume(resourcePolicyDirVolume)
	if err != nil {
		return nil, err
	}
	volumes = append(volumes, *volume)
	volumeMount = createVolumeMount(volume.Name, kbsStoragePath)
	kbsVM = append(kbsVM, volumeMount)

	// resource policy
	if r.kbsConfig.Spec.KbsResourcePolicyConfigMapName != "" {
		volume, err = r.createConfigMapVolume(ctx, "resource-policy", r.kbsConfig.Spec.KbsResourcePolicyConfigMapName)
		if err != nil {
			return nil, err
		}
		volumeMount = createVolumeMountWithSubpath(volume.Name, filepath.Join(kbsStoragePath, resourcePolicyFilename), resourcePolicyFilename)
		volumes = append(volumes, *volume)
		kbsVM = append(kbsVM, volumeMount)
	}

	// IBMSE specific configuration
	if r.kbsConfig.Spec.IbmSEConfigSpec.CertStorePvc != "" {
		volume, err := r.createPVCVolume(ctx, r.kbsConfig.Spec.IbmSEConfigSpec.CertStorePvc)
		if err != nil {
			return nil, err
		}
		volumeMount = createVolumeMount(volume.Name, ibmSePath)
		volumes = append(volumes, *volume)
		kbsVM = append(kbsVM, volumeMount)
	}

	// auth-secret
	volume, err = r.createSecretVolume(ctx, "auth-secret", r.kbsConfig.Spec.KbsAuthSecretName)
	if err != nil {
		return nil, err
	}
	volumes = append(volumes, *volume)
	volumeMount = createVolumeMount(volume.Name, filepath.Join(kbsDefaultConfigPath, volume.Name))
	kbsVM = append(kbsVM, volumeMount)

	// Mount local directories into secrets
	for _, certCacheEntry := range r.kbsConfig.Spec.KbsLocalCertCacheSpec.Secrets {
		volume, err = r.createSecretVolume(ctx, certCacheEntry.SecretName, certCacheEntry.SecretName)
		if err != nil {
			return nil, err
		}
		volumes = append(volumes, *volume)
		if certCacheEntry.MountPath == "" {
			certCacheEntry.MountPath = kbsDefaultLocalCacheDir
		}
		volumeMount = createVolumeMount(volume.Name, certCacheEntry.MountPath)
		kbsVM = append(kbsVM, volumeMount)
	}

	// https
	// TBD: Make https as must going forward
	if r.isHttpsConfigPresent() {
		volume, err = r.createSecretVolume(ctx, "https-key", r.kbsConfig.Spec.KbsHttpsKeySecretName)
		if err != nil {
			return nil, err
		}
		volumes = append(volumes, *volume)
		volumeMount = createVolumeMount(volume.Name, filepath.Join(kbsDefaultConfigPath, volume.Name))
		kbsVM = append(kbsVM, volumeMount)

		volume, err = r.createSecretVolume(ctx, "https-cert", r.kbsConfig.Spec.KbsHttpsCertSecretName)
		if err != nil {
			return nil, err
		}
		volumes = append(volumes, *volume)
		volumeMount = createVolumeMount(volume.Name, filepath.Join(kbsDefaultConfigPath, volume.Name))
		kbsVM = append(kbsVM, volumeMount)
	}

	// attestation token
	if r.isAttestationConfigPresent() {
		volume, err = r.createSecretVolume(ctx, "attestation-key", r.kbsConfig.Spec.KbsAttestationKeySecretName)
		if err != nil {
			return nil, err
		}
		volumes = append(volumes, *volume)
		volumeMount = createVolumeMount(volume.Name, filepath.Join(kbsDefaultConfigPath, volume.Name))
		kbsVM = append(kbsVM, volumeMount)

		volume, err = r.createSecretVolume(ctx, "attestation-cert", r.kbsConfig.Spec.KbsAttestationCertSecretName)
		if err != nil {
			return nil, err
		}
		volumes = append(volumes, *volume)
		volumeMount = createVolumeMount(volume.Name, filepath.Join(kbsDefaultConfigPath, volume.Name))
		kbsVM = append(kbsVM, volumeMount)
	}

	// repository directory - create empty writable directory for KBS resources
	// This must exist before secret-converter tries to write to it
	volume, err = r.createEmptyDirVolume(repositoryDir)
	if err != nil {
		return nil, err
	}
	volumes = append(volumes, *volume)
	volumeMount = createVolumeMount(volume.Name, RepositoryPath)
	kbsVM = append(kbsVM, volumeMount)

	// kbs secret resources
	// Mount secrets to /tmp/kbs-secrets/<secret-name> temporarily
	// The secret-converter init container will copy them to the final location
	kbsSecretVolumes, err := r.createKbsSecretResourcesVolume(ctx)
	if err != nil {
		return nil, err
	}
	volumes = append(volumes, kbsSecretVolumes...)
	var secretConverterVM []corev1.VolumeMount
	for _, vol := range kbsSecretVolumes {
		// Mount to temporary location for secret-converter to read
		volumeMount = createVolumeMount(vol.Name, filepath.Join(KbsSecretsMountPath, vol.Name))
		secretConverterVM = append(secretConverterVM, volumeMount)
	}

	// rvps directory - create empty writable directory for RVPS storage
	volume, err = r.createEmptyDirVolume("rvps-dir")
	if err != nil {
		return nil, err
	}
	volumes = append(volumes, *volume)
	volumeMount = createVolumeMount(volume.Name, rvpsReferenceValuesPath)

	// For the DeploymentTypeAllInOne case, mount the rvps directory in kbs
	if r.kbsConfig.Spec.KbsDeploymentType == confidentialcontainersorgv1alpha1.DeploymentTypeAllInOne {
		kbsVM = append(kbsVM, volumeMount)
	} else {
		rvpsVM = append(rvpsVM, volumeMount)
	}

	// reference-values from ConfigMap (if provided, mount as a file into the rvps directory)
	if r.kbsConfig.Spec.KbsRvpsRefValuesConfigMapName != "" {
		volume, err = r.createConfigMapVolume(ctx, "reference-values", r.kbsConfig.Spec.KbsRvpsRefValuesConfigMapName)
		if err != nil {
			return nil, err
		}
		// Mount the reference_value file from ConfigMap into the rvps directory with subpath
		volumeMount = createVolumeMountWithSubpath(volume.Name, filepath.Join(rvpsReferenceValuesPath, "reference_value"), "reference_value")
		volumes = append(volumes, *volume)
		if r.kbsConfig.Spec.KbsDeploymentType == confidentialcontainersorgv1alpha1.DeploymentTypeAllInOne {
			kbsVM = append(kbsVM, volumeMount)
		} else {
			rvpsVM = append(rvpsVM, volumeMount)
		}
	}

	if r.kbsConfig.Spec.KbsDeploymentType == confidentialcontainersorgv1alpha1.DeploymentTypeMicroservices {

		// as-config
		volume, err = r.createConfigMapVolume(ctx, "as-config", r.kbsConfig.Spec.KbsAsConfigMapName)
		if err != nil {
			return nil, err
		}
		volumes = append(volumes, *volume)
		volumeMount = createVolumeMount(volume.Name, filepath.Join(asDefaultConfigPath, volume.Name))
		asVM = append(asVM, volumeMount)

		// rvps-config
		volume, err = r.createConfigMapVolume(ctx, "rvps-config", r.kbsConfig.Spec.KbsRvpsConfigMapName)
		if err != nil {
			return nil, err
		}
		volumes = append(volumes, *volume)
		volumeMount = createVolumeMount(volume.Name, filepath.Join(rvpsDefaultConfigPath, volume.Name))
		rvpsVM = append(rvpsVM, volumeMount)
	}

	securityContext := createSecurityContext()
	env := buildEnvVars(r, ctx)
	containers := []corev1.Container{r.buildKbsContainer(kbsVM, securityContext, env, kbsDeploymentType)}

	if kbsDeploymentType == confidentialcontainersorgv1alpha1.DeploymentTypeMicroservices {
		// build AS container
		containers = append(containers, r.buildAsContainer(asVM, securityContext, env))
		// build RVPS container
		containers = append(containers, r.buildRvpsContainer(rvpsVM, securityContext, env))
	}

	// Build the secret converter init container (fails fast if OPERATOR_IMAGE_NAME is not set)
	// Pass both the confidential-containers volume (for writing) and secret volumes (for reading)
	allSecretConverterVM := append([]corev1.VolumeMount{}, kbsVM...)
	allSecretConverterVM = append(allSecretConverterVM, secretConverterVM...)
	secretConverterContainer, err := r.buildSecretConverterInitContainer(allSecretConverterVM)
	if err != nil {
		return nil, err
	}

	// Create the deployment. The pod selector (labels) is kept minimal and
	// stable ("app: kbs") because selectors are immutable; the version label is
	// added only to the Deployment's own metadata.
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      KbsDeploymentName,
			Namespace: r.namespace,
			Labels:    standardLabels(r.kbsConfig.Name, "deployment", r.kbsConfig.Spec.TrusteeVersion),
			// Mark deployments created by a version-aware operator. Upgrade
			// reconciliation uses this to distinguish them from operands that
			// predate trusteeVersion and must be left untouched.
			Annotations: map[string]string{
				KbsDeploymentVersionSelectionAnnotation: "true",
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: labels,
			},
			Strategy: appsv1.DeploymentStrategy{
				RollingUpdate: rollingUpdate,
				Type:          appsv1.RollingUpdateDeploymentStrategyType,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      labels,
					Annotations: r.getVersionAnnotations(ctx),
				},
				// Add the KBS container
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						secretConverterContainer,
					},
					Containers: containers,
					// Add volumes
					Volumes: volumes,
				},
			},
		},
	}
	// Set KbsConfig instance as the owner and controller
	err = ctrl.SetControllerReference(r.kbsConfig, deployment, r.Scheme)
	if err != nil {
		return nil, err
	}
	return deployment, nil
}

func pointer[T any](d T) *T {
	return &d
}

func createSecurityContext() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: pointer(false),
		Capabilities: &corev1.Capabilities{
			Drop: []corev1.Capability{
				"ALL"},
		},
		SeccompProfile: &corev1.SeccompProfile{
			Type: corev1.SeccompProfileTypeRuntimeDefault,
		},
	}
}

func (r *KbsConfigReconciler) buildAsContainer(volumeMounts []corev1.VolumeMount, securityContext *corev1.SecurityContext, env []corev1.EnvVar) corev1.Container {
	asImageName := os.Getenv("AS_IMAGE_NAME")
	if asImageName == "" {
		asImageName = DefaultAsImageName
	}

	// command array for the Attestation Server container
	asCommand := []string{
		"/usr/local/bin/grpc-as",
		"--socket",
		"0.0.0.0:50004",
		"--config-file",
		"/etc/as-config/as-config.json",
	}

	return corev1.Container{
		Name:  "as",
		Image: asImageName,
		Ports: []corev1.ContainerPort{
			{
				ContainerPort: 50004,
				Name:          "as",
			},
		},
		// Add command to start AS
		Command:         asCommand,
		SecurityContext: securityContext,
		// Add volume mount for config
		VolumeMounts: volumeMounts,
		Env:          env,
	}
}

func (r *KbsConfigReconciler) buildRvpsContainer(volumeMounts []corev1.VolumeMount, securityContext *corev1.SecurityContext, env []corev1.EnvVar) corev1.Container {
	rvpsImageName := os.Getenv("RVPS_IMAGE_NAME")
	if rvpsImageName == "" {
		rvpsImageName = DefaultRvpsImageName
	}

	// command array for the RVPS container
	rvpsCommand := []string{
		"/usr/local/bin/rvps",
		"-c",
		"/etc/rvps-config/rvps-config.json",
	}

	return corev1.Container{
		Name:  "rvps",
		Image: rvpsImageName,
		Ports: []corev1.ContainerPort{
			{
				ContainerPort: 50003,
				Name:          "rvps",
			},
		},
		// Add command to start RVPS
		Command:         rvpsCommand,
		SecurityContext: securityContext,
		// Add volume mount for config
		VolumeMounts: volumeMounts,
		Env:          env,
	}
}

func (r *KbsConfigReconciler) buildSecretConverterInitContainer(volumeMounts []corev1.VolumeMount) (corev1.Container, error) {
	// Converts directory-mounted secrets to flat files with escaped slashes
	// This is needed because kvstorage backend expects flat files like "default\x2Fkbsres1\x2Fkey1"
	// but Kubernetes mounts secrets as directories like "default/kbsres1/key1"
	operatorImageName := os.Getenv("OPERATOR_IMAGE_NAME")
	if operatorImageName == "" {
		return corev1.Container{}, fmt.Errorf("OPERATOR_IMAGE_NAME environment variable must be set (required for secret-converter init container)")
	}

	return corev1.Container{
		Name:  "secret-converter",
		Image: operatorImageName,
		Command: []string{
			"/secret-converter",
		},
		VolumeMounts: volumeMounts,
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: pointer(false),
			Capabilities: &corev1.Capabilities{
				Drop: []corev1.Capability{"ALL"},
			},
			// Run as non-root for OpenShift compatibility
			// Secrets are mounted to /tmp which is writable by any user
			// Output is written to emptyDir volume which is also writable
			RunAsNonRoot: pointer(true),
			SeccompProfile: &corev1.SeccompProfile{
				Type: corev1.SeccompProfileTypeRuntimeDefault,
			},
		},
	}, nil
}

// getTemplateManager returns the reconciler's template manager, creating it with
// the default base path if it has not been initialized yet.
func (r *KbsConfigReconciler) getTemplateManager() *TemplateManager {
	if r.templateManager == nil {
		r.templateManager = NewTemplateManager("")
	}

	return r.templateManager
}

// pinnedVersionMetadata returns the metadata for an explicitly selected
// trustee version. The bool reports whether a version was explicitly selected
// on the KbsConfig. The error is non-nil when a version was selected but its
// templates or version.json are not bundled with this operator release.
func (r *KbsConfigReconciler) pinnedVersionMetadata() (*VersionMetadata, bool, error) {
	version := r.kbsConfig.Spec.TrusteeVersion
	if version == "" {
		return nil, false, nil
	}

	metadata, err := r.getTemplateManager().GetVersionMetadata(version)
	if err != nil {
		return nil, true, err
	}

	return metadata, true, nil
}

// resolveTrusteeImage returns the operand image from the version.json of the
// trustee version selected on the KbsConfig. An unset version resolves through
// the "default" symlink. It returns an empty string if the version cannot be
// resolved. Callers must not fall back to a different image when an explicit
// version was requested; see deployOrUpdateKbsDeployment.
func (r *KbsConfigReconciler) resolveTrusteeImage() string {
	version := r.kbsConfig.Spec.TrusteeVersion

	metadata, err := r.getTemplateManager().GetVersionMetadata(version)
	if err != nil {
		r.log.Error(err, "Failed to resolve trustee image from version metadata",
			"trusteeVersion", version)
		return ""
	}

	return metadata.TrusteeImage
}

// preserveReason explains why an existing operand image is held steady.
type preserveReason string

const (
	preserveReasonNone               preserveReason = ""
	preserveReasonLegacy             preserveReason = "legacy-operand"
	preserveReasonVersionUnavailable preserveReason = "pinned-version-unavailable"
)

// shouldPreserveOperandImage reports whether the image of an existing operand
// Deployment must be held steady, and why. The rest of the KbsConfig still
// reconciles; only the image is pinned. This returns true when:
//
//   - the KbsConfig has no trusteeVersion and the Deployment predates version
//     selection (no marker annotation): a legacy operand that an operator
//     upgrade must not re-image; or
//   - the KbsConfig pins an explicit trusteeVersion whose templates/version.json
//     are no longer bundled with this operator release.
func (r *KbsConfigReconciler) shouldPreserveOperandImage(found *appsv1.Deployment) (bool, preserveReason) {
	if r.kbsConfig.Spec.TrusteeVersion == "" {
		// Sticky: once a KbsConfig is known to back a legacy operand, always
		// preserve its image regardless of the Deployment marker. This is immune
		// to reconcile races that could add the marker and flip the operand to
		// version-managed.
		if r.kbsConfig.Annotations[LegacyOperandAnnotation] == "true" {
			return true, preserveReasonLegacy
		}
		if _, versionAware := found.Annotations[KbsDeploymentVersionSelectionAnnotation]; !versionAware {
			return true, preserveReasonLegacy
		}
		return false, preserveReasonNone
	}

	if _, pinned, err := r.pinnedVersionMetadata(); pinned && err != nil {
		return true, preserveReasonVersionUnavailable
	}

	return false, preserveReasonNone
}

// stampKbsConfigLegacyAnnotation durably records that this KbsConfig backs a
// legacy operand, making the preserve-image decision sticky.
func (r *KbsConfigReconciler) stampKbsConfigLegacyAnnotation(ctx context.Context) error {
	if r.kbsConfig.Annotations[LegacyOperandAnnotation] == "true" {
		return nil
	}
	if r.kbsConfig.Annotations == nil {
		r.kbsConfig.Annotations = make(map[string]string)
	}
	r.kbsConfig.Annotations[LegacyOperandAnnotation] = "true"
	r.log.Info("Marking KbsConfig as legacy to preserve the existing operand image across reconciles and upgrades",
		"KbsConfig.Namespace", r.namespace, "KbsConfig.Name", r.kbsConfig.Name)
	return r.Update(ctx, r.kbsConfig)
}

// existingKbsImage returns the image of the "kbs" container in an existing
// Deployment, or "" if it cannot be found. It is used to pin the operand image
// when an existing Deployment must keep running its current image.
func existingKbsImage(deployment *appsv1.Deployment) string {
	for _, c := range deployment.Spec.Template.Spec.Containers {
		if c.Name == "kbs" {
			return c.Image
		}
	}
	return ""
}

func (r *KbsConfigReconciler) buildKbsContainer(volumeMounts []corev1.VolumeMount,
	securityContext *corev1.SecurityContext, env []corev1.EnvVar,
	kbsDeploymentType confidentialcontainersorgv1alpha1.DeploymentType) corev1.Container {
	var imageName string
	if kbsDeploymentType == confidentialcontainersorgv1alpha1.DeploymentTypeAllInOne {
		// Image selection precedence (AllInOne only):
		//  0. pinnedKbsImage, when set, preserves the image of an existing
		//     operand (legacy/unversioned, or a pinned version whose templates
		//     are gone). This holds the image steady while still allowing the
		//     rest of the KbsConfig to reconcile.
		//  1. trusteeImage from version.json when a trusteeVersion is selected
		//     (explicit versions, including "default", are authoritative and
		//     must not be overridden by the operator-wide KBS_IMAGE_NAME)
		//  2. KBS_IMAGE_NAME env var (operator-level override for dev/airgap
		//     when no version is selected)
		//  3. trusteeImage from the default version.json
		//  4. DefaultKbsImageName (hardcoded last-resort fallback)
		switch {
		case r.pinnedKbsImage != "":
			imageName = r.pinnedKbsImage
		case r.kbsConfig.Spec.TrusteeVersion != "":
			imageName = r.resolveTrusteeImage()
		default:
			imageName = os.Getenv("KBS_IMAGE_NAME")
			if imageName == "" {
				imageName = r.resolveTrusteeImage()
			}
		}
	} else {
		// The bundled version metadata only describes the all-in-one operand
		// image. Microservices images are supplied by the operator through
		// KBS_IMAGE_NAME_MICROSERVICES, AS_IMAGE_NAME, and RVPS_IMAGE_NAME.
		imageName = os.Getenv("KBS_IMAGE_NAME_MICROSERVICES")
	}
	if imageName == "" {
		imageName = DefaultKbsImageName
	}

	// command array for the KBS container
	command := []string{
		"/usr/local/bin/kbs",
		"--config-file",
		"/etc/kbs-config/kbs-config.toml",
	}

	probeScheme := corev1.URISchemeHTTP
	if r.isHttpsConfigPresent() {
		probeScheme = corev1.URISchemeHTTPS
	}

	healthProbe := &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{
				Path:   "/healthz",
				Port:   intstr.FromInt32(8080),
				Scheme: probeScheme,
			},
		},
		InitialDelaySeconds: 5,
		PeriodSeconds:       10,
		TimeoutSeconds:      5,
		FailureThreshold:    3,
	}

	livenessProbe := &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{
				Path:   "/healthz",
				Port:   intstr.FromInt32(8080),
				Scheme: probeScheme,
			},
		},
		InitialDelaySeconds: 15,
		PeriodSeconds:       30,
		TimeoutSeconds:      5,
		FailureThreshold:    3,
	}

	return corev1.Container{
		Name:  "kbs",
		Image: imageName,
		Ports: []corev1.ContainerPort{
			{
				ContainerPort: 8080,
				Name:          "kbs",
			},
		},
		// Add command to start KBS
		Command:         command,
		SecurityContext: securityContext,
		// Add volume mount for KBS config
		VolumeMounts:   volumeMounts,
		Env:            env,
		ReadinessProbe: healthProbe,
		LivenessProbe:  livenessProbe,
	}
}

// getClusterProxyEnvVars retrieves cluster-wide proxy settings from OpenShift
func (r *KbsConfigReconciler) getClusterProxyEnvVars(ctx context.Context) map[string]string {
	proxyEnvVars := make(map[string]string)

	// Try to get the cluster-wide proxy configuration (OpenShift-specific)
	proxy := &configv1.Proxy{}
	err := r.Get(ctx, client.ObjectKey{Name: "cluster"}, proxy)
	if err != nil {
		// If we can't get the proxy config (e.g., not on OpenShift or doesn't exist),
		// just log and return empty map
		r.log.Info("Could not retrieve cluster proxy configuration, skipping proxy auto-configuration", "error", err)
		return proxyEnvVars
	}

	// Set proxy environment variables if they are configured
	if proxy.Spec.HTTPProxy != "" {
		proxyEnvVars["HTTP_PROXY"] = proxy.Spec.HTTPProxy
		proxyEnvVars["http_proxy"] = proxy.Spec.HTTPProxy
	}

	if proxy.Spec.HTTPSProxy != "" {
		proxyEnvVars["HTTPS_PROXY"] = proxy.Spec.HTTPSProxy
		proxyEnvVars["https_proxy"] = proxy.Spec.HTTPSProxy
	}

	if proxy.Spec.NoProxy != "" {
		proxyEnvVars["NO_PROXY"] = proxy.Spec.NoProxy
		proxyEnvVars["no_proxy"] = proxy.Spec.NoProxy
	}

	if len(proxyEnvVars) > 0 {
		r.log.Info("Auto-configured cluster proxy settings for trustee deployment")
	}

	return proxyEnvVars
}

func buildEnvVars(r *KbsConfigReconciler, ctx context.Context) []corev1.EnvVar {
	env := make([]corev1.EnvVar, 0)

	// First, get cluster-wide proxy settings
	clusterProxyEnvVars := r.getClusterProxyEnvVars(ctx)

	// Start with cluster proxy settings
	envVarsMap := make(map[string]string)
	for k, v := range clusterProxyEnvVars {
		envVarsMap[k] = v
	}

	// User-specified KbsEnvVars override cluster proxy settings
	if r.kbsConfig.Spec.KbsEnvVars != nil {
		for k, v := range r.kbsConfig.Spec.KbsEnvVars {
			envVarsMap[k] = v
		}
	}

	// Convert map to array with stable ordering
	for k, v := range envVarsMap {
		env = append(env, corev1.EnvVar{Name: k, Value: v})
	}
	sort.Slice(env, func(i, j int) bool {
		return env[i].Name < env[j].Name
	})

	return env
}

func (r *KbsConfigReconciler) isHttpsConfigPresent() bool {
	if r.kbsConfig.Spec.KbsHttpsKeySecretName != "" && r.kbsConfig.Spec.KbsHttpsCertSecretName != "" {
		return true
	}
	return false
}

func (r *KbsConfigReconciler) isAttestationConfigPresent() bool {
	if r.kbsConfig.Spec.KbsAttestationKeySecretName != "" && r.kbsConfig.Spec.KbsAttestationCertSecretName != "" {
		return true
	}
	return false
}

// getVersionAnnotations collects ResourceVersions of all mounted ConfigMaps
// and Secrets whose contents are materialized into the KBS pod at startup, and returns
// them as pod template annotations. When any of these objects changes, Kubernetes
// increments its ResourceVersion, which updates the annotation and triggers a rolling
// restart of the KBS pods.
//
// This ensures KBS pods automatically restart when ANY configuration changes:
// - Trustee configuration (KbsConfigMapName)
// - Attestation policies (KbsAttestationPolicyConfigMapName, KbsGpuAttestationPolicyConfigMapName)
// - Reference values (KbsRvpsRefValuesConfigMapName)
// - Resource policies (KbsResourcePolicyConfigMapName)
// - Secret resources (KbsSecretResources)
//
// Secret resources need explicit tracking because they are not mounted live into the
// KBS container: the secret-converter init container copies their contents into an
// emptyDir once at pod startup. Without tracking their ResourceVersion, updating the
// contents of an already-referenced secret would leave the pod template unchanged and
// never roll out the new values.
func (r *KbsConfigReconciler) getVersionAnnotations(ctx context.Context) map[string]string {
	annotations := make(map[string]string)

	// List of all ConfigMaps that Trustee mounts
	// These must match the ConfigMaps used in newKbsDeployment()
	configMapNames := []string{
		r.kbsConfig.Spec.KbsConfigMapName,
		r.kbsConfig.Spec.KbsRvpsRefValuesConfigMapName,
		r.kbsConfig.Spec.KbsAttestationPolicyConfigMapName,
		r.kbsConfig.Spec.KbsGpuAttestationPolicyConfigMapName,
		r.kbsConfig.Spec.KbsResourcePolicyConfigMapName,
	}

	var versions []string
	for _, cmName := range configMapNames {
		// Skip empty ConfigMap names (optional ConfigMaps)
		if cmName == "" {
			continue
		}

		// Fetch the ConfigMap to get its ResourceVersion
		configMap := &corev1.ConfigMap{}
		err := r.Get(ctx, client.ObjectKey{Namespace: r.namespace, Name: cmName}, configMap)
		if err != nil {
			// If ConfigMap doesn't exist, skip it (might be optional or not created yet)
			r.log.V(1).Info("ConfigMap not found for version tracking", "name", cmName, "error", err)
			continue
		}

		// Append "name:version" to the list
		versions = append(versions, fmt.Sprintf("%s:%s", cmName, configMap.ResourceVersion))
	}

	// Combine all versions into a single annotation
	// Format: "kbs-config:12345,reference-values:67890,..."
	if len(versions) > 0 {
		annotations["kbs.confidentialcontainers.org/configmap-versions"] = versions[0]
		for _, v := range versions[1:] {
			annotations["kbs.confidentialcontainers.org/configmap-versions"] += "," + v
		}
	}

	// Track Secrets whose contents are materialized into the pod at startup.
	// The secret-converter init container copies KbsSecretResources into an emptyDir
	// only once, so we must restart the pod whenever their contents change.
	var secretVersions []string
	for _, secretName := range r.kbsConfig.Spec.KbsSecretResources {
		if secretName == "" {
			continue
		}

		secret := &corev1.Secret{}
		err := r.Get(ctx, client.ObjectKey{Namespace: r.namespace, Name: secretName}, secret)
		if err != nil {
			// A missing secret is handled (and reported) elsewhere during volume
			// creation; just skip it here for version tracking.
			r.log.V(1).Info("Secret not found for version tracking", "name", secretName, "error", err)
			continue
		}

		secretVersions = append(secretVersions, fmt.Sprintf("%s:%s", secretName, secret.ResourceVersion))
	}

	// Combine all secret versions into a single annotation
	// Format: "kbsres1:12345,kbsres2:67890,..."
	if len(secretVersions) > 0 {
		annotations["kbs.confidentialcontainers.org/secret-versions"] = secretVersions[0]
		for _, v := range secretVersions[1:] {
			annotations["kbs.confidentialcontainers.org/secret-versions"] += "," + v
		}
	}

	return annotations
}

// updateKbsDeployment updates an existing deployment for the KBS instance
// Errors are logged by the callee and hence no error is logged in this method
func (r *KbsConfigReconciler) updateKbsDeployment(ctx context.Context, deployment *appsv1.Deployment) (bool, error) {
	// re-generates the deployment
	newDeployment, err := r.newKbsDeployment(ctx)
	if err != nil {
		return false, err
	}

	desiredTemplate := newDeployment.Spec.Template.DeepCopy()
	desiredReplicas := newDeployment.Spec.Replicas

	changed := false

	if !apiequality.Semantic.DeepEqual(deployment.Spec.Template, *desiredTemplate) {
		deployment.Spec.Template = *desiredTemplate
		changed = true
	}

	if !apiequality.Semantic.DeepEqual(deployment.Spec.Replicas, desiredReplicas) {
		deployment.Spec.Replicas = desiredReplicas
		changed = true
	}

	// Keep operator-managed metadata in sync as well (notably the
	// app.kubernetes.io/version label), so the Deployment metadata cannot
	// disagree with the operand image after a version change. Existing user
	// labels and annotations are preserved.
	if deployment.Labels == nil {
		deployment.Labels = make(map[string]string)
	}
	for key, value := range newDeployment.Labels {
		if deployment.Labels[key] != value {
			deployment.Labels[key] = value
			changed = true
		}
	}
	if deployment.Annotations == nil {
		deployment.Annotations = make(map[string]string)
	}
	for key, value := range newDeployment.Annotations {
		if deployment.Annotations[key] != value {
			deployment.Annotations[key] = value
			changed = true
		}
	}

	if !changed {
		return false, nil
	}

	err = r.Update(ctx, deployment)
	if err != nil {
		return false, err
	}
	return true, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *KbsConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {

	// Create a logr instance and assign it to r.log
	r.log = ctrl.Log.WithName("kbsconfig-controller")
	r.log = r.log.WithValues("watchMode", r.WatchMode)

	// Create an event recorder for emitting Kubernetes events
	r.Recorder = mgr.GetEventRecorder("kbsconfig-controller")

	configMapMapper, err := configMapToKbsConfigMapper(r.Client, r.log)
	if err != nil {
		return err
	}

	secretMapper, err := secretToKbsConfigMapper(r.Client, r.log)
	if err != nil {
		return err
	}

	// Select the namespace filter based on the watch mode:
	//   single-namespace: restrict to WatchNamespace (the operator's namespace)
	//   multi-namespace:  restrict to namespaces labelled TrusteeNamespaceLabel=true
	watchPredicate := r.watchPredicate(mgr)

	// Create a new controller and add a watch for KbsConfig including the following secondary resources:
	// KbsConfigMap, KbsSecret, KbsAsConfigMap, KbsRvpsConfigMap in the watched namespace(s)
	return ctrl.NewControllerManagedBy(mgr).
		For(&confidentialcontainersorgv1alpha1.KbsConfig{}, builder.WithPredicates(watchPredicate)).
		// Watch externally-referenced ConfigMaps and Secrets (not owned by KbsConfig)
		// so that changes to user-supplied configuration trigger reconciliation.
		Watches(
			&corev1.ConfigMap{},
			handler.EnqueueRequestsFromMapFunc(configMapMapper),
			builder.WithPredicates(watchPredicate),
		).
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(secretMapper),
			builder.WithPredicates(watchPredicate),
		).
		// Watch ConfigMaps and Secrets owned by KbsConfig so that accidental
		// deletion triggers reconciliation and the controller recreates them.
		Owns(&corev1.ConfigMap{}).
		Owns(&corev1.Secret{}).
		// Watch Deployment and Service to trigger reconciliation when their status changes
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		// Watch NetworkPolicies owned by KbsConfig so that user edits/deletes
		// self-heal on the next reconciliation.
		Owns(&networkingv1.NetworkPolicy{}).
		Complete(r)
}

// create mapper to transform from ConfigMap to KbsConfig
func configMapToKbsConfigMapper(c client.Client, log logr.Logger) (handler.MapFunc, error) {
	mapperFunc := func(ctx context.Context, o client.Object) []reconcile.Request {
		log.Info("configMapToKbsConfigMapper")
		configMap, ok := o.(*corev1.ConfigMap)
		if !ok {
			log.Info("Expected a ConfigMap, but got another type", "objectType", o.GetObjectKind())
			return nil
		}

		// Get the KbsConfig object
		kbsConfigList := &confidentialcontainersorgv1alpha1.KbsConfigList{}
		err := c.List(ctx, kbsConfigList, client.InNamespace(configMap.Namespace))
		if err != nil {
			log.Info("Error in listing KbsConfig", "err", err)
			return nil
		}

		log.V(1).Info("Checking KbsConfig", "ConfigMap.Name", configMap.Name)

		var requests []reconcile.Request
		for _, kbsConfig := range kbsConfigList.Items {
			if kbsConfig.Spec.KbsConfigMapName == configMap.Name ||
				kbsConfig.Spec.KbsAsConfigMapName == configMap.Name ||
				kbsConfig.Spec.KbsRvpsConfigMapName == configMap.Name ||
				kbsConfig.Spec.KbsRvpsRefValuesConfigMapName == configMap.Name ||
				kbsConfig.Spec.KbsAttestationPolicyConfigMapName == configMap.Name ||
				kbsConfig.Spec.KbsGpuAttestationPolicyConfigMapName == configMap.Name ||
				kbsConfig.Spec.KbsResourcePolicyConfigMapName == configMap.Name {

				requests = append(requests, reconcile.Request{
					NamespacedName: types.NamespacedName{
						Namespace: kbsConfig.Namespace,
						Name:      kbsConfig.Name,
					},
				})
			}
		}
		return requests
	}

	return mapperFunc, nil

}

// create mapper to transform from Secret to KbsConfig
func secretToKbsConfigMapper(c client.Client, log logr.Logger) (handler.MapFunc, error) {
	mapperFunc := func(ctx context.Context, o client.Object) []reconcile.Request {
		log.Info("secretToKbsConfigMapper")
		secret, ok := o.(*corev1.Secret)
		if !ok {
			log.Info("Expected a Secret, but got another type", "objectType", o.GetObjectKind())
			return nil
		}
		// Get the KbsConfig object
		kbsConfigList := &confidentialcontainersorgv1alpha1.KbsConfigList{}
		err := c.List(ctx, kbsConfigList, client.InNamespace(secret.Namespace))
		if err != nil {
			log.Info("Error in listing KbsConfig", "err", err)
			return nil
		}

		log.V(1).Info("Checking KbsConfig", "Secret.Name", secret.Name)

		var requests []reconcile.Request
		for _, kbsConfig := range kbsConfigList.Items {
			// Check if secret matches any of the known secret references
			secretMatches := kbsConfig.Spec.KbsAuthSecretName == secret.Name ||
				kbsConfig.Spec.KbsHttpsKeySecretName == secret.Name ||
				kbsConfig.Spec.KbsHttpsCertSecretName == secret.Name ||
				kbsConfig.Spec.KbsAttestationKeySecretName == secret.Name ||
				kbsConfig.Spec.KbsAttestationCertSecretName == secret.Name ||
				(kbsConfig.Spec.KbsSecretResources != nil && contains(kbsConfig.Spec.KbsSecretResources, secret.Name))

			// Check if secret matches any of the local cert cache secrets
			for _, certCacheEntry := range kbsConfig.Spec.KbsLocalCertCacheSpec.Secrets {
				if certCacheEntry.SecretName == secret.Name {
					secretMatches = true
					break
				}
			}

			if secretMatches {
				requests = append(requests, reconcile.Request{
					NamespacedName: types.NamespacedName{
						Namespace: kbsConfig.Namespace,
						Name:      kbsConfig.Name,
					},
				})
			}
		}
		return requests
	}

	return mapperFunc, nil
}

// watchPredicate returns the namespace filter to apply to watched resources,
// based on the configured watch mode. In single-namespace mode it restricts to
// WatchNamespace; in multi-namespace mode it restricts to namespaces labelled
// TrusteeNamespaceLabel=true.
func (r *KbsConfigReconciler) watchPredicate(mgr ctrl.Manager) predicate.Predicate {
	if r.WatchMode == WatchModeMultiNamespace {
		return labeledNamespacePredicate(mgr.GetClient())
	}
	return namespacePredicate(r.WatchNamespace)
}

// namespacePredicate is a custom predicate function that filters resources based on the namespace.
func namespacePredicate(namespace string) predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return isResourceInNamespace(e.Object, namespace)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			return isResourceInNamespace(e.ObjectNew, namespace)
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return isResourceInNamespace(e.Object, namespace)
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return isResourceInNamespace(e.Object, namespace)
		},
	}
}

// isResourceInNamespace checks if the resource is in the specified namespace.
func isResourceInNamespace(obj metav1.Object, namespace string) bool {

	return obj.GetNamespace() == namespace
}

// labeledNamespacePredicate filters resources to only those residing in a
// namespace labelled with TrusteeNamespaceLabel=true. It is used in
// multi-namespace watch mode so the operator only manages namespaces that a
// cluster admin has explicitly opted in.
func labeledNamespacePredicate(c client.Client) predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return hasNamespaceLabel(c, e.Object)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			return hasNamespaceLabel(c, e.ObjectNew)
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return hasNamespaceLabel(c, e.Object)
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return hasNamespaceLabel(c, e.Object)
		},
	}
}

// hasNamespaceLabel reports whether the object's namespace carries the
// TrusteeNamespaceLabel=true label. Cluster-scoped objects and namespaces that
// cannot be fetched are treated as not opted in.
func hasNamespaceLabel(c client.Client, obj client.Object) bool {
	namespaceName := obj.GetNamespace()
	if namespaceName == "" {
		return false
	}

	ns := &corev1.Namespace{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: namespaceName}, ns); err != nil {
		return false
	}

	return ns.Labels[TrusteeNamespaceLabel] == "true"
}

// updateKbsConfigStatus checks the deployment status and updates KbsConfig accordingly
func (r *KbsConfigReconciler) updateKbsConfigStatus(ctx context.Context) error {
	// Capture current status to detect changes before writing
	oldIsReady := r.kbsConfig.Status.IsReady

	// Get the deployment to check its status
	deployment := &appsv1.Deployment{}
	err := r.Get(ctx, client.ObjectKey{
		Namespace: r.namespace,
		Name:      KbsDeploymentName,
	}, deployment)
	var newIsReady bool
	if err != nil {
		r.log.Info("Failed to get deployment for status check", "err", err)
		// Set status to not ready if deployment doesn't exist
		newIsReady = false
	} else {
		// Check if deployment is ready (all replicas are ready)
		newIsReady = deployment.Status.ReadyReplicas >= 1 && deployment.Status.ReadyReplicas == deployment.Status.Replicas
		r.log.Info("Checked KbsConfig status", "IsReady", newIsReady, "ReadyReplicas", deployment.Status.ReadyReplicas, "Replicas", deployment.Status.Replicas, "AvailableReplicas", deployment.Status.AvailableReplicas, "UpdatedReplicas", deployment.Status.UpdatedReplicas)
		if newIsReady && !oldIsReady {
			r.Recorder.Eventf(r.kbsConfig, nil, corev1.EventTypeNormal, "Ready", "Ready", "Trustee deployment is ready")
		} else if !newIsReady && oldIsReady {
			r.Recorder.Eventf(r.kbsConfig, nil, corev1.EventTypeWarning, "NotReady", "NotReady", "Trustee deployment is no longer ready")
		}
	}

	// Always update status to ensure it's initialized, even on first reconcile.
	// The Status().Update() call will handle deduplication if nothing changed.
	r.kbsConfig.Status.IsReady = newIsReady
	err = r.Status().Update(ctx, r.kbsConfig)
	if err != nil {
		r.log.Info("Failed to update KbsConfig status", "err", err)
		return err
	}

	return nil
}
