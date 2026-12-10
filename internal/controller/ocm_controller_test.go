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
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/openmcp-project/controller-utils/pkg/clusters"
	ctrlutils "github.com/openmcp-project/controller-utils/pkg/controller"
	spruntime "github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/clusteraccess"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/remoteplacement"
	libutils "github.com/openmcp-project/openmcp-operator/lib/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	apiv1alpha1 "github.com/open-component-model/service-provider-ocm/api/v1alpha1"
)

func TestResourceStatus(t *testing.T) {
	tests := []struct {
		name       string
		conditions []metav1.Condition
		wantPhase  apiv1alpha1.InstancePhase
		wantMsg    string
	}{
		{
			name:       "no conditions",
			conditions: nil,
			wantPhase:  apiv1alpha1.Progressing,
			wantMsg:    "",
		},
		{
			name: "ready true",
			conditions: []metav1.Condition{
				{
					Type:    meta.ReadyCondition,
					Status:  metav1.ConditionTrue,
					Message: "stored artifact for revision abc123",
				},
			},
			wantPhase: apiv1alpha1.Ready,
			wantMsg:   "",
		},
		{
			name: "ready false carries message",
			conditions: []metav1.Condition{
				{
					Type:    meta.ReadyCondition,
					Status:  metav1.ConditionFalse,
					Message: "install retries exhausted",
				},
			},
			wantPhase: apiv1alpha1.Progressing,
			wantMsg:   "install retries exhausted",
		},
		{
			name: "ready unknown carries message",
			conditions: []metav1.Condition{
				{
					Type:    meta.ReadyCondition,
					Status:  metav1.ConditionUnknown,
					Message: "reconciliation in progress",
				},
			},
			wantPhase: apiv1alpha1.Progressing,
			wantMsg:   "reconciliation in progress",
		},
		{
			name: "ready missing among other conditions",
			conditions: []metav1.Condition{
				{
					Type:   meta.StalledCondition,
					Status: metav1.ConditionFalse,
				},
			},
			wantPhase: apiv1alpha1.Progressing,
			wantMsg:   "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			phase, msg := resourceStatus(tc.conditions)
			if phase != tc.wantPhase {
				t.Errorf("phase: got %q, want %q", phase, tc.wantPhase)
			}
			if msg != tc.wantMsg {
				t.Errorf("message: got %q, want %q", msg, tc.wantMsg)
			}
		})
	}
}

// fakeMCPCluster builds a cluster whose client answers a Repository list with the
// given behaviour: repoCount items, or listErr if non-nil.
func fakeMCPCluster(t *testing.T, repoCount int, listErr error) *clusters.Cluster {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				ul, ok := list.(*unstructured.UnstructuredList)
				if !ok {
					return c.List(ctx, list, opts...)
				}
				if listErr != nil {
					return listErr
				}
				for i := 0; i < repoCount; i++ {
					u := unstructured.Unstructured{}
					u.SetGroupVersionKind(schema.GroupVersionKind{Group: ocmAPIGroup, Version: ocmAPIVersion, Kind: "Repository"})
					u.SetName("repo-" + string(rune('a'+i)))
					ul.Items = append(ul.Items, u)
				}
				return nil
			},
		}).
		Build()
	return clusters.NewTestClusterFromClient("mcp", fakeClient)
}

func TestCountRepositories(t *testing.T) {
	tests := []struct {
		name      string
		repoCount int
		listErr   error
		want      int
		wantErr   bool
	}{
		{name: "none present", repoCount: 0, want: 0},
		{name: "some present", repoCount: 3, want: 3},
		{
			name:    "ocm CRD not installed -> treated as none",
			listErr: &apimeta.NoKindMatchError{GroupKind: schema.GroupKind{Group: ocmAPIGroup, Kind: "Repository"}},
			want:    0,
		},
		{
			name:    "unexpected error propagates",
			listErr: errors.New("boom"),
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := &OCMReconciler{}
			got, err := r.countRepositories(context.Background(), fakeMCPCluster(t, tc.repoCount, tc.listErr))
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCreateOrUpdate_UnknownVersion(t *testing.T) {
	obj := &apiv1alpha1.OCM{
		ObjectMeta: metav1.ObjectMeta{Name: "mcp-01", Namespace: "tenant"},
		Spec:       apiv1alpha1.OCMSpec{Version: "9.9.9"},
	}
	pc := &apiv1alpha1.ProviderConfig{
		Spec: apiv1alpha1.ProviderConfigSpec{
			Versions: []apiv1alpha1.OCMVersion{{Version: "0.12.0", ChartVersion: "0.12.0"}},
		},
	}
	r := &OCMReconciler{}

	res, err := r.CreateOrUpdate(context.Background(), obj, pc, clusteraccess.ClusterContext{})
	require.NoError(t, err)
	assert.Zero(t, res.RequeueAfter)
	assert.Equal(t, spruntime.StatusPhaseProgressing, obj.Status.Phase)

	cond := apimeta.FindStatusCondition(obj.Status.Conditions, spruntime.ServiceProviderConditionReady)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, conditionReasonError, cond.Reason)
	assert.Contains(t, cond.Message, `"9.9.9"`)
	assert.Contains(t, cond.Message, "available versions are: 0.12.0")
}

func TestDelete_VersionRemovedFromProviderConfig(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, sourcev1.AddToScheme(scheme))
	require.NoError(t, helmv2.AddToScheme(scheme))

	tenantNamespace, err := libutils.StableMCPNamespace("mcp-01", "tenant")
	require.NoError(t, err)

	platformClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(
			&sourcev1.OCIRepository{ObjectMeta: metav1.ObjectMeta{Name: OCIRepositoryName, Namespace: tenantNamespace}},
			&helmv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{Name: HelmReleaseName, Namespace: tenantNamespace}},
		).
		Build()

	obj := &apiv1alpha1.OCM{
		ObjectMeta: metav1.ObjectMeta{Name: "mcp-01", Namespace: "tenant"},
		Spec:       apiv1alpha1.OCMSpec{Version: "0.12.0"},
	}
	r := &OCMReconciler{PlatformCluster: clusters.NewTestClusterFromClient("platform", platformClient)}
	clusterCtx := clusteraccess.ClusterContext{MCPCluster: fakeMCPCluster(t, 0, nil)}

	res, err := r.Delete(context.Background(), obj, &apiv1alpha1.ProviderConfig{}, clusterCtx)
	require.NoError(t, err)
	assert.Zero(t, res.RequeueAfter)
	assert.Nil(t, obj.Status.Resources)

	for _, key := range []client.ObjectKey{
		{Name: OCIRepositoryName, Namespace: tenantNamespace},
		{Name: HelmReleaseName, Namespace: tenantNamespace},
	} {
		err := platformClient.Get(context.Background(), key, &unstructured.Unstructured{})
		assert.Error(t, err, "object %q should be gone", key)
	}
}

func TestDelete_RequeuesWhileObjectsRemain(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, sourcev1.AddToScheme(scheme))
	require.NoError(t, helmv2.AddToScheme(scheme))

	platformClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
				return nil
			},
			// Object accepted the delete but is held by a finalizer: it is still there.
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return nil
			},
		}).
		Build()

	obj := &apiv1alpha1.OCM{ObjectMeta: metav1.ObjectMeta{Name: "mcp-01", Namespace: "tenant"}}
	r := &OCMReconciler{PlatformCluster: clusters.NewTestClusterFromClient("platform", platformClient)}
	clusterCtx := clusteraccess.ClusterContext{MCPCluster: fakeMCPCluster(t, 0, nil)}

	res, err := r.Delete(context.Background(), obj, &apiv1alpha1.ProviderConfig{}, clusterCtx)
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter, "deletion must be re-checked while objects remain")
	assert.NotNil(t, obj.Status.Resources, "managed resources stay reported while terminating")
}

func TestPrefixSecretName(t *testing.T) {
	empty, err := prefixSecretName("")
	require.NoError(t, err)
	assert.Empty(t, empty, "no chart pull secret configured yields no name")

	name, err := prefixSecretName("regcred")
	require.NoError(t, err)
	assert.Equal(t, secretNamePrefix+"regcred", name)

	long, err := prefixSecretName(strings.Repeat("a", 100))
	require.NoError(t, err)
	assert.LessOrEqual(t, len(long), ctrlutils.K8sMaxNameLength)
}

func TestDelete_BlockedByRepositories(t *testing.T) {
	obj := &apiv1alpha1.OCM{
		ObjectMeta: metav1.ObjectMeta{Name: "mcp-01", Namespace: "tenant"},
	}
	r := &OCMReconciler{}
	clusterCtx := clusteraccess.ClusterContext{MCPCluster: fakeMCPCluster(t, 2, nil)}

	res, err := r.Delete(context.Background(), obj, &apiv1alpha1.ProviderConfig{}, clusterCtx)
	require.NoError(t, err)

	// Deletion is held: we requeue instead of tearing down and dropping the finalizer.
	assert.Equal(t, deletionBlockedRequeue, res.RequeueAfter)
	assert.Equal(t, spruntime.StatusPhaseTerminating, obj.Status.Phase)

	cond := apimeta.FindStatusCondition(obj.Status.Conditions, spruntime.ServiceProviderConditionReady)
	require.NotNil(t, cond)
	assert.Contains(t, cond.Message, "deletion blocked")
	assert.Contains(t, cond.Message, "2 ocm Repository")
}

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, sourcev1.AddToScheme(scheme))
	require.NoError(t, helmv2.AddToScheme(scheme))
	require.NoError(t, apiv1alpha1.AddToScheme(scheme))
	return scheme
}

func TestCreateOrUpdate_MCPPlacement(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme(t)

	obj := &apiv1alpha1.OCM{
		ObjectMeta: metav1.ObjectMeta{Name: "mcp-01", Namespace: "tenant-a"},
		Spec:       apiv1alpha1.OCMSpec{Version: "0.24.0"},
	}
	tenantNS, err := libutils.StableMCPNamespace(obj.Name, obj.Namespace)
	require.NoError(t, err)

	chartSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "chart-pull", Namespace: "provider-ns"},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{".dockerconfigjson": []byte(`{"auths":{}}`)},
	}
	imgSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "img-pull", Namespace: "provider-ns"},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{".dockerconfigjson": []byte(`{"auths":{"img":{}}}`)},
	}
	accessSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "mcp-access", Namespace: tenantNS},
		Data:       map[string][]byte{"kubeconfig": []byte("kubeconfig-mcp")},
	}

	platformClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(chartSecret, imgSecret, accessSecret).Build()
	mcpClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	r := &OCMReconciler{
		PlatformCluster: clusters.NewTestClusterFromClient("platform", platformClient),
		PodNamespace:    "provider-ns",
		Placement:       remoteplacement.PlacementMCP,
	}
	rawValues := []byte(`{"manager":{"concurrency":{"resource":5},"imagePullSecrets":[{"name":"img-pull"}]}}`)
	pc := &apiv1alpha1.ProviderConfig{
		Spec: apiv1alpha1.ProviderConfigSpec{
			Versions: []apiv1alpha1.OCMVersion{
				{
					Version:         "0.24.0",
					ChartVersion:    "0.24.0",
					ChartPullSecret: "chart-pull",
					HelmValues:      &apiextensionsv1.JSON{Raw: rawValues},
				},
			},
		},
	}
	clusterCtx := clusteraccess.ClusterContext{
		MCPCluster:         clusters.NewTestClusterFromClient("mcp", mcpClient),
		MCPAccessSecretKey: client.ObjectKeyFromObject(accessSecret),
	}

	_, err = r.CreateOrUpdate(ctx, obj, pc, clusterCtx)
	require.NoError(t, err)

	// HelmRelease targets the MCP via KubeConfig with upstream defaults.
	hr := &helmv2.HelmRelease{}
	require.NoError(t, platformClient.Get(ctx, client.ObjectKey{Namespace: tenantNS, Name: HelmReleaseName}, hr))
	assert.Equal(t, apiv1alpha1.DefaultReleaseName, hr.Spec.ReleaseName)
	assert.Equal(t, OcmSystemNamespace, hr.Spec.TargetNamespace)
	assert.Equal(t, OcmSystemNamespace, hr.Spec.StorageNamespace)
	require.NotNil(t, hr.Spec.KubeConfig)
	assert.Equal(t, "mcp-access", hr.Spec.KubeConfig.SecretRef.Name)
	assert.Equal(t, "kubeconfig", hr.Spec.KubeConfig.SecretRef.Key)
	assert.Equal(t, helmv2.Create, hr.Spec.Install.CRDs)
	assert.True(t, hr.Spec.Install.CreateNamespace)
	assert.Equal(t, helmv2.CreateReplace, hr.Spec.Upgrade.CRDs)
	assert.Empty(t, hr.Spec.PostRenderers)
	assert.JSONEq(t, string(rawValues), string(hr.Spec.Values.Raw))

	// Image pull secret replicated to MCP ocm-k8s-toolkit-system namespace, not platform tenantNS.
	mcpImgSecret := &corev1.Secret{}
	require.NoError(t, mcpClient.Get(ctx, client.ObjectKey{Namespace: OcmSystemNamespace, Name: "img-pull"}, mcpImgSecret))
	assert.Equal(t, imgSecret.Data, mcpImgSecret.Data)
	assert.True(t, apierrors.IsNotFound(platformClient.Get(ctx, client.ObjectKey{Namespace: tenantNS, Name: "img-pull"}, &corev1.Secret{})))

	// No remote credential copy created in MCP mode.
	assert.True(t, apierrors.IsNotFound(platformClient.Get(ctx, client.ObjectKey{Namespace: tenantNS, Name: RemoteCredentialName}, &corev1.Secret{})))
}

func TestCreateOrUpdate_PlatformPlacement_AndRotation(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme(t)

	obj := &apiv1alpha1.OCM{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "tenant-a"},
		Spec:       apiv1alpha1.OCMSpec{Version: "0.24.0"},
	}
	tenantNS, err := libutils.StableMCPNamespace(obj.Name, obj.Namespace)
	require.NoError(t, err)

	chartSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "chart-pull", Namespace: "provider-ns"},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{".dockerconfigjson": []byte(`{"auths":{}}`)},
	}
	imgSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "img-pull", Namespace: "provider-ns"},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{".dockerconfigjson": []byte(`{"auths":{"img":{}}}`)},
	}
	accessSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "mcp-access", Namespace: tenantNS},
		Data:       map[string][]byte{"kubeconfig": []byte("kubeconfig-v1")},
	}

	platformClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(chartSecret, imgSecret, accessSecret).Build()
	mcpClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	r := &OCMReconciler{
		PlatformCluster: clusters.NewTestClusterFromClient("platform", platformClient),
		PodNamespace:    "provider-ns",
		Placement:       remoteplacement.PlacementPlatform,
	}
	pc := &apiv1alpha1.ProviderConfig{
		Spec: apiv1alpha1.ProviderConfigSpec{
			Versions: []apiv1alpha1.OCMVersion{
				{
					Version:         "0.24.0",
					ChartVersion:    "0.24.0",
					ChartPullSecret: "chart-pull",
					HelmValues: &apiextensionsv1.JSON{
						Raw: []byte(`{"manager":{"concurrency":{"resource":10},"imagePullSecrets":[{"name":"img-pull"}]}}`),
					},
				},
			},
		},
	}
	clusterCtx := clusteraccess.ClusterContext{
		MCPCluster:         clusters.NewTestClusterFromClient("mcp", mcpClient),
		MCPAccessSecretKey: client.ObjectKeyFromObject(accessSecret),
	}

	// 1. Initial reconcile creates tenant namespace, copies credential + pull secrets, configures remote HelmRelease.
	_, err = r.CreateOrUpdate(ctx, obj, pc, clusterCtx)
	require.NoError(t, err)

	ns := &corev1.Namespace{}
	require.NoError(t, platformClient.Get(ctx, client.ObjectKey{Name: tenantNS}, ns))

	copiedCred := &corev1.Secret{}
	require.NoError(t, platformClient.Get(ctx, client.ObjectKey{Namespace: tenantNS, Name: RemoteCredentialName}, copiedCred))
	assert.Equal(t, corev1.SecretTypeOpaque, copiedCred.Type)
	assert.Equal(t, []byte("kubeconfig-v1"), copiedCred.Data["kubeconfig"])

	// Chart pull secret copied with prefix into tenantNS.
	copiedChartSecret := &corev1.Secret{}
	require.NoError(t, platformClient.Get(ctx, client.ObjectKey{Namespace: tenantNS, Name: secretNamePrefix + "chart-pull"}, copiedChartSecret))
	assert.Equal(t, chartSecret.Data, copiedChartSecret.Data)

	// Image pull secret copied to platform tenantNS, NOT to MCP ocm-k8s-toolkit-system.
	platformImgSecret := &corev1.Secret{}
	require.NoError(t, platformClient.Get(ctx, client.ObjectKey{Namespace: tenantNS, Name: "img-pull"}, platformImgSecret))
	assert.Equal(t, imgSecret.Data, platformImgSecret.Data)
	assert.True(t, apierrors.IsNotFound(mcpClient.Get(ctx, client.ObjectKey{Namespace: OcmSystemNamespace, Name: "img-pull"}, &corev1.Secret{})))
	assert.True(t, apierrors.IsNotFound(mcpClient.Get(ctx, client.ObjectKey{Name: OcmSystemNamespace}, &corev1.Namespace{})))

	hr := &helmv2.HelmRelease{}
	require.NoError(t, platformClient.Get(ctx, client.ObjectKey{Namespace: tenantNS, Name: HelmReleaseName}, hr))
	assert.Nil(t, hr.Spec.KubeConfig)
	assert.Equal(t, fmt.Sprintf("%s-ocm", tenantNS), hr.Spec.ReleaseName)
	assert.Equal(t, tenantNS, hr.Spec.TargetNamespace)
	assert.Equal(t, tenantNS, hr.Spec.StorageNamespace)
	assert.Equal(t, helmv2.Skip, hr.Spec.Install.CRDs)
	assert.False(t, hr.Spec.Install.CreateNamespace)
	assert.Equal(t, helmv2.Skip, hr.Spec.Upgrade.CRDs)
	require.Len(t, hr.Spec.PostRenderers, 1)
	require.Len(t, hr.Spec.PostRenderers[0].Kustomize.Patches, 6)
	assert.Equal(t, "CustomResourceDefinition", hr.Spec.PostRenderers[0].Kustomize.Patches[0].Target.Kind)
	assert.Contains(t, hr.Spec.PostRenderers[0].Kustomize.Patches[0].Patch, "$patch: delete")
	assert.Equal(t, remoteDeploymentLabelSelector, hr.Spec.PostRenderers[0].Kustomize.Patches[5].Target.LabelSelector)

	expectedHashV1 := fmt.Sprintf("%x", sha256.Sum256([]byte("kubeconfig-v1")))
	assert.Contains(t, hr.Spec.PostRenderers[0].Kustomize.Patches[5].Patch, expectedHashV1)
	assert.Contains(t, hr.Spec.PostRenderers[0].Kustomize.Patches[5].Patch, `"name":"manager"`)

	// ProviderConfig Helm values pass through unchanged.
	var parsedValues map[string]any
	require.NoError(t, json.Unmarshal(hr.Spec.Values.Raw, &parsedValues))
	mgrVals := parsedValues["manager"].(map[string]any)
	assert.Equal(t, float64(10), mgrVals["concurrency"].(map[string]any)["resource"])

	// 2. Credential rotation updates copied Secret and postRenderer annotation hash.
	accessSecret.Data["kubeconfig"] = []byte("kubeconfig-v2")
	require.NoError(t, platformClient.Update(ctx, accessSecret))
	_, err = r.CreateOrUpdate(ctx, obj, pc, clusterCtx)
	require.NoError(t, err)

	require.NoError(t, platformClient.Get(ctx, client.ObjectKey{Namespace: tenantNS, Name: RemoteCredentialName}, copiedCred))
	assert.Equal(t, []byte("kubeconfig-v2"), copiedCred.Data["kubeconfig"])

	require.NoError(t, platformClient.Get(ctx, client.ObjectKey{Namespace: tenantNS, Name: HelmReleaseName}, hr))
	expectedHashV2 := fmt.Sprintf("%x", sha256.Sum256([]byte("kubeconfig-v2")))
	assert.Contains(t, hr.Spec.PostRenderers[0].Kustomize.Patches[5].Patch, expectedHashV2)

	// 3. Missing kubeconfig bytes returns an error.
	accessSecret.Data["kubeconfig"] = nil
	require.NoError(t, platformClient.Update(ctx, accessSecret))
	_, err = r.CreateOrUpdate(ctx, obj, pc, clusterCtx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not contain kubeconfig")
}

func TestDelete_PlatformPlacement_CredentialRetention(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme(t)

	obj := &apiv1alpha1.OCM{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "tenant-a"},
		Spec:       apiv1alpha1.OCMSpec{Version: "0.24.0"},
	}
	tenantNS, err := libutils.StableMCPNamespace(obj.Name, obj.Namespace)
	require.NoError(t, err)

	ociRepo := &sourcev1.OCIRepository{
		ObjectMeta: metav1.ObjectMeta{
			Name:       OCIRepositoryName,
			Namespace:  tenantNS,
			Finalizers: []string{"finalizers.fluxcd.io"},
		},
	}
	helmRel := &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:       HelmReleaseName,
			Namespace:  tenantNS,
			Finalizers: []string{"finalizers.fluxcd.io"},
		},
	}
	credSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      RemoteCredentialName,
			Namespace: tenantNS,
		},
		Data: map[string][]byte{"kubeconfig": []byte("kubeconfig-v1")},
	}

	platformClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ociRepo, helmRel, credSecret).Build()
	r := &OCMReconciler{
		PlatformCluster: clusters.NewTestClusterFromClient("platform", platformClient),
		Placement:       remoteplacement.PlacementPlatform,
	}

	// 1. Blocked while Repository exists on MCP: nothing is deleted.
	res, err := r.Delete(ctx, obj, &apiv1alpha1.ProviderConfig{}, clusteraccess.ClusterContext{MCPCluster: fakeMCPCluster(t, 1, nil)})
	require.NoError(t, err)
	assert.Equal(t, deletionBlockedRequeue, res.RequeueAfter)
	gotHR := &helmv2.HelmRelease{}
	require.NoError(t, platformClient.Get(ctx, client.ObjectKeyFromObject(helmRel), gotHR))
	assert.True(t, gotHR.DeletionTimestamp.IsZero())
	gotCred := &corev1.Secret{}
	require.NoError(t, platformClient.Get(ctx, client.ObjectKeyFromObject(credSecret), gotCred))
	assert.True(t, gotCred.DeletionTimestamp.IsZero())

	// 2. Repositories removed: HelmRelease and OCIRepository are deleted but held by finalizers -> credential MUST be retained.
	emptyMCP := clusteraccess.ClusterContext{MCPCluster: fakeMCPCluster(t, 0, nil)}
	res, err = r.Delete(ctx, obj, &apiv1alpha1.ProviderConfig{}, emptyMCP)
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter)

	require.NoError(t, platformClient.Get(ctx, client.ObjectKeyFromObject(credSecret), gotCred))
	assert.True(t, gotCred.DeletionTimestamp.IsZero(), "sp-ocm-mcp-access must be retained while HelmRelease/OCIRepository remain")

	// 3. Clear HelmRelease finalizer only: OCIRepository still remains -> credential MUST still be retained.
	require.NoError(t, platformClient.Get(ctx, client.ObjectKeyFromObject(helmRel), gotHR))
	gotHR.Finalizers = nil
	require.NoError(t, platformClient.Update(ctx, gotHR))

	res, err = r.Delete(ctx, obj, &apiv1alpha1.ProviderConfig{}, emptyMCP)
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter)
	require.NoError(t, platformClient.Get(ctx, client.ObjectKeyFromObject(credSecret), gotCred))
	assert.True(t, gotCred.DeletionTimestamp.IsZero(), "sp-ocm-mcp-access must be retained while OCIRepository remains")

	// 4. Clear OCIRepository finalizer: once both are gone, Delete removes sp-ocm-mcp-access and finishes cleanly.
	gotOCI := &sourcev1.OCIRepository{}
	require.NoError(t, platformClient.Get(ctx, client.ObjectKeyFromObject(ociRepo), gotOCI))
	gotOCI.Finalizers = nil
	require.NoError(t, platformClient.Update(ctx, gotOCI))

	res, err = r.Delete(ctx, obj, &apiv1alpha1.ProviderConfig{}, emptyMCP)
	require.NoError(t, err)
	assert.Zero(t, res.RequeueAfter)
	assert.Nil(t, obj.Status.Resources)
	assert.True(t, apierrors.IsNotFound(platformClient.Get(ctx, client.ObjectKeyFromObject(credSecret), &corev1.Secret{})))
}
