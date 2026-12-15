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
	"strings"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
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
	// progressCheckInterval is how long to wait before checking the managed resources again while they are not ready.
	// Status changes of the managed resources don't trigger a reconcile. The runtime's own requeue is
	// ProviderConfig.PollInterval() today and becomes ~30m with openmcp-project/opencontrolplane-runtime#90.
	progressCheckInterval = 10 * time.Second
	// slowCheckInterval replaces progressCheckInterval once the OCM object has waited longer than
	// slowCheckAfter. Flux retries a failing OCIRepository or HelmRelease on its 1m interval, so a failure
	// Flux doesn't mark as stalled (e.g. a missing tag or a wrong pull secret) isn't checked more often
	// than Flux retries it.
	slowCheckInterval = time.Minute
	// slowCheckAfter is how long the OCM object may wait before checks slow down to slowCheckInterval.
	slowCheckAfter = 5 * time.Minute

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
}

// CreateOrUpdate is called on every add or update event
func (r *OCMReconciler) CreateOrUpdate(ctx context.Context, svcobj *apiv1alpha1.OCM, providerConfig *apiv1alpha1.ProviderConfig, clusterCtx clusteraccess.ClusterContext) (ctrl.Result, error) {
	l := logf.FromContext(ctx)
	l.Info("Reconciling OCM resource", "name", svcobj.Name)
	tenantNamespace, err := libutils.StableMCPNamespace(svcobj.Name, svcobj.Namespace)
	if err != nil {
		spruntime.StatusProgressing(svcobj, conditionReasonError, err.Error())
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

	prefixedSecretName, err := prefixSecretName(version.ChartPullSecret)
	if err != nil {
		spruntime.StatusProgressing(svcobj, conditionReasonError, err.Error())
		return ctrl.Result{}, fmt.Errorf("error prefixing chart pull secret %q: %w", version.ChartPullSecret, err)
	}

	if err := r.replicateChartPullSecret(ctx, version.ChartPullSecret, types.NamespacedName{Name: prefixedSecretName, Namespace: tenantNamespace}); err != nil {
		spruntime.StatusProgressing(svcobj, conditionReasonError, err.Error())
		return ctrl.Result{}, fmt.Errorf("failed to replicate chart pull secret: %w", err)
	}

	ociRepo, err := r.createOrUpdateOCIRepository(ctx, version.GetChartURL(), version.ChartVersion, prefixedSecretName, tenantNamespace)
	if err != nil {
		spruntime.StatusProgressing(svcobj, conditionReasonError, err.Error())
		return ctrl.Result{}, fmt.Errorf("failed to reconcile OCI Repository: %w", err)
	}
	if err := r.replicateMCPImagePullSecrets(ctx, clusterCtx.MCPCluster, version.HelmValues); err != nil {
		spruntime.StatusProgressing(svcobj, conditionReasonError, err.Error())
		return ctrl.Result{}, fmt.Errorf("failed to replicate MCP image pull secrets: %w", err)
	}
	helmRel, err := r.createOrUpdateHelmRelease(ctx, tenantNamespace, version.HelmValues, clusterCtx)
	if err != nil {
		spruntime.StatusProgressing(svcobj, conditionReasonError, err.Error())
		return ctrl.Result{}, fmt.Errorf("failed to reconcile HelmRelease: %w", err)
	}

	l.Info("Done reconciling OCM resource", "name", svcobj.Name)

	ociPhase, ociMsg := resourceStatus(ociRepo.Generation, ociRepo.Status.Conditions)
	hrPhase, hrMsg := helmReleaseStatus(helmRel, ociRepo)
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

	return readinessResult(svcobj, ociPhase, hrPhase), nil
}

// readinessResult sets the status of the OCM object from the phases of its managed resources
// and returns when to check them again.
func readinessResult(svcobj *apiv1alpha1.OCM, ociPhase, hrPhase apiv1alpha1.InstancePhase) ctrl.Result {
	switch {
	case ociPhase == apiv1alpha1.Ready && hrPhase == apiv1alpha1.Ready:
		spruntime.StatusReady(svcobj)
		return ctrl.Result{}
	case ociPhase == apiv1alpha1.Failed:
		// The HelmRelease installs from the OCIRepository, so the dependency runs source -> release.
		// A stalled source can't be cleared from downstream: a HelmRelease that is still progressing is
		// only waiting on a dead source. Report the stall instead of polling it forever as Progressing.
		spruntime.StatusProgressing(svcobj, "Stalled", "Managed resources are stalled and need a change to recover")
		return ctrl.Result{}
	case ociPhase == apiv1alpha1.Progressing || hrPhase == apiv1alpha1.Progressing:
		// A resource that is still progressing can clear the other one's failure, e.g. a new chart
		// version from the OCIRepository makes helm-controller retry a stalled HelmRelease.
		spruntime.StatusProgressing(svcobj, "Reconciling", "Waiting for managed resources to become ready")
		return ctrl.Result{RequeueAfter: waitInterval(svcobj)}
	default:
		// Flux has stopped retrying, so polling won't change anything. A spec change of the OCM object
		// triggers a reconcile; otherwise the runtime's default requeue checks again.
		spruntime.StatusProgressing(svcobj, "Stalled", "Managed resources are stalled and need a change to recover")
		return ctrl.Result{}
	}
}

// waitInterval returns progressCheckInterval while the OCM object has been not ready for less than
// slowCheckAfter, and slowCheckInterval after that. The Ready condition's LastTransitionTime only
// changes when its status does, so it is the time the object stopped being ready.
func waitInterval(svcobj *apiv1alpha1.OCM) time.Duration {
	ready := apimeta.FindStatusCondition(svcobj.Status.Conditions, spruntime.ServiceProviderConditionReady)
	if ready != nil && time.Since(ready.LastTransitionTime.Time) > slowCheckAfter {
		return slowCheckInterval
	}
	return progressCheckInterval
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
			spruntime.StatusTerminatingWithReason(obj, conditionReasonError, err.Error())
			return ctrl.Result{}, fmt.Errorf("delete object failed: %w", err)
		}
		if err := r.PlatformCluster.Client().Get(ctx, client.ObjectKeyFromObject(managedObj), managedObj); !apierrors.IsNotFound(err) {
			objectsStillExist = true
		}
	}

	if objectsStillExist {
		return ctrl.Result{
			RequeueAfter: time.Second * 10,
		}, nil
	}

	obj.Status.Resources = nil
	spruntime.StatusReady(obj)
	return ctrl.Result{}, nil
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

// resourceStatus maps a Flux resource's conditions to an InstancePhase.
// Flux stamps the generation it reconciled on each condition. Until the Ready condition carries the
// current generation, it belongs to an older spec, so the resource is Progressing. Otherwise it returns
// Ready with an empty message when ready, Failed with the Stalled condition's message when Flux has
// stopped retrying, and Progressing with the Ready condition's message in all other cases.
func resourceStatus(generation int64, conditions []metav1.Condition) (apiv1alpha1.InstancePhase, string) {
	ready := apimeta.FindStatusCondition(conditions, meta.ReadyCondition)
	if ready == nil {
		return apiv1alpha1.Progressing, ""
	}
	if ready.ObservedGeneration != generation {
		return apiv1alpha1.Progressing, "Waiting for Flux to reconcile the latest changes"
	}
	if ready.Status == metav1.ConditionTrue {
		return apiv1alpha1.Ready, ""
	}
	if stalled := apimeta.FindStatusCondition(conditions, meta.StalledCondition); stalled != nil && stalled.Status == metav1.ConditionTrue {
		return apiv1alpha1.Failed, stalled.Message
	}
	return apiv1alpha1.Progressing, ready.Message
}

// helmReleaseStatus is resourceStatus for the HelmRelease. The chart version is set on the OCIRepository,
// so a version change doesn't change the HelmRelease's generation, and its Ready or Stalled condition can
// still belong to the previous chart. helm-controller records the artifact revision it last attempted;
// until that refers to the OCIRepository's current artifact, the HelmRelease is Progressing.
func helmReleaseStatus(hr *helmv2.HelmRelease, ociRepo *sourcev1.OCIRepository) (apiv1alpha1.InstancePhase, string) {
	phase, msg := resourceStatus(hr.Generation, hr.Status.Conditions)
	if phase == apiv1alpha1.Progressing {
		return phase, msg
	}
	// An empty digest with Stalled=True is a stall before any attempt (e.g. an invalid CEL expression), which belongs to the current spec.
	if hr.Status.LastAttemptedRevisionDigest == "" && apimeta.IsStatusConditionTrue(hr.Status.Conditions, meta.StalledCondition) {
		return phase, msg
	}
	// phase is Ready or Failed, both referring to the chart helm-controller last attempted. If that
	// isn't the OCIRepository's current artifact, the verdict belongs to an older chart the HelmRelease
	// hasn't caught up to yet, so it is still progressing. With no current artifact there is nothing to
	// catch up to, so keep the HelmRelease's own verdict rather than masking a failure as progress.
	// Flux's own Ready message is kept, as it can explain why the current chart isn't applied yet, e.g. an
	// error helm-controller hit before it recorded the new revision.
	if ociRepo.Status.Artifact != nil && !attemptedArtifact(hr.Status.LastAttemptedRevisionDigest, ociRepo.Status.Artifact.Revision) {
		waitMsg := "Waiting for Flux to apply the current chart"
		if ready := apimeta.FindStatusCondition(hr.Status.Conditions, meta.ReadyCondition); ready != nil && ready.Status == metav1.ConditionFalse && ready.Message != "" {
			waitMsg += ": " + ready.Message
		}
		return apiv1alpha1.Progressing, waitMsg
	}
	return phase, msg
}

// artifactDigest returns the digest part of an OCIRepository artifact revision, which is either
// "<tag>@<digest>" or "<digest>".
func artifactDigest(revision string) string {
	if _, digest, found := strings.Cut(revision, "@"); found {
		return digest
	}
	return revision
}

// attemptedArtifact reports whether a HelmRelease's lastAttemptedRevisionDigest refers to the OCIRepository
// artifact revision. helm-controller records only the digest part of "<tag>@<digest>" for a semver tag and the
// whole revision for any other tag (mutateChartWithSourceRevision).
func attemptedArtifact(lastAttemptedRevisionDigest, revision string) bool {
	return lastAttemptedRevisionDigest == revision || lastAttemptedRevisionDigest == artifactDigest(revision)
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

// replicateMCPImagePullSecrets copies every secret referenced under
// `manager.imagePullSecrets` in the version's Helm values from the controller's
// own namespace on the platform cluster into the ocm-k8s-toolkit-system namespace
// on the MCP cluster, so the deployed controller can pull its images from private
// registries. The target namespace is created if it does not exist.
//
// Cleanup is not required: when the MCP is torn down or the chart namespace is
// removed, the copied secrets are garbage-collected with it.
func (r *OCMReconciler) replicateMCPImagePullSecrets(ctx context.Context, mcpCluster *clusters.Cluster, values *apiextensionsv1.JSON) error {
	helmValues, err := ExtractHelmValues(values)
	if err != nil {
		return err
	}
	if len(helmValues.Manager.ImagePullSecrets) == 0 {
		return nil
	}
	if mcpCluster == nil {
		return fmt.Errorf("mcp cluster is required to replicate image pull secrets but was nil")
	}

	platformClient := r.PlatformCluster.Client()
	mcpClient := mcpCluster.Client()

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: OcmSystemNamespace}}
	if _, err := ctrl.CreateOrUpdate(ctx, mcpClient, ns, func() error { return nil }); err != nil {
		return fmt.Errorf("failed to ensure namespace %q on mcp cluster: %w", OcmSystemNamespace, err)
	}

	for _, ref := range helmValues.Manager.ImagePullSecrets {
		source := &corev1.Secret{}
		sourceKey := client.ObjectKey{Name: ref.Name, Namespace: r.PodNamespace}
		if err := platformClient.Get(ctx, sourceKey, source); err != nil {
			return fmt.Errorf("failed to get image pull secret %q from namespace %q: %w", ref.Name, r.PodNamespace, err)
		}
		target := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      ref.Name,
				Namespace: OcmSystemNamespace,
			},
		}
		if _, err := ctrl.CreateOrUpdate(ctx, mcpClient, target, func() error {
			target.Data = source.Data
			target.Type = source.Type
			return nil
		}); err != nil {
			return fmt.Errorf("failed to replicate image pull secret %q to mcp namespace %q: %w", ref.Name, OcmSystemNamespace, err)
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

func (r *OCMReconciler) createOrUpdateHelmRelease(ctx context.Context, namespace string, values *apiextensionsv1.JSON, clusterCtx clusteraccess.ClusterContext) (*helmv2.HelmRelease, error) {
	helmRelease, err := r.createHelmRelease(namespace, values, clusterCtx)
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

func (r *OCMReconciler) createHelmRelease(namespace string, helmValues *apiextensionsv1.JSON, clusterCtx clusteraccess.ClusterContext) (*helmv2.HelmRelease, error) {
	return &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      HelmReleaseName,
			Namespace: namespace,
		},
		Spec: helmv2.HelmReleaseSpec{
			ReleaseName:      apiv1alpha1.DefaultReleaseName,
			Interval:         metav1.Duration{Duration: time.Minute},
			TargetNamespace:  OcmSystemNamespace,
			StorageNamespace: OcmSystemNamespace,
			Install: &helmv2.Install{
				CRDs:            helmv2.Create,
				CreateNamespace: true,
				Remediation: &helmv2.InstallRemediation{
					Retries: 3,
				},
			},
			Upgrade: &helmv2.Upgrade{
				CRDs:          helmv2.CreateReplace,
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
			Values: helmValues,
			KubeConfig: &meta.KubeConfigReference{
				SecretRef: &meta.SecretKeyReference{
					Name: clusterCtx.MCPAccessSecretKey.Name,
					Key:  "kubeconfig",
				},
			},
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
