# cluster-manager

[![CircleCI](https://dl.circleci.com/status-badge/img/gh/giantswarm/cluster-manager/tree/main.svg?style=shield)](https://dl.circleci.com/status-badge/redirect/gh/giantswarm/cluster-manager/tree/main)

cluster-manager lets agents and people on the Agent Platform create and remove workload clusters,
GPU node pools and model serving on a Giant Swarm installation. It is a Go MCP server, registered
with muster, which agents and the portal call on behalf of the signed-in person. Every
Kubernetes call is made with the caller's own token, so the caller's RBAC decides what a tool may
read or change. There is no REST API.

## Tools

Through muster the tools appear as `x_cluster-manager_<tool>`. [docs/tools.md](docs/tools.md) shows every tool's description and input schema as a model reads them (`make tools-doc`).

The [model cache](docs/model-cache.md) page explains what a cluster's model cache costs and how
the tools report and change it. [Write tools](docs/write-tools.md) covers `dryRun`, the `apply` and
`commit` modes, the time budget of an apply and the order of a teardown. [Chart registries](docs/registries.md)
covers the registries cluster-manager reads charts from, their credentials, and the tools that read
an app chart's versions, default values and values schema.
[App deployments](docs/app-deployments.md) covers `deploy_app` and the tools that list, read, check and
delete app deployments.

### A workload cluster's prerequisites

A GPU pool on a workload cluster needs two things of the cluster's values, which
`create_node_pool` checks first — dry run included, before anything of the cluster is read — and
refuses once, naming every one missing with the values to add:

- **`global.connectivity.baseDomain`**, the installation's base domain, for the pool's bootstrap.
  cluster-manager reads the cluster's effective values: its own (the HelmRelease's, or the App's
  values ConfigMaps) over the installation's cluster values that every organization's namespace
  carries (`cluster-app-installation-values`). A cluster made by `kubectl gs template cluster`
  gets them through app-operator's catalog layer, which cluster-manager does not read; their copy in
  the organization's namespace stands in for it. Neither carrying a base domain is the refusal.
- **An apiserver that trusts the installation's identity provider**: cluster-manager reads the
  cluster as you with the installation's Dex `id_token`, so the cluster's
  `global.controlPlane.oidc` names the Dex issuer with the audience the installation's apiserver
  accepts (`--cluster-oidc-client-id`) — the plain block, or with `structuredAuthentication.enabled`
  one entry of its `issuers`. `kubectl gs template cluster` sets none. Checked when the server knows
  its provider (Dex with `--cluster-oidc-client-id`); `create_cluster` composes it into every cluster
  it makes. For a cluster made otherwise, add to its user values (`<name>-userconfig`), with the
  issuer the refusal names:

  ```yaml
  global:
    controlPlane:
      oidc:
        issuerUrl: https://dex.<installation base domain>
        clientId: dex-k8s-authenticator
        usernameClaim: email
        groupsClaim: groups
  ```

  The change rolls the cluster's control plane (about 15 minutes); re-run once it is done.

## Delivery

Giant Swarm installations enforce Flux multi-tenancy on every HelmRelease outside the platform's
namespaces (the `flux-multi-tenancy` Kyverno policy, admission-enforced, on `org-<org>` among
others): a release carries `spec.serviceAccountName` or `spec.kubeConfig.secretRef.name`, and leaves
its namespace (`targetNamespace`, `storageNamespace`) only through a kubeconfig. The releases
cluster-manager composes take the two shapes the fleet's own releases in `org-<org>` take, by what
they render — for the installation's own cluster exactly as for a workload cluster:

| release | objects live | delivery |
|---|---|---|
| `<cluster>` (the cluster itself, `create_cluster`) | in `org-<org>` on the installation (the Cluster API objects the release chart renders) | `serviceAccountName: automation`, as the pool release |
| `<cluster>-gpu-operator` | on the cluster, in `kube-system` | `kubeConfig.secretRef.name: <cluster>-kubeconfig` — the cluster's Cluster API kubeconfig Secret, which exists for the installation's own cluster too and points at its own API server |
| `<cluster>-<pool>` | in `org-<org>` on the installation (the Cluster API objects) | `serviceAccountName: automation` — the org's tenant ServiceAccount (`--tenant-service-account` / `flux.tenantServiceAccount`; empty renders none, for a lab without the policy) |
| `<cluster>-agent-platform` | in `org-<org>` on the installation (the meta chart's child HelmReleases and OCIRepositories) | `serviceAccountName: automation`; the target knob `gitops.target.kubeConfig.secretRef.name: <cluster>-kubeconfig` in its values puts the kubeconfig on every child, which then installs into the cluster |

The dry run cannot see admission, so the goldens hold the policy's constraint on every composed
HelmRelease.

## Running

```sh
cluster-manager serve --kubeconfig ~/.kube/config
```

Every flag has an environment variable named next to it in `--help`; flags win. OAuth is
configured by mcp-oauth's `OAUTH_*` variables (`OAUTH_ISSUER`, `OAUTH_PROVIDER`,
`OAUTH_DEX_ISSUER_URL`, `OAUTH_DEX_CLIENT_ID`, `OAUTH_DEX_CLIENT_SECRET_FILE`, `OAUTH_DEX_CA_FILE`,
`OAUTH_TRUSTED_ISSUERS`, …); the `--oauth-*`, `--dex-*`, `--google-*` flags and their variables
still map onto them for one more release and log a deprecation warning. The chart in
`helm/cluster-manager` renders the Deployment, the Service, the `MCPServer` CR for muster and,
with `oauth.enabled`, those variables from the platform identity contract (`global.identity`).
It lists the IdP in `OAUTH_TRUSTED_ISSUERS` as the OpenID Provider people sign in with
(`openIDProvider`), accepting its ID tokens for the platform's OAuth client plus the
MCPServer's `requiredAudiences`; any other audience is refused with 401. The chart's values
follow mcp-oauth's layout for MCP servers (`oauth.resourceServer`, `oauth.authorizationServer`);
the earlier `oauth.*` keys still work for one more release and the release notes name each one
that is set.

OAuth client registration uses CIMD by default, with DCR as a deprecated fallback; see
[OAuth client registration](docs/oauth-client-registration.md) for registration, consent, egress
and TLS configuration.

Upgrading: see [UPGRADE.md](UPGRADE.md) for what each release asks of an operator.

Traces go out over OTLP when `OTEL_EXPORTER_OTLP_ENDPOINT` is set (the chart's
`observability.otel.endpoint`); the standard `OTEL_*` variables configure the exporter and the
sampler. Spans: `POST /mcp`, `mcp.<method>` per JSON-RPC request (`gen_ai.tool.name` on
`mcp.tools/call`) and `tool.<name>` per tool handler.

## Development

```sh
make build-linux-amd64   # the binary the Dockerfile expects
go test ./...
make helm-lint helm-template
```

Releases are automatic: every merge to `main` is tagged from Conventional Commits and CircleCI
publishes the image to `gsoci.azurecr.io/giantswarm/cluster-manager` and the chart to the
Giant Swarm catalog.

## Commit mode

`create_node_pool` and `delete_node_pool` with `mode: commit` write the releases apply would land
as files into the repository that owns the cluster and open one pull request as the caller:

- **Where.** The Flux Kustomization that lists the cluster's HelmRelease or App (named like the
  cluster), else the Cluster, in its inventory; the Kustomization's GitRepository and `spec.path` name
  the repository, branch and directory (`list_clusters`' `commitTarget`). The files go to
  `<path>/cluster-manager/`: one file per release (`<release>.yaml`, the OCIRepository and the
  HelmRelease), the pool's registry credentials in `<release>-values-secret.enc.yaml` encrypted for the
  age recipients the repository's `.sops.yaml` names for the path (a repository without age recipients
  for it is refused), and a kustomization file listing them. A kustomization file is
  `kustomization.yaml`, `kustomization.yml` or `Kustomization`: an existing one is edited, and a new
  one is `kustomization.yaml`. A parent directory with its own kustomization file gets the
  `cluster-manager` entry unless its `resources` or its `bases` lists the directory already; without
  one Flux generates it and includes the directory by itself.
- **Which labels count.** An object's Flux labels count only when the Kustomization they name lists
  the object in its inventory; [docs/commit-mode.md](docs/commit-mode.md) has the rule and each answer.
- **No substitution from ConfigMaps or Secrets.** `create_node_pool` and `create_cluster` refuse a
  commit target whose Kustomization sets `spec.postBuild.substituteFrom`, before they fetch the
  person's GitHub grant; the removals are not refused
  ([docs/commit-mode.md](docs/commit-mode.md#no-substitution-from-configmaps-or-secrets)).
- **As whom.** With chart `github.enabled` and `github.tokenExchange`, the registration stays the
  forwarded ID token and only a commit asks for GitHub: the server fetches the person's App user token
  from muster's RFC 8693 broker for that call (audience `github.tokenExchange.audience`), verifies it with
  `GET /user` and opens the pull request with it; without the person's grant it answers `grant_required`
  naming that audience, which the MCPServer lists under `auth.providerApps`, so muster answers with that
  App's sign-in link. `github.enabled` without `github.tokenExchange` fails the chart. `get_info`
  answers `modes.commit: true` with the exchange. A delegated caller (a token with `act`, an agent acting for the person) is refused a
  commit as forbidden.
- **Known limits of the token exchange.** With `auth.providerApps`, muster still attaches the person's
  App token to every call, not only to commits, until giantswarm/giantswarm#39227. Fetching the grant
  from muster's broker is a temporary deviation from MCP 2025-11-25 (a server holds no credential it was
  not issued), decided in giantswarm/giantswarm#39213; the exit is the server holding its own grant
  through URL elicitation and ID-JAG (giantswarm/giantswarm#39102).
- **What the answer says.** `commit{repository, base, directory, kustomization, prune, branch, files[],
  pullRequest, number, author, liveSteps[]}`; `dryRun` shows every file with its content (a secret file
  without) and opens nothing; a re-run whose files the base already carries opens nothing. The kserve
  backend registration is model-manager's runtime state on the installation, not a file of the cluster's
  repository: it is written live, as in apply.
- **Conflicts with the repository.** Every tool in mode `commit` refuses a directory it writes to
  that has two kustomization files, which Kustomize refuses to build: keep one there. A file the
  change adds that the base got after the plan is refused before anything is written to the
  repository: call again. A live write of the same call (the kserve backend registration) is done by
  then, and the next call does it again.
- **A new cluster.** `create_cluster` with `mode: commit` follows the cluster's `Organization` CR to
  the Flux Kustomization that lists it in its inventory and that Kustomization's GitRepository and
  `spec.path` (a gitops-template root). The files go to `organizations/<org>/workload-clusters/`. `<name>/` holds the
  objects apply would create, one file each, and its own kustomization file. `<name>.yaml` is the
  cluster's Flux Kustomization `<installation>-clusters-<name>`, which builds `<name>/` with the
  organization Kustomization's source, service account, interval, timeout and decryption, and prunes.
  The entry for `<name>.yaml` goes into the kustomization file of `workload-clusters/`, and a
  `kustomization.yaml` is created there when it has none. An Organization that no Kustomization reconciles is refused, and so is a root without
  `organizations/<org>/`. The cluster's node pools then go in mode commit to
  `<name>/cluster-manager/`, as for any cluster.
- **A cluster's removal.** `delete_cluster` with `mode: commit` removes `<name>/`, `<name>.yaml` and
  its entry in one pull request, and removes the kserve backend registration live. A cluster the
  repository does not carry is refused: remove it in mode `apply`. When the organization's
  Kustomization prunes, the merge removes the cluster's Kustomization, and with it the cluster. When it
  does not, `liveSteps` names `delete_cluster` in mode `apply` after the merge. That call deletes the
  cluster's Kustomization, which has left the organization's inventory, and its prune removes the
  release and so the cluster. The same call once more removes what the uninstall left.
- **Removal.** The removal pull request deletes the pool's files (with the last pool the operator's too,
  and the slice's unless its release carries another slice) and the kustomization entries; when `cluster-manager/` goes and the Kustomization's
  directory has no kustomization file, it adds a `.gitkeep` there, so that the path Flux builds stays in
  git. The checks of busy nodes and served models run first, as in apply. On a
  Kustomization that does not prune, `liveSteps` names `delete_node_pool` in mode apply after the merge,
  which tears the serving layer down in order where that goes with the pool. Apply mode refuses to change or delete a release Flux still
  applies from git (the Kustomization's inventory lists it), or one whose Kustomization cannot confirm
  its labels, and removes what a merged removal left behind.
