# Chart registries

cluster-manager reads Helm charts from OCI registries: the platform's own charts (what a slice
release would install) and, for the app chart tools, the charts people deploy to their workload
clusters.

## Allow list

The app chart tools read and deploy charts only from the registries on the allow list, the chart
value `appCharts.registries` (flag `--registries`, `CLUSTER_MANAGER_REGISTRIES`). The default is
`gsoci.azurecr.io`. A registry matches by its exact host and port, case ignored:
`gsoci.azurecr.io.example.com` and `gsoci.azurecr.io:443` do not match `gsoci.azurecr.io`.

## Read credentials

A registry is read anonymously unless it has a read credential. Give one through
`credentialsSecret`, the name of a Secret in the release's namespace with the keys `username` and
`password`:

```yaml
appCharts:
  registries:
    - host: gsoci.azurecr.io
    - host: registry.example.com
      credentialsSecret: registry-example-reader
```

The Secret is mounted at `/etc/cluster-manager/registries/<host>/` and read again on every token
request, so a rotated Secret is used without a restart. cluster-manager presents the credential to
the registry's token endpoint (or to a registry that asks for Basic authentication), and follows a
token endpoint over https only.

This credential is cluster-manager's own, for reading charts. Flux pulls a deployed chart with the
pull Secret of the deployment, which is separate.

## Caching

A chart archive is cached by the digest of its manifest. Every read asks the registry for the
version's manifest again, so a tag that is pushed again is read again.
