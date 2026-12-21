# Commit mode: which Flux labels count

Commit mode opens its pull request in the repository of the Flux Kustomization that applies an
object: the cluster's HelmRelease or App (named like the cluster), else the Cluster, for a node pool;
the `Organization` CR for a new cluster. The live writes of mode apply ask the same question about
the object they change or delete: an object Flux applies from git is changed in git, never live.

Whoever may write an object may set its `kustomize.toolkit.fluxcd.io/name` and
`kustomize.toolkit.fluxcd.io/namespace` labels, so the labels alone are no proof. They count only
when the Kustomization they name lists the object in its `status.inventory`
([gitops-commit](https://github.com/giantswarm/gitops-commit)'s `target/flux` package, read as you).

| The labels | Mode commit | Mode apply |
|------------|-------------|------------|
| The Kustomization lists the object | the pull request goes to its GitRepository and `spec.path` (`list_clusters`' `commitTarget`) | refused: change it with mode commit |
| None, the name label only, or a Kustomization that does not list the object (labels forged, or left behind by a file removed from git while the Kustomization does not prune) | refused: use mode apply (`commitTarget` is empty) | the object is changed or removed live |
| A Kustomization that applies to another cluster (`spec.kubeConfig`) | as above: an inventory names no cluster | as above |
| A Kustomization that is gone | fails, naming the Kustomization it could not read | the object is changed or removed live |
| A Kustomization that has recorded no inventory yet, an ambiguous inventory id (an RBAC name with `__`), or one you may not read | refused, naming why: call again once Flux has applied it and you may read it | refused, naming why |
| A listed object whose source gives no target (a GitRepository that is gone, not on GitHub, or that you may not read) | fails, naming the source | refused: Flux applies it from git |

The tools take no repository, branch or path: the target is always the one that the inventory
confirms.

## Only what the cluster accepts from you

Before it writes anything, live or in the pull request, commit mode asks the installation whether
it accepts the change from you: a server-side dry run (`dryRun=All`) with your Kubernetes identity,
through gitops-commit's `dryrun.Checker`, so RBAC and admission decide as for the same write in mode
apply. Flux applies the merge with its own service account; the dry run keeps that from doing for
you what Kubernetes would refuse you.

| Tool | Dry-run applied | Dry-run deleted |
|------|-----------------|-----------------|
| `create_cluster` | the cluster's objects and its own Flux Kustomization | — |
| `delete_cluster` | — | the backend registrations; where the organization's Kustomization prunes, also the cluster's Flux Kustomization and, unless its `spec.deletionPolicy` orphans them, every object its inventory lists |
| `create_node_pool` | the releases and the backend registration | the shared backend registration it retires; where the Kustomization prunes, the stale values Secret the pull request removes |
| `delete_node_pool` | the backend registration | the objects removed live and the shared backend registration it retires; where the Kustomization prunes, also the releases the pull request removes |
| `deploy_app` | the deployment's OCIRepository, HelmRelease and Secrets as their files carry them | — |
| `delete_app_deployment` | — | where the Kustomization prunes, the objects whose files the pull request removes |

A refusal names each refused object; nothing is written and no pull request is opened. Where the
Kustomization does not prune, the merge deletes nothing: mode apply checks the deletion when it
makes it.

## No substitution from ConfigMaps or Secrets

Flux fills each `${...}` in the files that a Kustomization applies with the values of its
`spec.postBuild.substituteFrom`: ConfigMaps and Secrets that you may not be able to read. A file
that commit mode writes for you there could carry such a value into the objects that Flux applies.

So `create_node_pool`, `create_cluster` and `deploy_app` in mode commit refuse a commit target whose Kustomization
sets `spec.postBuild.substituteFrom` to anything but nothing, null or an empty list: for a node pool
the Kustomization that lists the cluster, for a new cluster the one that lists the `Organization`.
The refusal names the Kustomization and comes on a dry run too, before the call fetches your GitHub
grant and before anything is written. The way out is to remove `spec.postBuild.substituteFrom` from
that Kustomization, or to use mode apply for objects that Flux does not apply from git yet.

- Inline `spec.postBuild.substitute` values are the Kustomization's own: they are allowed.
- `delete_node_pool`, `delete_cluster` and `delete_app_deployment` are not refused: a removal writes no text of yours into
  git, and a refusal would keep the objects there.
- `list_clusters` still names the commit target of such a cluster (`commitTarget`); `create_node_pool`
  in mode commit refuses it.
- Mode apply writes no file to git, so Flux substitutes nothing.
