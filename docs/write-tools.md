# Write tools

Every write tool takes `dryRun` (the rendered manifests, or on a re-run the difference) and
`mode: apply | commit`. `apply` lands the objects on the installation as the caller. `commit`
(`create_cluster`, `delete_cluster`, `create_node_pool`, `delete_node_pool`, `deploy_app` and
`delete_app_deployment`) opens the pull
request as the caller in the git repository that owns the cluster, or for a new cluster its
organization, instead — see [Commit mode](commit-mode.md).
`check_app_deployment` and `check_app_deletion` are `deploy_app`'s and `delete_app_deployment`'s
dry runs as read-only tools, in either mode — see
[App deployments](app-deployments.md#checking-without-writing).

An apply answers within the aggregator's deadline for a tool call: everything it reads is read
once and concurrently before anything is composed, the objects are planned together (every
refusal before the first write) and land one after the other — `create_node_pool`: pool, slice,
the slice's backend registration, operator, the objects that do not exist yet before the updates.

A write there is no budget left for is not started. The budget is `--apply-budget`, default 8 s,
counted from the call's start without the warm-up of the workload cluster's client (its first
answer, the connection a call after a start opens cold), or the request's own deadline when
earlier. The answer then comes back with `partial: true`, the objects not reached as `pending` and
`nextStep` naming the re-run, which writes them first.

`delete_node_pool` without `force` is refused while an `LLMInferenceService` is left on the cluster and
something it needs goes with the pool: the slice release, the backend registration, or the GPU
operator release cluster-manager created. The refusal names what would go.

The deletes take the same budget. In mode apply `delete_node_pool` on the last pool and
`disable_model_serving` remove the serving slice in order, once no `LLMInferenceService` is left on
the cluster, or with `force`. `delete_node_pool` keeps a slice release that carries another slice:

1. the llm-d controller's child release;
2. its well-known `LLMInferenceServiceConfig`s once no controller runs on the cluster (its webhook
   denies every delete of them while it does, and nothing clears their finalizer once it is gone,
   so cluster-manager removes them, finalizer and all);
3. the configs' child release (a child whose uninstall failed before is asked to retry now);
4. the GPU operator (`delete_node_pool` only), the backend registration, then the slice release;
5. with `delete_node_pool`, the pool's own objects last, its HelmRelease the very last, so the re-run finds the pool and
   continues where the teardown stands.

Where a call in mode apply with `force` removes the slice, the live `LLMInferenceService`s in the serving namespace labelled
`app.kubernetes.io/managed-by: model-manager` go too, finalizer and all, once the controller is gone
and where the cluster is readable. A manifest in Git stays, so Flux may create the object again. cluster-manager
deletes no other `LLMInferenceService`.

Every phase is timed in the log at debug (`--verbose`).
