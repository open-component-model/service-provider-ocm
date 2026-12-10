/*
Copyright 2025.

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

package controller

import (
	"context"
	"fmt"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/kustomize"
	"github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	ctrlutils "github.com/openmcp-project/controller-utils/pkg/controller"
	ctrlerrors "github.com/openmcp-project/controller-utils/pkg/errors"
	libutils "github.com/openmcp-project/openmcp-operator/lib/utils"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/openmcp-project/controller-utils/pkg/clusters"
	spruntime "github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/clusteraccess"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/remoteplacement"

	apiv1alpha1 "github.com/open-component-model/service-provider-ocm/api/v1alpha1"
)

const (
	// HelmReleaseName is the name of the helmRelease object created for the controller.
	HelmReleaseName = "sp-ocm-k8s-toolkit"
	// OCIRepositoryName is the name of the oci repository object pointing to the helm chart of the controller.
	OCIRepositoryName = "sp-ocm-k8s-toolkit"
	// OcmSystemNamespace is the default namespace on the target cluster to use to install the ocm-k8s-toolkit controller into.
	OcmSystemNamespace = "ocm-k8s-toolkit-system"
	// secretNamePrefix is used to prefix the chart pull secret copy in the tenant namespace on the platform cluster.
	secretNamePrefix = "sp-ocm-"

	// ocmAPIGroup is the API group under which the ocm-k8s-toolkit serves its custom resources.
	ocmAPIGroup = "delivery.ocm.software"
	// ocmAPIVersion is the API version of the ocm-k8s-toolkit's Repository resource.
	ocmAPIVersion = "v1alpha1"
	// repositoryListKind is the list kind of the ocm-k8s-toolkit Repository resource.
	repositoryListKind = "RepositoryList"
	// deletionBlockedRequeue is how long to wait before re-checking whether the
	// user's ocm resources have been removed and deletion may proceed.
	deletionBlockedRequeue = 10 * time.Second

	// RemoteCredentialName is the managed copy of the MCP kubeconfig Secret on the platform cluster.
	RemoteCredentialName = "sp-ocm-mcp-access"
	// remoteContainerName is the controller container name in the ocm-k8s-toolkit Deployment.
	remoteContainerName = "manager"
	// remoteDeploymentLabelSelector scopes the Kustomize Deployment patch to the controller manager Deployment.
	remoteDeploymentLabelSelector = "control-plane=controller-manager"

	// conditionReasonError is the Ready condition reason used when a reconcile step fails.
	conditionReasonError = "ReconcileError"
)

// OCMReconciler reconciles a OCM object
type OCMReconciler struct {
	// OnboardingCluster is the cluster where this controller watches OCM resources and reacts to their changes.
	OnboardingCluster *clusters.Cluster
	// PlatformCluster is the cluster where this controller is deployed and configured.
	PlatformCluster *clusters.Cluster
	// PodNamespace is the namespace where this controller is deployed in.
	PodNamespace string
	// Placement selects where the managed ocm-k8s-toolkit controller is installed (mcp or platform).
	Placement remoteplacement.Placement
}

func (r *OCMReconciler) controllersOnPlatform() bool {
	return r.Placement.IsPlatform()
}

// CreateOrUpdate is called on every add or update event
func (r *OCMReconciler) CreateOrUpdate(ctx context.Context, svcobj *apiv1alpha1.OCM, providerConfig *apiv1alpha1.ProviderConfig, clusterCtx clusteraccess.ClusterContext) (ctrl.Result, error) {
	l := logf.FromContext(ctx)
	l.Info("Reconciling OCM resource", "name", svcobj.Name)
	spruntime.StatusProgressing(svcobj, "Reconciling", "Reconcile in progress")
	tenantNamespace, err := libutils.StableMCPNamespace(svcobj.Name, svcobj.Namespace)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to determine stable namespace for OCM instance: %w", err)
	}

	l.Info("checking tenantNamespace", "namespace", tenantNamespace)

	// Map the tenant requested version onto the artifacts the ProviderConfig offers for it.
	version, err := providerConfig.ResolveVersion(svcobj.Spec.Version)
	if err != nil {
		l.Info("requested version is not offered by the provider config", "version", svcobj.Spec.Version, "error", err.Error())
		spruntime.StatusProgressing(svcobj, conditionReasonError, err.Error())
		return ctrl.Result{}, ctrlerrors.IgnoreInvalidUserInput(err)
	}
	l.Info("resolved requested version", "version", version.Version, "chartVersion", version.ChartVersion, "chartURL", version.GetChartURL())

	postRenderers, err := r.preparePlacement(ctx, tenantNamespace, clusterCtx)
	if err != nil {
		spruntime.StatusProgressing(svcobj, conditionReasonError, err.Error())
		return ctrl.Result{}, err
	}

	prefixedSecretName, err := r.reconcileChartPullSecret(ctx, version.ChartPullSecret, tenantNamespace)
	if err != nil {
		spruntime.StatusProgressing(svcobj, conditionReasonError, err.Error())
		return ctrl.Result{}, err
	}

	ociRepo, err := r.createOrUpdateOCIRepository(ctx, version.GetChartURL(), version.ChartVersion, prefixedSecretName, tenantNamespace)
	if err != nil {
		spruntime.StatusProgressing(svcobj, conditionReasonError, err.Error())
		return ctrl.Result{}, fmt.Errorf("failed to reconcile OCI Repository: %w", err)
	}
	if err := r.replicateImagePullSecrets(ctx, tenantNamespace, clusterCtx.MCPCluster, version.HelmValues); err != nil {
		spruntime.StatusProgressing(svcobj, conditionReasonError, err.Error())
		return ctrl.Result{}, fmt.Errorf("failed to replicate image pull secrets: %w", err)
	}
	helmRel, err := r.createOrUpdateHelmRelease(ctx, tenantNamespace, version.HelmValues, postRenderers, clusterCtx)
	if err != nil {
		spruntime.StatusProgressing(svcobj, conditionReasonError, err.Error())
		return ctrl.Result{}, fmt.Errorf("failed to reconcile HelmRelease: %w", err)
	}

	l.Info("Done reconciling OCM resource", "name", svcobj.Name)

	ociPhase, ociMsg := resourceStatus(ociRepo.Status.Conditions)
	hrPhase, hrMsg := resourceStatus(helmRel.Status.Conditions)
	svcobj.Status.Resources = []apiv1alpha1.ManagedResource{
		{
			TypedObjectReference: corev1.TypedObjectReference{
				APIGroup:  new(sourcev1.GroupVersion.Group),
				Kind:      "OCIRepository",
				Name:      OCIRepositoryName,
				Namespace: new(tenantNamespace),
			},
			Phase:    ociPhase,
			Message:  ociMsg,
			Location: apiv1alpha1.PlatformCluster,
		},
		{
			TypedObjectReference: corev1.TypedObjectReference{
				APIGroup:  new(helmv2.GroupVersion.Group),
				Kind:      "HelmRelease",
				Name:      HelmReleaseName,
				Namespace: new(tenantNamespace),
			},
			Phase:    hrPhase,
			Message:  hrMsg,
			Location: apiv1alpha1.PlatformCluster,
		},
	}

	if ociPhase == apiv1alpha1.Ready && hrPhase == apiv1alpha1.Ready {
		spruntime.StatusReady(svcobj)
	} else {
		spruntime.StatusProgressing(svcobj, "Reconciling", "Waiting for managed resources to become ready")
	}
	// The SPReconciler wrapper applies PollInterval as a fallback RequeueAfter.
	return ctrl.Result{}, nil
}

// Delete is called on every delete event.
func (r *OCMReconciler) Delete(ctx context.Context, obj *apiv1alpha1.OCM, _ *apiv1alpha1.ProviderConfig, clusterCtx clusteraccess.ClusterContext) (ctrl.Result, error) {
	spruntime.StatusTerminating(obj)

	tenantNamespace, err := libutils.StableMCPNamespace(obj.Name, obj.Namespace)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to determine stable namespace for OCM instance: %w", err)
	}

	// Block deletion while the user still has ocm-k8s-toolkit resources on the
	// control plane, so their managed resources are not orphaned.
	res, blocked, err := r.repositoriesBlockDeletion(ctx, obj, clusterCtx, tenantNamespace)
	if err != nil {
		spruntime.StatusTerminatingWithReason(obj, conditionReasonError, err.Error())
		return ctrl.Result{}, fmt.Errorf("failed to check for remaining ocm resources: %w", err)
	}
	if blocked {
		return res, nil
	}

	obj.Status.Resources = managedResources(tenantNamespace, apiv1alpha1.Terminating)

	objectsStillExist, err := r.deleteManagedObjects(ctx, tenantNamespace)
	if err != nil {
		spruntime.StatusTerminatingWithReason(obj, conditionReasonError, err.Error())
		return ctrl.Result{}, err
	}
	if objectsStillExist {
		return ctrl.Result{
			RequeueAfter: time.Second * 10,
		}, nil
	}

	// Retain the copied MCP credential until both HelmRelease and OCIRepository are gone.
	if r.controllersOnPlatform() {
		credStillExists, err := remoteplacement.DeleteCredential(ctx, r.PlatformCluster.Client(), tenantNamespace, RemoteCredentialName)
		if err != nil {
			spruntime.StatusTerminatingWithReason(obj, conditionReasonError, err.Error())
			return ctrl.Result{}, err
		}
		if credStillExists {
			return ctrl.Result{
				RequeueAfter: time.Second * 10,
			}, nil
		}
	}

	obj.Status.Resources = nil
	spruntime.StatusReady(obj)
	return ctrl.Result{}, nil
}

func (r *OCMReconciler) deleteManagedObjects(ctx context.Context, tenantNamespace string) (bool, error) {
	objects := []client.Object{
		&sourcev1.OCIRepository{
			ObjectMeta: metav1.ObjectMeta{Name: OCIRepositoryName, Namespace: tenantNamespace},
		},
		&helmv2.HelmRelease{
			ObjectMeta: metav1.ObjectMeta{Name: HelmReleaseName, Namespace: tenantNamespace},
		},
	}

	objectsStillExist := false
	for _, managedObj := range objects {
		if err := r.PlatformCluster.Client().Delete(ctx, managedObj); client.IgnoreNotFound(err) != nil {
			return false, fmt.Errorf("delete object failed: %w", err)
		}
		err := r.PlatformCluster.Client().Get(ctx, client.ObjectKeyFromObject(managedObj), managedObj)
		if err == nil {
			objectsStillExist = true
		} else if !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("failed to check deletion status of %s: %w", managedObj.GetName(), err)
		}
	}
	return objectsStillExist, nil
}

func (r *OCMReconciler) preparePlacement(ctx context.Context, tenantNamespace string, clusterCtx clusteraccess.ClusterContext) ([]helmv2.PostRenderer, error) {
	if !r.controllersOnPlatform() {
		return nil, nil
	}
	if err := remoteplacement.EnsureNamespace(ctx, r.PlatformCluster.Client(), tenantNamespace); err != nil {
		return nil, err
	}
	credentialHash, err := remoteplacement.EnsureCredential(ctx, r.PlatformCluster.Client(), tenantNamespace, RemoteCredentialName, clusterCtx.MCPAccessSecretKey)
	if err != nil {
		return nil, err
	}
	specs, err := remoteplacement.PostRenderPatches(remoteplacement.DeploymentPatchOptions{
		CredentialSecret:        RemoteCredentialName,
		CredentialHash:          credentialHash,
		ContainerName:           remoteContainerName,
		DeploymentLabelSelector: remoteDeploymentLabelSelector,
	})
	if err != nil {
		return nil, err
	}
	patches := make([]kustomize.Patch, 0, len(specs))
	for _, s := range specs {
		patches = append(patches, kustomize.Patch{
			Target: &kustomize.Selector{
				Kind:          s.TargetKind,
				Name:          s.TargetName,
				LabelSelector: s.TargetLabelSelector,
			},
			Patch: s.Patch,
		})
	}
	return []helmv2.PostRenderer{{Kustomize: &helmv2.Kustomize{Patches: patches}}}, nil
}

func (r *OCMReconciler) reconcileChartPullSecret(ctx context.Context, secretName, tenantNamespace string) (string, error) {
	prefixedSecretName, err := prefixSecretName(secretName)
	if err != nil {
		return "", fmt.Errorf("error prefixing chart pull secret %q: %w", secretName, err)
	}
	if r.controllersOnPlatform() && prefixedSecretName == RemoteCredentialName {
		return "", fmt.Errorf("chart pull secret %q collides with reserved MCP credential secret name %q", secretName, RemoteCredentialName)
	}
	if err := r.replicateChartPullSecret(ctx, secretName, types.NamespacedName{Name: prefixedSecretName, Namespace: tenantNamespace}); err != nil {
		return "", fmt.Errorf("failed to replicate chart pull secret: %w", err)
	}
	return prefixedSecretName, nil
}

// repositoriesBlockDeletion reports whether the control plane still has ocm
// Repository resources, in which case deletion must wait so their managed
// resources are not orphaned. It returns a requeue result and true when blocked.
// Note: We only check repositories because without a repository, usually, nothing works,
// and repositories have deletion prevention in case there is anything still referencing them.
// Therefor it's enough to check for Repository existence because if they don't, usually,
// nothing else does.
func (r *OCMReconciler) repositoriesBlockDeletion(ctx context.Context, obj *apiv1alpha1.OCM, clusterCtx clusteraccess.ClusterContext, tenantNamespace string) (ctrl.Result, bool, error) {
	if clusterCtx.MCPCluster == nil {
		return ctrl.Result{}, false, nil
	}
	remaining, err := r.countRepositories(ctx, clusterCtx.MCPCluster)
	if err != nil {
		return ctrl.Result{}, false, err
	}
	if remaining == 0 {
		return ctrl.Result{}, false, nil
	}
	msg := fmt.Sprintf("deletion blocked: waiting for %d ocm Repository resource(s) to be removed from the control plane", remaining)
	logf.FromContext(ctx).Info(msg)
	spruntime.StatusTerminatingWithReason(obj, "ResourcesRemain", msg)
	obj.Status.Resources = managedResources(tenantNamespace, apiv1alpha1.Terminating)
	return ctrl.Result{RequeueAfter: deletionBlockedRequeue}, true, nil
}

// countRepositories returns the number of ocm-k8s-toolkit Repository objects present
// on the given (control plane) cluster. If the kind is not installed this returns 0.
func (r *OCMReconciler) countRepositories(ctx context.Context, mcpCluster *clusters.Cluster) (int, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   ocmAPIGroup,
		Version: ocmAPIVersion,
		Kind:    repositoryListKind,
	})
	if err := mcpCluster.Client().List(ctx, list); err != nil {
		if apimeta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
			return 0, nil
		}
		return 0, err
	}
	return len(list.Items), nil
}

// managedResources returns the set of platform-cluster objects this controller
// owns for an OCM instance, tagged with the given lifecycle phase.
func managedResources(tenantNamespace string, phase apiv1alpha1.InstancePhase) []apiv1alpha1.ManagedResource {
	return []apiv1alpha1.ManagedResource{
		{
			TypedObjectReference: corev1.TypedObjectReference{
				APIGroup:  new(sourcev1.GroupVersion.Group),
				Kind:      "OCIRepository",
				Name:      OCIRepositoryName,
				Namespace: new(tenantNamespace),
			},
			Phase:    phase,
			Location: apiv1alpha1.PlatformCluster,
		},
		{
			TypedObjectReference: corev1.TypedObjectReference{
				APIGroup:  new(helmv2.GroupVersion.Group),
				Kind:      "HelmRelease",
				Name:      HelmReleaseName,
				Namespace: new(tenantNamespace),
			},
			Phase:    phase,
			Location: apiv1alpha1.PlatformCluster,
		},
	}
}

// resourceStatus maps a Flux resource's Ready condition to an InstancePhase.
// Returns Ready with an empty message when ready, otherwise Progressing with
// the Ready condition's message (or empty if the condition is absent).
func resourceStatus(conditions []metav1.Condition) (apiv1alpha1.InstancePhase, string) {
	if apimeta.IsStatusConditionTrue(conditions, meta.ReadyCondition) {
		return apiv1alpha1.Ready, ""
	}
	if cond := apimeta.FindStatusCondition(conditions, meta.ReadyCondition); cond != nil {
		return apiv1alpha1.Progressing, cond.Message
	}
	return apiv1alpha1.Progressing, ""
}

// replicateChartPullSecret copies the named secret from the controller's namespace into the
// tenant namespace on the platform cluster, where the OCIRepository references it.
func (r *OCMReconciler) replicateChartPullSecret(ctx context.Context, secretName string, target types.NamespacedName) error {
	if secretName == "" {
		return nil
	}
	platformClient := r.PlatformCluster.Client()

	sourceSecret := &corev1.Secret{}
	sourceKey := client.ObjectKey{Name: secretName, Namespace: r.PodNamespace}
	if err := platformClient.Get(ctx, sourceKey, sourceSecret); err != nil {
		return fmt.Errorf("failed to get chart pull secret %q from namespace %q: %w", secretName, r.PodNamespace, err)
	}

	targetSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      target.Name,
			Namespace: target.Namespace,
		},
	}
	if _, err := ctrl.CreateOrUpdate(ctx, platformClient, targetSecret, func() error {
		targetSecret.Data = sourceSecret.Data
		targetSecret.Type = sourceSecret.Type
		return nil
	}); err != nil {
		return fmt.Errorf("failed to replicate chart pull secret %q to namespace %q: %w", secretName, target.Namespace, err)
	}

	return nil
}

// replicateImagePullSecrets copies every secret referenced under
// `manager.imagePullSecrets` in the version's Helm values from the controller's
// own namespace on the platform cluster into either the tenant namespace on the
// platform cluster (platform placement) or the ocm-k8s-toolkit-system namespace
// on the MCP cluster (mcp placement).
func (r *OCMReconciler) replicateImagePullSecrets(ctx context.Context, tenantNamespace string, mcpCluster *clusters.Cluster, values *apiextensionsv1.JSON) error {
	helmValues, err := ExtractHelmValues(values)
	if err != nil {
		return err
	}
	if len(helmValues.Manager.ImagePullSecrets) == 0 {
		return nil
	}

	targetCluster := mcpCluster
	targetNamespace := OcmSystemNamespace
	ensureNamespace := true
	if r.controllersOnPlatform() {
		targetCluster = r.PlatformCluster
		targetNamespace = tenantNamespace
		ensureNamespace = false
	}
	if targetCluster == nil {
		return fmt.Errorf("target cluster is required to replicate image pull secrets but was nil")
	}

	platformClient := r.PlatformCluster.Client()
	targetClient := targetCluster.Client()

	if ensureNamespace {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: targetNamespace}}
		if _, err := ctrl.CreateOrUpdate(ctx, targetClient, ns, func() error { return nil }); err != nil {
			return fmt.Errorf("failed to ensure namespace %q on target cluster: %w", targetNamespace, err)
		}
	}

	for _, ref := range helmValues.Manager.ImagePullSecrets {
		if r.controllersOnPlatform() && ref.Name == RemoteCredentialName {
			return fmt.Errorf("image pull secret %q collides with reserved MCP credential secret name", ref.Name)
		}
		source := &corev1.Secret{}
		sourceKey := client.ObjectKey{Name: ref.Name, Namespace: r.PodNamespace}
		if err := platformClient.Get(ctx, sourceKey, source); err != nil {
			return fmt.Errorf("failed to get image pull secret %q from namespace %q: %w", ref.Name, r.PodNamespace, err)
		}
		target := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      ref.Name,
				Namespace: targetNamespace,
			},
		}
		if _, err := ctrl.CreateOrUpdate(ctx, targetClient, target, func() error {
			target.Data = source.Data
			target.Type = source.Type
			return nil
		}); err != nil {
			return fmt.Errorf("failed to replicate image pull secret %q to namespace %q: %w", ref.Name, targetNamespace, err)
		}
	}
	return nil
}

func (r *OCMReconciler) createOrUpdateOCIRepository(ctx context.Context, chartURL, chartVersion, secretName, namespace string) (*sourcev1.OCIRepository, error) {
	ociRepository := createOciRepository(chartURL, secretName, chartVersion, namespace)
	managedObj := &sourcev1.OCIRepository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ociRepository.Name,
			Namespace: namespace,
		},
	}
	l := logf.FromContext(ctx)
	l.Info("creating OCI Repository", "object", ociRepository)
	if _, err := ctrl.CreateOrUpdate(ctx, r.PlatformCluster.Client(), managedObj, func() error {
		managedObj.Spec = ociRepository.Spec
		return nil
	}); err != nil {
		return nil, err
	}

	return managedObj, nil
}

func (r *OCMReconciler) createOrUpdateHelmRelease(ctx context.Context, namespace string, values *apiextensionsv1.JSON, postRenderers []helmv2.PostRenderer, clusterCtx clusteraccess.ClusterContext) (*helmv2.HelmRelease, error) {
	helmRelease, err := r.createHelmRelease(namespace, values, postRenderers, clusterCtx)
	if err != nil {
		return nil, fmt.Errorf("failed to create helm release: %w", err)
	}
	managedObj := &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      helmRelease.Name,
			Namespace: namespace,
		},
	}
	l := logf.FromContext(ctx)
	l.Info("creating Helm Release", "object", managedObj)
	if _, err := ctrl.CreateOrUpdate(ctx, r.PlatformCluster.Client(), managedObj, func() error {
		managedObj.Spec = helmRelease.Spec
		return nil
	}); err != nil {
		return nil, err
	}

	return managedObj, nil
}

func createOciRepository(chartURL, secretName, chartVersion, namespace string) *sourcev1.OCIRepository {
	var secretRef *meta.LocalObjectReference
	if secretName != "" {
		secretRef = &meta.LocalObjectReference{Name: secretName}
	}

	return &sourcev1.OCIRepository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      OCIRepositoryName,
			Namespace: namespace,
		},
		Spec: sourcev1.OCIRepositorySpec{
			Interval:  &metav1.Duration{Duration: time.Minute},
			URL:       chartURL,
			SecretRef: secretRef,
			Reference: &sourcev1.OCIRepositoryRef{
				Tag: chartVersion,
			},
		},
	}
}

func (r *OCMReconciler) createHelmRelease(namespace string, helmValues *apiextensionsv1.JSON, postRenderers []helmv2.PostRenderer, clusterCtx clusteraccess.ClusterContext) (*helmv2.HelmRelease, error) {
	releaseName := apiv1alpha1.DefaultReleaseName
	targetNamespace := OcmSystemNamespace
	installCRDs := helmv2.Create
	upgradeCRDs := helmv2.CreateReplace
	createNamespace := true
	kubeConfig := &meta.KubeConfigReference{
		SecretRef: &meta.SecretKeyReference{
			Name: clusterCtx.MCPAccessSecretKey.Name,
			Key:  "kubeconfig",
		},
	}

	if r.controllersOnPlatform() {
		releaseName = fmt.Sprintf("%s-ocm", namespace)
		targetNamespace = namespace
		installCRDs = helmv2.Skip
		upgradeCRDs = helmv2.Skip
		createNamespace = false
		kubeConfig = nil
	}

	return &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      HelmReleaseName,
			Namespace: namespace,
		},
		Spec: helmv2.HelmReleaseSpec{
			ReleaseName:      releaseName,
			Interval:         metav1.Duration{Duration: time.Minute},
			TargetNamespace:  targetNamespace,
			StorageNamespace: targetNamespace,
			Install: &helmv2.Install{
				CRDs:            installCRDs,
				CreateNamespace: createNamespace,
				Remediation: &helmv2.InstallRemediation{
					Retries: 3,
				},
			},
			Upgrade: &helmv2.Upgrade{
				CRDs:          upgradeCRDs,
				CleanupOnFail: true,
				Remediation: &helmv2.UpgradeRemediation{
					Retries:  3,
					Strategy: new(helmv2.RollbackRemediationStrategy),
				},
			},
			ChartRef: &helmv2.CrossNamespaceSourceReference{
				Kind:      "OCIRepository",
				Name:      OCIRepositoryName,
				Namespace: namespace,
			},
			Values:        helmValues,
			PostRenderers: postRenderers,
			KubeConfig:    kubeConfig,
		},
	}, nil
}

// prefixSecretName adds the "sp-ocm-" prefix to the given secret name to prevent name collisions
// in namespaces where multiple service providers operate.
func prefixSecretName(secretName string) (string, error) {
	if secretName == "" {
		return "", nil
	}
	return ctrlutils.ShortenToXCharacters(fmt.Sprintf("%s%s", secretNamePrefix, secretName), ctrlutils.K8sMaxNameLength)
}
