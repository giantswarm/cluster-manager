# App deployments

`deploy_app` deploys a catalog chart to a workload cluster, or edits such a deployment.
`list_app_deployments` and `get_app_deployment` read a cluster's deployments, and
`delete_app_deployment` removes one. The writes land the objects as the caller (mode `apply`), or
open a pull request as the caller in the repository that owns the cluster (mode `commit`, see
[Commit mode](#commit-mode) below). `check_app_deployment` and `check_app_deletion` are the two
writes' dry runs as read-only tools, which do not ask for approval (see
[Checking without writing](#checking-without-writing) below).

## What it writes

Everything goes into the cluster's org namespace (`org-<org>`) on the installation:

- an `OCIRepository` with the chart's URL and either a tag (`upgradePolicy: none`) or a semver
  range: `patch` → `~<version>`, `minor` → `^<version>` (from a 0.x version `>=<version> <1.0.0`),
  `major` → `>=<version>`, `custom` → the range as given. With `includePrereleases` the floor gets
  a pre-release part (`-0`), which a range needs to admit pre-releases; a custom range is taken
  as written, so it carries its own. An optional `semverFilter` narrows the tags. A range,
  a filter or `includePrereleases` with the policy `none` is refused, not ignored.
- a `HelmRelease` with `chartRef` to it, delivered into the cluster through
  `kubeConfig.secretRef: <cluster>-kubeconfig`, installing into `targetNamespace` (created when
  missing), with the inline `values`. Its Helm release is stored in the target namespace, and the
  chart's CRDs are created and replaced on install and upgrade.
- the values Secret `<release>-values`, read through `valuesFrom`, when there are secret values.
- the pull Secret `<release>-pull` (a `kubernetes.io/dockerconfigjson`), referenced by the
  `OCIRepository`, when the caller gives a registry username and password.

Every object carries `app.kubernetes.io/managed-by: cluster-manager`, `giantswarm.io/cluster` and
`app.giantswarm.io/deployment: <release>`, and an ownerReference to the Cluster, so the deployment
goes with the cluster. The release name defaults to `<cluster>-<chart>`.

## Checks before any write

- The chart's registry is on the [allow list](registries.md), matched by exact host.
- The cluster is a workload cluster, not the installation's own.
- The version exists, or the range picks one from the registry's tags. The answer's
  `app.resolves` is the version Flux installs now.
- The values, merged as helm-controller merges them (the chart's defaults, then the secret values,
  then the inline values on top), match the chart's `values.schema.json` at that version. A chart without a schema checks nothing
  (`app.schemaChecked: false`).
- The installation accepts the objects in a server-side dry run as the caller: admission
  (Kyverno's `flux-multi-tenancy` among it), the CRDs' schemas and the caller's RBAC.
- No object of a deployment's name exists that is not the deployment's own. A Secret named
  `<release>-values` or `<release>-pull` that something else owns, a pool's included, refuses the
  deployment rather than being overwritten.
- An object Flux applies from git is not changed live.

## Edits

A release of the name refuses the call unless `update: true`. An edit:

- passes the safe-edit rule: the chart comes from the release's own `OCIRepository` through
  `chartRef`, the values are inline plus at most the `<release>-values` Secret, the release is
  delivered through its cluster's kubeconfig, and its Helm release name and storage namespace are
  the ones cluster-manager renders. cluster-manager's other releases (the GPU operator, the
  serving slice, the pools) are never app deployments;
- keeps the chart and the target namespace;
- keeps the inline values when none are given; `{}` clears them;
- keeps the version settings when none of `version`, `upgradePolicy`, `range`, `semverFilter` and
  `includePrereleases` is given: a pinned tag stays pinned, a range stays as written (reported as
  `custom`). Giving any of them gives the version settings anew; for a deployment that follows a
  range `upgradePolicy` is then required, so a new version alone never pins it;
- keeps the values Secret when no secret values are given, and the pull Secret when no registry
  credential is given. Giving them replaces the Secret;
- is refused when the live `OCIRepository` or `HelmRelease` sets a field cluster-manager does not
  render (a `provider`, `verify`, `postRenderers`, `dependsOn`, …): the edit writes the spec whole
  and would drop it. The refusal names the fields.

A deployment the legacy App Deployment template wrote in this shape is edited too; its objects
are adopted and carry cluster-manager's labels from then on (`app.adopted: true`).

## Reading deployments

`list_app_deployments` lists the HelmReleases in the cluster's org namespace that are delivered
into the cluster through `<cluster>-kubeconfig`, whoever wrote them. cluster-manager's own
releases (the GPU operator, the serving slice, the node pools) are left out. Each one has:

- its chart: the OCIRepository's URL, or the chart source as the release names it;
- its version settings as `deploy_app` takes them, read back from the OCIRepository in Flux's
  precedence (a digest over a range over a tag). A range
  `deploy_app` renders reads back as its policy, floor and `includePrereleases`; any other range
  as `custom`;
- the installed chart version (helm-controller's history), readiness and suspension;
- `gitOps`, the Flux Kustomization that applies it from git, when one does;
- `editable` and `modes`: whether `deploy_app` edits it and `delete_app_deployment` deletes it,
  and in which modes (see [Commit mode](#commit-mode)), with the reason when not. An edit
  checks more than the listing does: it is still refused when the live objects set a field
  cluster-manager does not render. A release whose source or Flux owner the caller cannot read
  is listed as not editable, with the reason; the others are listed as usual.

`get_app_deployment` adds the inline values, the names of the values Secret and pull Secret, and
the secret values with every value replaced by `<redacted>`. It reads the values Secret as the
caller, and says why it doesn't show them when the caller may not read it.

## Deleting

`delete_app_deployment` takes a deployment that is editable and deletes, in this order:

1. its HelmRelease: helm-controller uninstalls the chart from the cluster while the release's
   finalizer runs. The tool doesn't wait for that, and `list_app_deployments` shows the release
   until it is done;
2. its OCIRepository;
3. its pull Secret `<release>-pull` and its values Secret `<release>-values`.

Every object must be the deployment's: labelled `app.giantswarm.io/deployment: <release>`, or,
for a deployment cluster-manager did not write, carrying neither cluster-manager's nor another
deployment's label. Otherwise nothing is deleted. A pull Secret the OCIRepository names under
another name may be shared, so it is kept and the answer says so.

A dry run (`dryRun`, or `check_app_deletion`) in mode `apply` sends each of these deletes to the
installation as a server-side dry run (`dryRun=All`) as the caller, so RBAC and admission refuse
there what they would refuse the delete; the refusal names each refused object. Nothing is
deleted.

The delete is refused when:

- any object of the deployment is applied from git, not only the HelmRelease: Flux would apply it
  again;
- the HelmRelease is suspended: helm-controller removes a suspended release without uninstalling
  the chart, so the app would keep running with nothing managing it. Resume it first.

A delete that stops partway, for example when the caller may delete the release but not the
Secrets, answers with `partial: true`: the objects already deleted, the ones left as `pending`,
and the error. A re-run once the HelmRelease is gone finds the deployment's leftover objects by
name and deletes those labelled as the deployment's. Like `deploy_app`,
`delete_app_deployment` asks the person before it runs (`approval.tools.delete_app_deployment:
Ask`).

## Commit mode

In mode `commit`, `deploy_app` and `delete_app_deployment` open one pull request as the caller, with
the caller's GitHub grant, in the repository whose Flux Kustomization owns the cluster, as
`create_node_pool` does (see [Commit mode](commit-mode.md)). Nothing is written on the installation:
Flux applies the merge.

- **Files.** The deployment lives in `<path>/cluster-manager/` of that Kustomization:
  `<release>.yaml` holds the OCIRepository and the HelmRelease, and each Secret has a file of its
  own, `<release>-values-secret.enc.yaml` and `<release>-pull-secret.enc.yaml`, encrypted with SOPS
  for the age recipients the repository's `.sops.yaml` names. A repository that cannot take them
  encrypted is refused. The directory's `kustomization.yaml` lists the files. Files in git carry no
  ownerReference to the live Cluster.
- **Checks.** The same as mode apply, with the server-side dry run of the objects as their files
  carry them. A Kustomization that substitutes from ConfigMaps or Secrets is refused before the
  grant is fetched. An object of the deployment's name that is not its own refuses the commit, as in
  mode apply: Flux would overwrite it after the merge.
- **Edits.** A release applied live is put into git by an edit in mode `commit`. A release applied
  from git is edited only in its file in cluster-manager's directory, through the Kustomization
  that lands that directory; any other is changed where it is. An edit that gives secret values or
  a registry credential replaces the Secret's file; one that gives none leaves the file alone. A
  kept Secret that only lives on the installation stays there, and the answer says so. Every object
  of the deployment that Flux applies from git must come from its own file in that directory, or a
  second copy would break the Kustomization's build. The labels and annotations of the objects in
  the files an edit replaces stay, under the rendered ones; values SOPS encrypted are not kept.
- **New deployments.** A release file the base already carries, with no HelmRelease on the
  installation yet, refuses the call: the deployment was merged and not applied yet, or the name is
  taken.
- **Deletes.** The removal pull request removes the release's file and the deployment's secret
  files the base carries, whether or not Flux has applied them yet. A release
  landed in mode `apply` is not in the repository and is deleted in mode `apply`. A Secret of the
  deployment that only lives on the installation is kept, and the answer says to delete it in
  mode `apply` once the release is gone. Where the Kustomization prunes, the merge deletes the
  HelmRelease and helm-controller uninstalls the chart. Where it does not, the objects stay after
  the merge, and `commit.liveSteps` says to remove them with mode `apply`.
- **Answer.** `commit` names the repository, base, directory, Kustomization, branch, files and the
  pull request. A dry run shows the plain files' content, never a secret file's. `app.valuesSecret`
  and `app.pullSecret` say `pull-request` for a Secret whose file the pull request writes or
  removes.

`list_app_deployments` gives each deployment's `modes`: `apply` and `commit` for one applied live
where the server offers commit mode, `commit` alone for one applied from git by the Kustomization
that lands cluster-manager's directory of the cluster. The call checks that its file is there.

## Checking without writing

`check_app_deployment` takes `deploy_app`'s input and `check_app_deletion` takes
`delete_app_deployment`'s, both without `dryRun`. Each runs the write's dry run, whatever a
`dryRun` argument says, and answers exactly what that dry run answers: the same result
(`dryRun: true`) and refusals in the same words. In mode `apply` the installation answers as the
caller, in a server-side dry run: of each object `deploy_app` would apply, and of each delete
`delete_app_deployment` would send. In mode `commit` the answer is the pull request's files, a
secret file's content never, with no branch and no pull request created; like the write, it
needs the caller's GitHub grant. Only the next step differs: where the write's dry run says to
re-run without `dryRun`, a check says to call `deploy_app` or `delete_app_deployment` with the
same input. Neither tool writes, deletes or opens anything, so both are read-only
(`readOnlyHint`) and `Allow` in the chart's `approval.tools`. A portal or an agent checks a
deployment or a deletion in either mode without asking the person, and only the write itself
asks. `deploy_app` and `delete_app_deployment` keep `dryRun`, which still asks like any call of
theirs: muster decides approval by the tool's name, never by its arguments.

On a governed platform muster asks an agent caller before every tool not on its safe list,
whatever the chart says: there an agent's check asks too, unless muster's governance configuration
puts the check tools on that list.

## Secrets

Secret values and the registry password never appear in the answer, in an error or in the log:
manifests show a Secret's keys only, and a schema violation of a secret value names its path
without the value. On an edit that keeps the values Secret, cluster-manager reads it as the
caller for the schema check.

On the Agent Platform, `deploy_app` and `delete_app_deployment` ask the person before they run
(`approval.tools.<tool>: Ask`): chart text reaches agents through the chart tools, and it is the chart author's.
Their checks answer under the same rules: no secret value or password in the answer.
`secretValues`, `registryUsername` and `registryPassword` are `writeOnly` in `deploy_app`'s and
`check_app_deployment`'s input schemas: muster's approval page shows them hidden, with their size, while the approval still binds
their exact values. A muster that does not know `writeOnly` shows them in full.
