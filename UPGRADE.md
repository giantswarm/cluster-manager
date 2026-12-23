# Upgrade notes

What an operator has to do or decide when upgrading, newest first. The
release notes on GitHub list every change; this file covers the actions.

A section is headed with the version that ships it (`## 0.40.0 — <title>`).
A pull request that adds notes heads them `## Next — <title>`; the release
renames each `Next` to its version.

## Next — `stop_serving_model` in refusals

Where served models hold back `delete_node_pool`, `disable_model_serving` or
`remove_model_cache`, the refusal names model-manager's `stop_serving_model`, which model-manager has since
2.1.0. Where you pin the two charts yourself, upgrade model-manager first.

## Next — chart values on mcp-oauth's layout

The chart takes mcp-oauth's value layout for MCP servers
(`oauth.resourceServer`, `oauth.authorizationServer`). The old names keep
working, deprecated, and are removed in a later release. With `oauth.enabled`,
the release notes printed by Helm name each old value that is set. Move to the
new names before the release that removes them.

| Old | New |
|---|---|
| `oauth.baseURL` | `oauth.authorizationServer.issuer` |
| `oauth.provider` | `oauth.authorizationServer.upstream.type` |
| `oauth.dex.issuerURL` | `oauth.authorizationServer.upstream.issuer` |
| `oauth.dex.clientID`, `oauth.google.clientID` | `oauth.authorizationServer.upstream.client.id` |
| `oauth.dex.clientSecret`, `oauth.google.clientSecret`, `oauth.existingSecret` | `oauth.authorizationServer.upstream.client.secretKeyRef` |
| `oauth.dex.caSecret` | `oauth.authorizationServer.upstream.certificateAuthority.secretKeyRef` |
| `oauth.trustedAudiences` | `audiences` of an `oauth.resourceServer.trustedIssuers` entry |
| `oauth.sso.allowPrivateIPJWKSHosts` | `allowPrivateIPJWKSHosts` of an `oauth.resourceServer.trustedIssuers` entry |
| `oauth.allowPublicClientRegistration` | none: MCP clients register with client ID metadata documents |
| `oauth.dex.allowPrivateURLs` | none: it has no effect |
| `oauth.sso.allowPrivateIPs` | none: it has no effect |

- **Trusted issuers and a private Dex.** Without `trustedIssuers`, the chart
  trusts the sign-in provider and lets its issuer host resolve to a private
  address. An entry you write gets no such allowance: list a private JWKS host
  in the entry, or every forwarded token is refused with 401.

  ```yaml
  oauth:
    resourceServer:
      trustedIssuers:
        - issuer: https://dex.example.internal
          jwksURI: https://dex.example.internal/keys
          audiences: [cluster-manager]
          acceptedTypHeaders: ["", JWT]
          openIDProvider: true
          allowPrivateIPJWKSHosts: [dex.example.internal]
  ```

- **No authorization server of its own.** When every caller brings a token from a
  trusted issuer, as muster does by forwarding the person's ID token, you can set
  `oauth.authorizationServer.enabled: false`. Then list that issuer in
  `oauth.resourceServer.authorizationServers`, or the render fails. The Dex client
  secret is then not needed, also for commit mode's GitHub token exchange.
  `oauth.authorizationServer.issuer` stays set: it is the server's public URL.
- **Command-line flags.** Outside the chart, OAuth is configured with mcp-oauth's
  `OAUTH_*` variables. The old flags and their variables still work and log a
  deprecation warning at startup:

  | Old flag (variable) | New variable |
  |---|---|
  | `--oauth-base-url` (`CLUSTER_MANAGER_OAUTH_BASE_URL`) | `OAUTH_ISSUER` |
  | `--oauth-provider` (`CLUSTER_MANAGER_OAUTH_PROVIDER`) | `OAUTH_PROVIDER` |
  | `--dex-issuer-url` (`DEX_ISSUER_URL`) | `OAUTH_DEX_ISSUER_URL` |
  | `--dex-client-id` (`DEX_CLIENT_ID`) | `OAUTH_DEX_CLIENT_ID` |
  | `--dex-client-secret` (`DEX_CLIENT_SECRET`) | `OAUTH_DEX_CLIENT_SECRET` or `OAUTH_DEX_CLIENT_SECRET_FILE` |
  | `--dex-ca-file` (`DEX_CA_FILE`) | `OAUTH_DEX_CA_FILE` |
  | `--google-client-id` (`GOOGLE_CLIENT_ID`) | `OAUTH_GOOGLE_CLIENT_ID` |
  | `--google-client-secret` (`GOOGLE_CLIENT_SECRET`) | `OAUTH_GOOGLE_CLIENT_SECRET` |
  | `--oauth-trusted-audiences` | `OAUTH_TRUSTED_AUDIENCES` |
  | `--sso-allow-private-ip-jwks-hosts` (`SSO_ALLOW_PRIVATE_IP_JWKS_HOSTS`) | `OAUTH_ALLOW_PRIVATE_IP_JWKS_HOSTS` |
  | `--allow-public-client-registration` (`CLUSTER_MANAGER_OAUTH_ALLOW_PUBLIC_REGISTRATION`) | `OAUTH_ALLOW_PUBLIC_CLIENT_REGISTRATION` |

- **Verified email for the creator's cluster access.** `create_cluster` binds the
  person who creates a cluster by email only when their sign-in marks the email as
  verified. Otherwise the answer says they are not bound, and they add themselves
  through the cluster's values. Check that your identity provider sends
  `email_verified`.

## 0.39.0 — `oauth.sso.allowPrivateIPs` has no effect

The sign-in provider's issuer host may resolve to a private address without a
setting. `oauth.sso.allowPrivateIPs` (`--sso-allow-private-ips`) is accepted,
logs a warning and does nothing; remove it. If the provider's `jwks_uri` is on
another private host, list that host in `oauth.sso.allowPrivateIPJWKSHosts`.

## 0.38.0 — commit mode needs `github.tokenExchange`

`github.authorizationServer` is removed and the values schema refuses it.
`github.enabled` now needs `github.tokenExchange.tokenEndpoint`, or the render
fails: commit mode always fetches the person's GitHub grant from muster's
broker.

## 0.37.3 — `oauth.dex.allowPrivateURLs` accepted again

`oauth.dex.allowPrivateURLs: true` (`--allow-private-oauth-urls=true`) renders
and starts again, logs a warning and does nothing. Remove it anyway.

## 0.37.2 — obsolete private-URL settings

Remove `oauth.dex.allowPrivateURLs`: `true` fails the chart render and startup.
A Dex on a private address needs no setting; the Dex client follows
`HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY`.
