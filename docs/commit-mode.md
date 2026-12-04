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
