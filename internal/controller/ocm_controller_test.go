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
	"errors"
	"strings"
	"testing"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/openmcp-project/controller-utils/pkg/clusters"
	ctrlutils "github.com/openmcp-project/controller-utils/pkg/controller"
	spruntime "github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/clusteraccess"
	libutils "github.com/openmcp-project/openmcp-operator/lib/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
		generation int64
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
		{
			name: "stalled carries stalled message",
			conditions: []metav1.Condition{
				{
					Type:    meta.ReadyCondition,
					Status:  metav1.ConditionFalse,
					Message: "install failed",
				},
				{
					Type:    meta.StalledCondition,
					Status:  metav1.ConditionTrue,
					Message: "install retries exhausted",
				},
			},
			wantPhase: apiv1alpha1.Failed,
			wantMsg:   "install retries exhausted",
		},
		{
			name:       "ready of an older generation",
			generation: 2,
			conditions: []metav1.Condition{
				{
					Type:               meta.ReadyCondition,
					Status:             metav1.ConditionTrue,
					ObservedGeneration: 1,
				},
			},
			wantPhase: apiv1alpha1.Progressing,
			wantMsg:   "Waiting for Flux to reconcile the latest changes",
		},
		{
			name:       "stalled of an older generation",
			generation: 2,
			conditions: []metav1.Condition{
				{
					Type:               meta.ReadyCondition,
					Status:             metav1.ConditionFalse,
					ObservedGeneration: 1,
				},
				{
					Type:               meta.StalledCondition,
					Status:             metav1.ConditionTrue,
					ObservedGeneration: 1,
				},
			},
			wantPhase: apiv1alpha1.Progressing,
			wantMsg:   "Waiting for Flux to reconcile the latest changes",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			phase, msg := resourceStatus(tc.generation, tc.conditions)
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

const (
	testOCMName      = "mcp-01"
	testOCMNamespace = "tenant"
	testOCMVersion   = "0.12.0"
)

func TestCreateOrUpdate_RequeuesWhileProgressing(t *testing.T) {
	const (
		currentRevision  = testOCMVersion + "@sha256:current"
		currentDigest    = "sha256:current"
		previousRevision = "0.0.9@sha256:previous"
		previousDigest   = "sha256:previous"
		// helm-controller records the whole revision as lastAttemptedRevisionDigest for a non-semver tag.
		latestRevision         = "latest@sha256:current"
		previousLatestRevision = "latest@sha256:previous"
	)
	readyConditions := []metav1.Condition{{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Reason: "Succeeded"}}
	stalledConditions := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Reason: "InstallFailed"},
		{Type: meta.StalledCondition, Status: metav1.ConditionTrue, Reason: "RetriesExceeded"},
	}
	stalledWithMessageConditions := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Reason: "InstallFailed", Message: "boom"},
		{Type: meta.StalledCondition, Status: metav1.ConditionTrue, Reason: "RetriesExceeded"},
	}
	tests := []struct {
		name             string
		ociConditions    []metav1.Condition
		ociRevision      string
		hrConditions     []metav1.Condition
		hrGeneration     int64
		hrDigest         string
		objConditions    []metav1.Condition
		wantRequeueAfter time.Duration
		wantPhase        string
		wantHRMsg        string // substring of the HelmRelease's message in the OCM object's status, if set
	}{
		{
			name:             "not ready requeues",
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
		},
		{
			name:             "only OCIRepository ready requeues",
			ociConditions:    readyConditions,
			ociRevision:      currentRevision,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
		},
		{
			name:             "only HelmRelease ready requeues",
			hrConditions:     readyConditions,
			hrDigest:         currentDigest,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
		},
		{
			name:             "HelmRelease ready for an older generation requeues",
			ociConditions:    readyConditions,
			ociRevision:      currentRevision,
			hrConditions:     readyConditions,
			hrGeneration:     1,
			hrDigest:         currentDigest,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
		},
		{
			name:             "HelmRelease ready for the previous chart requeues",
			ociConditions:    readyConditions,
			ociRevision:      currentRevision,
			hrConditions:     readyConditions,
			hrDigest:         previousDigest,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
		},
		{
			name:          "stalled HelmRelease doesn't requeue",
			ociConditions: readyConditions,
			ociRevision:   currentRevision,
			hrConditions:  stalledConditions,
			hrDigest:      currentDigest,
			wantPhase:     spruntime.StatusPhaseProgressing,
		},
		{
			name:          "HelmRelease stalled before any attempt doesn't requeue",
			ociConditions: readyConditions,
			ociRevision:   currentRevision,
			hrConditions:  stalledWithMessageConditions,
			wantPhase:     spruntime.StatusPhaseProgressing,
		},
		{
			name:             "HelmRelease stalled on the previous chart requeues",
			ociConditions:    readyConditions,
			ociRevision:      currentRevision,
			hrConditions:     stalledConditions,
			hrDigest:         previousDigest,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
		},
		{
			name:             "HelmRelease stalled on the previous chart keeps Flux's message",
			ociConditions:    readyConditions,
			ociRevision:      currentRevision,
			hrConditions:     stalledWithMessageConditions,
			hrDigest:         previousDigest,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
			wantHRMsg:        "Waiting for Flux to apply the current chart: boom",
		},
		{
			name:          "HelmRelease ready for the current chart of a non-semver tag doesn't requeue",
			ociConditions: readyConditions,
			ociRevision:   latestRevision,
			hrConditions:  readyConditions,
			hrDigest:      latestRevision,
			wantPhase:     spruntime.StatusPhaseReady,
		},
		{
			name:             "HelmRelease ready for the previous chart of a non-semver tag requeues",
			ociConditions:    readyConditions,
			ociRevision:      latestRevision,
			hrConditions:     readyConditions,
			hrDigest:         previousLatestRevision,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
		},
		{
			name:             "stalled HelmRelease while the OCIRepository is progressing requeues",
			ociRevision:      previousRevision,
			hrConditions:     stalledConditions,
			hrDigest:         previousDigest,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
		},
		{
			// Mirror of the case above: a stalled source can't be cleared by a progressing HelmRelease
			// waiting on it, so polling is futile. Surface the stall and stop requeuing.
			name:          "stalled OCIRepository while the HelmRelease is progressing doesn't requeue",
			ociConditions: stalledConditions,
			wantPhase:     spruntime.StatusPhaseProgressing,
		},
		{
			name:             "not ready for longer than slowCheckAfter requeues slower",
			objConditions:    []metav1.Condition{readyConditionSince(metav1.ConditionFalse, 2*slowCheckAfter)},
			wantRequeueAfter: slowCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
		},
		{
			name:             "no longer ready after being ready for long requeues fast",
			objConditions:    []metav1.Condition{readyConditionSince(metav1.ConditionTrue, 2*slowCheckAfter)},
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        spruntime.StatusPhaseProgressing,
		},
		{
			name:          "ready doesn't requeue",
			ociConditions: readyConditions,
			ociRevision:   currentRevision,
			hrConditions:  readyConditions,
			hrDigest:      currentDigest,
			wantPhase:     spruntime.StatusPhaseReady,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, sourcev1.AddToScheme(scheme))
			require.NoError(t, helmv2.AddToScheme(scheme))

			obj := &apiv1alpha1.OCM{
				ObjectMeta: metav1.ObjectMeta{Name: testOCMName, Namespace: testOCMNamespace},
				Spec:       apiv1alpha1.OCMSpec{Version: testOCMVersion},
				Status:     apiv1alpha1.OCMStatus{Conditions: tc.objConditions},
			}
			tenantNamespace, err := libutils.StableMCPNamespace(obj.Name, obj.Namespace)
			require.NoError(t, err)
			ociRepo := &sourcev1.OCIRepository{
				ObjectMeta: metav1.ObjectMeta{Name: OCIRepositoryName, Namespace: tenantNamespace},
				Status:     sourcev1.OCIRepositoryStatus{Conditions: tc.ociConditions},
			}
			if tc.ociRevision != "" {
				ociRepo.Status.Artifact = &meta.Artifact{Revision: tc.ociRevision}
			}
			platformClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(
					ociRepo,
					&helmv2.HelmRelease{
						ObjectMeta: metav1.ObjectMeta{Name: HelmReleaseName, Namespace: tenantNamespace, Generation: tc.hrGeneration},
						Status:     helmv2.HelmReleaseStatus{Conditions: tc.hrConditions, LastAttemptedRevisionDigest: tc.hrDigest},
					},
				).
				Build()
			pc := &apiv1alpha1.ProviderConfig{
				Spec: apiv1alpha1.ProviderConfigSpec{
					Versions: []apiv1alpha1.OCMVersion{{Version: testOCMVersion, ChartVersion: testOCMVersion}},
				},
			}
			r := &OCMReconciler{PlatformCluster: clusters.NewTestClusterFromClient("platform", platformClient)}

			res, err := r.CreateOrUpdate(context.Background(), obj, pc, clusteraccess.ClusterContext{MCPCluster: fakeMCPCluster(t, 0, nil)})
			require.NoError(t, err)
			assert.Equal(t, tc.wantRequeueAfter, res.RequeueAfter)
			assert.Equal(t, tc.wantPhase, obj.Status.Phase)
			if tc.wantHRMsg != "" {
				require.Len(t, obj.Status.Resources, 2)
				hrStatus := obj.Status.Resources[1]
				assert.Equal(t, "HelmRelease", hrStatus.Kind)
				assert.Equal(t, apiv1alpha1.Progressing, hrStatus.Phase)
				assert.Contains(t, hrStatus.Message, tc.wantHRMsg)
			}
		})
	}
}

// readyConditionSince returns the OCM object's Ready condition with the given status, last changed age ago.
func readyConditionSince(status metav1.ConditionStatus, age time.Duration) metav1.Condition {
	return metav1.Condition{
		Type:               spruntime.ServiceProviderConditionReady,
		Status:             status,
		Reason:             "Test",
		LastTransitionTime: metav1.NewTime(time.Now().Add(-age)),
	}
}

func TestArtifactDigest(t *testing.T) {
	assert.Equal(t, "sha256:abc", artifactDigest("0.1.0@sha256:abc"))
	assert.Equal(t, "sha256:abc", artifactDigest("sha256:abc"))
}

func TestAttemptedArtifact(t *testing.T) {
	tests := []struct {
		lastAttempted string
		revision      string
		want          bool
	}{
		{lastAttempted: "sha256:a", revision: "3.0.0@sha256:a", want: true},
		{lastAttempted: "latest@sha256:a", revision: "latest@sha256:a", want: true},
		{lastAttempted: "sha256:a", revision: "sha256:a", want: true},
		{lastAttempted: "sha256:b", revision: "latest@sha256:a", want: false},
		{lastAttempted: "sha256:b", revision: "3.0.0@sha256:a", want: false},
	}
	for _, tc := range tests {
		t.Run(tc.revision+" vs "+tc.lastAttempted, func(t *testing.T) {
			assert.Equal(t, tc.want, attemptedArtifact(tc.lastAttempted, tc.revision))
		})
	}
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
