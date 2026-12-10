# service-provider-ocm

An [openMCP](https://github.com/openmcp-project) Service Provider that installs and manages
[OCM K8s Toolkit](https://github.com/open-component-model/open-component-model/tree/main/kubernetes/controller) on
workload clusters via Flux HelmReleases.

[![REUSE status](https://api.reuse.software/badge/github.com/open-component-model/service-provider-ocm)](https://api.reuse.software/info/github.com/open-component-model/service-provider-ocm)

## How It Works

When an `OCM` resource is created on the onboarding cluster, the controller:

1. Resolves `spec.version` from the `OCM` resource against `spec.versions` in the `ProviderConfig`, which yields the chart URL, chart version, pull secret, and Helm values for that version
2. Replicates the version's chart pull secret into the tenant namespace and wires it into the `OCIRepository`
3. Creates a Flux `OCIRepository` pointing at the resolved chart URL and chart version
4. Creates a Flux `HelmRelease` that deploys the chart into `ocm-k8s-toolkit-system` on the workload cluster via a kubeconfig reference

## FIPS 140-3

The provider's release build enables FIPS support by default: the binary is static and built
with `GOFIPS140=certified`, which links the CMVP-certified
[Go Cryptographic Module](https://go.dev/doc/security/fips140) and turns FIPS mode on. The image
is based on Garden Linux FIPS. No separate FIPS image is required.

In the provider's startup logs, check `FIPS 140 verification started` for
`fipsEnforcedByBuild="true"` and `fips140.Enabled=true`. FIPS builds exit with an error
if FIPS mode is disabled.

The **installed OCM controller is a separate process**: official images since 0.20.0
also enable FIPS by default, but use the Go Cryptographic Module. See the
[OCM FIPS reference](https://ocm.software/docs/reference/standards-and-regulations/fips-140-3/)
for workload verification, constraints, and GPG/cosign boundaries. FIPS-enabled
components do not certify the whole deployment.

## Signatures

Released images and the OCM component version are signed keyless with
[Sigstore](https://www.sigstore.dev/) by the workflow that publishes them, and each image
carries its SBOMs as attestations. Verify an image with:

```shell
cosign verify \
  --certificate-identity https://github.com/open-component-model/service-provider-ocm/.github/workflows/publish.yaml@refs/tags/<version> \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  ghcr.io/open-component-model/images/service-provider-ocm:<version>
```

## API Reference

### OCM

The domain service API. Created on the onboarding cluster, one per tenant.

```yaml
apiVersion: ocm.services.open-control-plane.io/v1alpha1
kind: OCM
metadata:
  name: mcp-01 # must match the name of your ControlPlane (kubectl get controlplanes on the onboarding cluster)
  namespace: default
spec:
  version: v0.22.1
```

| Field          | Type     | Required | Description                                                                                            |
|----------------|----------|----------|--------------------------------------------------------------------------------------------------------|
| `spec.version` | `string` | yes      | The version to install. Must be one of the versions offered by `spec.versions` in the `ProviderConfig` |

_Note_: Any version a tenant may request has to be defined in the `ProviderConfig`. Requesting a
version that is not on offer leaves the resource in phase `Progressing` with the `Ready` condition
set to `False`, reason `ReconcileError`, and the available versions listed in its message. Nothing
progresses until the `OCM` resource or the `ProviderConfig` is corrected.

_Note_: The name of the object _**MUST**_ match the name of your ControlPlane (`kubectl get controlplanes` on the onboarding cluster), and it must live in the same namespace.

### ProviderConfig

Cluster-scoped operational configuration. Declares which versions of the ocm-k8s-toolkit
tenants may install, and the deployment artifacts each of those versions maps to.

```yaml
apiVersion: ocm.services.open-control-plane.io/v1alpha1
kind: ProviderConfig
metadata:
  name: ocm # This name here is important!
spec:
  pollInterval: 5m
  versions:
    - version: v0.11.0
      chartVersion: "0.11.0"
      chartURL: oci://ghcr.io/open-component-model/kubernetes/controller/chart
    # renovate: datasource=docker depName=ghcr.io/open-component-model/kubernetes/controller/chart
    - version: v0.22.1
      chartVersion: "0.22.1"
      chartURL: oci://ghcr.io/open-component-model/kubernetes/controller/chart
      chartPullSecret: my-registry-secret
      helmValues:
        manager:
          concurrency:
            resource: 10
          imagePullSecrets:
            - name: my-registry-secret
```

#### `spec`

| Field          | Type       | Required | Default | Description                                                                             |
|----------------|------------|----------|---------|-----------------------------------------------------------------------------------------|
| `versions`     | `array`    | yes      | —       | The versions of the ocm-k8s-toolkit that can be installed. Must have at least one entry |
| `pollInterval` | `duration` | no       | `1m`    | How often the controller polls for changes                                              |

A version item is defined as follows:

| Field             | Type     | Required | Default                                                          | Description                                                                                                                                                                           |
|-------------------|----------|----------|------------------------------------------------------------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `version`         | `string` | yes      | —                                                                | The tenant version this item defines. Compared against `OCM.spec.version`                                                                                                             |
| `chartVersion`    | `string` | yes      | —                                                                | The Helm chart tag to install. Need not equal `version`, the tenant version may have a `v` prefix or be a product version that differs from the chart tag                             |
| `chartURL`        | `string` | no       | `oci://ghcr.io/open-component-model/kubernetes/controller/chart` | OCI URL of the Helm chart (`oci://` prefix is added automatically if missing)                                                                                                         |
| `chartPullSecret` | `string` | no       | —                                                                | Name of a secret in the controller's namespace to replicate into the tenant namespace and set as `secretRef` on the `OCIRepository`. Must be of type `kubernetes.io/dockerconfigjson` |
| `helmValues`      | `object` | no       | —                                                                | Arbitrary Helm values passed directly to the HelmRelease. Secrets under `manager.imagePullSecrets` are replicated into the ocm-k8s-toolkit namespace on the control plane             |

Because every artifact is declared per version, two versions can point at different registries,
use different pull secrets, or have different Helm values.

Deleting an `OCM` resource does not require its version to still be on offer. It does block upgrades and re-reconciles
of instances still requesting it, so remove a version only once no instance references it.

## How the OCM K8s toolkit works

Check out the [Kubernetes Controllers concept](https://ocm.software/docs/concepts/kubernetes-controllers/) and our guides, e.g.
[Deploy Helm Charts](https://ocm.software/docs/getting-started/deploy-helm-charts/).

## Controllers on the platform cluster

The default `--service-controller-cluster=mcp` installs `ocm-k8s-toolkit` into `ocm-k8s-toolkit-system` on the MCP.
Use `--service-controller-cluster=platform` for an MCP API without worker nodes,
including a KCP workspace. This mode installs the `ocm-k8s-toolkit` controller pods into the
existing platform cluster's stable tenant namespace for the service instance. It does not request
or provision a workload cluster.

The platform cluster must run the Flux source and Helm controllers. The provider
needs write access to Namespaces, Secrets, and Flux resources in the instance namespace.
The MCP must already expose the `delivery.ocm.software` APIs. In this mode the `HelmRelease`
skips CRD installation and uses `opencontrolplane-runtime/pkg/serviceprovider/remoteplacement`
Kustomize post-renderers to strip chart-rendered `CustomResourceDefinition` and RBAC
resources (`ClusterRole`, `ClusterRoleBinding`, `Role`, `RoleBinding`), disable
ServiceAccount token automounting on the `control-plane=controller-manager` Deployment,
mount `sp-ocm-mcp-access` through `KUBECONFIG`, and annotate pods with
`open-control-plane.io/mcp-credential-hash` so pods roll out when credentials rotate.
Chart-specific settings for remote mode (such as disabling webhooks, deployers, and
leader election, which cannot read the disabled platform ServiceAccount namespace file)
are configured through `ProviderConfig.spec.versions[].helmValues`.
Any `manager.imagePullSecrets` are replicated into the instance namespace on the platform
cluster instead of the MCP.

Deletion still blocks while `Repository` resources remain on the MCP and uninstalls the
`HelmRelease` and `OCIRepository` before removing `sp-ocm-mcp-access`. Choose the placement
before installing a service; moving an existing installation between clusters is not a
supported migration operation.

## Shared onboarding mode

Set `--onboarding-kubeconfig-label=openmcp.cloud/onboarding-kubeconfig` to
watch labelled kubeconfig Secrets in the provider pod namespace. This uses the
kubeconfig provider from `multicluster-runtime`; it does not require a KCP-specific
provider in this binary. Leave the flag empty for the existing single onboarding
cluster mode.

Each Secret must have the selected label set to `"true"`, a `kubeconfig` data
entry, and a name equal to its globally unique onboarding namespace. Only `OCM`
objects in that namespace are accepted. The installation supplies and rotates the
credentials and removes the Secret after service cleanup. Use a separate
registration namespace for each provider and restrict Secret writes to the
registration owner.

This mode shares the service-provider process across tenants without combining
managed service instances. Combine it with `--service-controller-cluster=platform`
when tenant APIs have no worker nodes. The installation must provision the service
API before registration; the single-cluster `init` command is not used in this mode.

## Running E2E Tests

```shell
task test-e2e
```

## Support, Feedback, Contributing

This project is open to feature requests/suggestions, bug reports etc. via [GitHub issues](https://github.com/open-component-model/service-provider-ocm/issues). Contribution and feedback are encouraged and always welcome. For more information about how to contribute, the project structure, as well as additional contribution information, see our [Contribution Guidelines](CONTRIBUTING.md).

For the general OCM contribution process, see the
[OCM Contributing Guide](https://ocm.software/community/contributing/).

## Security / Disclosure

If you find any bug that may be a security problem, please follow the instructions in our [security policy](https://github.com/open-component-model/service-provider-ocm/security/policy) on how to report it. Please do not create GitHub issues for security-related doubts or problems.

## Code of Conduct

We as members, contributors, and leaders pledge to make participation in our community a harassment-free experience for everyone. By participating in this project, you agree to abide by the [Linux Foundation EU Code of Conduct](https://linuxfoundation.eu/policies/code-of-conduct).

## Licensing

Please see our [LICENSE](LICENSE) for copyright and license information.
Detailed information including third-party components and their licensing/copyright information is available
[via the REUSE tool](https://api.reuse.software/info/github.com/open-component-model/service-provider-ocm).

---

<p align="center"><img alt="Bundesministerium für Wirtschaft und Energie (BMWE)-EU funding logo" src="https://apeirora.eu/assets/img/BMWK-EU.png" width="400"/></p>
