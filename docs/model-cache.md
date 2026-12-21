# Model cache

The model cache is the cluster's setting with a standing cost (giantswarm/cluster-manager#83). The
slice release is the cluster's one, so every pool serves from the claim it mounts, and a claim is a
gp3 volume billed every month it exists — after every pool is removed too — until
`remove_model_cache` deletes it.

Every claim an answer names (`list_clusters`' `serving.readiness.cacheClaims[]`, the writes'
`cacheClaim` and `cacheClaims[]`) carries:

- its capacity, StorageClass and tier (volume type, IOPS, throughput, read from the class or, the
  class gone, from the claim's tier annotations; `tierSource` says which);
- since when it stands;
- its monthly list price in the cluster's region (`price{monthlyUSD, source, asOf}`, or
  `priceNote` saying why there is none — a class that is gone, on a claim without tier
  annotations, leaves the tier unknown, and a storage-only figure is never passed off as the
  price);
- in `list_clusters`, whether the slice mounts it (`mounted`).

The `cache` block of `create_node_pool` and `enable_model_serving` carries the same for the claim
the slice mounts — as read (`exists`, `since`), or as the connectivity chart at the slice's version
would create it (`capacity`, `tier`, `monthlyPriceUSD` from the chart's defaults) — and its note
says the cost stands until the cache is removed.

`cache: false` while the cluster's slice release runs with the cache on is refused
(`refused{cacheOn{claim, claimName, remedies}}`): the flip would switch the cache off for the
models served on every pool while the claim stays and keeps costing; leave the cache on, or remove
it. A first slice with `cache: false` stands, and `cache: true` on a slice that ran without it is
the slice's upgrade for every pool, said so in the note.

The prices are AWS's published list prices: `hack/aws-on-demand-prices.py` regenerates
`internal/compose/prices_table.go` (EC2 on-demand and EBS gp3) for the regions the fleet runs in.
