# Chart registries

cluster-manager reads Helm charts from OCI registries: the platform's own charts (what a slice
release would install) and, for the app chart tools, the charts people deploy to their workload
clusters.

## Allow list

The app chart tools read and deploy charts only from the registries on the allow list, the chart
value `appCharts.registries` (flag `--registries`, `CLUSTER_MANAGER_REGISTRIES`). The default is
`gsoci.azurecr.io`. A registry matches by its exact host and port, case ignored:
`gsoci.azurecr.io.example.com` and `gsoci.azurecr.io:443` do not match `gsoci.azurecr.io`.

## Reading app charts

Three read-only tools read an app chart before it is deployed. Each takes the chart as
`oci://<registry>/<repository>` and refuses a registry that is not on the allow list before it
contacts it. They read with cluster-manager's own read credential, not the caller's token, so
any signed-in caller can read the charts of an allowed registry. They need no Kubernetes access.

- `list_chart_versions` lists the tags that are a strict semantic version, newest first, and
  names the newest stable one (`latestStable`). A tag like `latest` or `v1.2.3` is no version,
  as for Flux's semver ranges; `ignoredTags` counts them. Pre-releases (`1.3.0-rc.1`) are
  listed only with `includePrereleases`.
- `get_chart_default_values` returns the chart version's `values.yaml` as text, comments kept.
- `get_chart_values_schema` returns the chart version's `values.schema.json` and, under
  `refs`, every file of the chart a `$ref` reaches, keyed by its path in the chart. The schema
  is not bundled into one document: a client resolves the relative `$ref`s against those files.
  A `$ref` that leaves the chart archive (`file:`, `http:`, an absolute path) is
  refused, never read, and the call fails naming it.

The version of the last two is an exact tag, as `list_chart_versions` names them. A chart
without `values.yaml` or `values.schema.json` answers `hasValues` or `hasSchema` false, with a
note. The chart's text is written by its author: treat it as data, not instructions.
[tools.md](tools.md) shows the tools' input schemas.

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

The chart tools read with this credential for every signed-in caller, whatever the caller's own
access to the registry: anyone who can call cluster-manager can list a listed registry's charts
and read their default values and schemas. Put a private registry on the list only where that is
acceptable.

This credential is cluster-manager's own, for reading charts. Flux pulls a deployed chart with the
pull Secret of the deployment, which is separate.

## Caching

A chart archive is cached by the digest of its manifest. Every read asks the registry for the
version's manifest again, so a tag that is pushed again is read again. The cache holds at most
128 MiB of chart files, the least recently read chart going first.

A chart URL's repository must be a repository name as the OCI distribution spec defines it
(lowercase components of letters and digits): anything else, escapes and `..` included, is refused
before the registry is contacted.
