# The Frontdoor exposer: what is built, and what stands before a first preview

The `frontdoor` exposer publishes previews through NetFoundry Frontdoor. It has never published against a live
tenant. Everything it sends is modelled on Frontdoor's published documentation, and everything above the wire format
(lifecycle, reaping, naming, retries) runs under the same kind of tests as the other exposers, against an
`httptest.Server` standing in for the gateway (`internal/expose/frontdoor_test.go`).

This document is the plan for closing that gap. Read [02-exposers.md](02-exposers.md) first: this is a depth pass on
one implementation, not a replacement for the abstraction it lives inside.

## The structural difference: a port per publication

Frontdoor and zrok use the same three primitives: an enrolled agent on the private side, a hardened global frontend,
and a share mapping a public route onto a private target. The difference is the direction of the connection. zrok's
SDK hands back a listener on the overlay and nfpreview serves into it, so a zrok preview binds no TCP port.
Frontdoor's agent dials *out* to a target URL, so a Frontdoor preview must be dialable. `Publish` calls `Local.serve`,
which binds an ephemeral port, and sends `http://<agent_reachable_host>:<port>` as the share's `target`.

**One port per publication, not one shared port.** A hundred open pull requests means a hundred listeners. With
`exposer.build_shares` on, each kept build adds one more, so a hundred pull requests at `keep_builds: 10` is up to
eleven hundred listeners, and as many remote shares on a paid tenant. Ephemeral port ranges are wide and idle
goroutines are cheap, so this is not a problem at this scale. It is worth knowing, because `frontdoor` is the one
exposer whose local resource use grows with open pull requests, and nothing bounds the number of live shares per
tenant.

### What the bound address must be

`agent_reachable_host` does two jobs: it is the interface the preview listens on and the host in `target`.

- **Agent on the same host**: `127.0.0.1`, the default. Nothing is exposed beyond loopback, and the only route to a
  preview is through the frontend, where the WAF and the IdP are. This is the arrangement to reach for. A sidecar
  sharing the network namespace is the container spelling of the same thing.
- **Agent elsewhere**: a LAN address. The preview is then served, unauthenticated, on that interface, to anything
  that can route to it. `nosniff` and read-only methods are hardening, not access control
  ([10-security.md](10-security.md)). A host firewall scoped to the agent's address does the whole job, and nothing
  in nfpreview checks that it exists.

`config.validate` checks nothing inside `FrontdoorConfig`. `0.0.0.0` is accepted and produces a listener on every
interface plus a `target` of `http://0.0.0.0:<port>`, which no agent can dial.

## Done

**A locked vault does not stop the daemon booting.** `NewFrontdoor` takes an `expose.TokenFunc` resolved per request,
so wiring never touches the vault. `validate` downgrades `vault.ErrLocked` to a warning, and `revalidateExposer`
(`cmd/nfpreview/main.go`) re-runs the check when the vault unlocks or the token is stored. Resolving per request means
rotating the token from the setup page takes effect without a restart. Verified by hand: with a locked vault the
daemon answers `/healthz`, and storing the token moves the validation error from "no such secret" to a network
failure. Tests: `TestFrontdoorConstructsWithAnUnreadableToken`, `TestFrontdoorReresolvesTheTokenPerRequest`.

**The wire format follows the documentation.** Read on 31 July 2026; the code was wrong in four places at once.

| | The code had | The documentation says |
|---|---|---|
| Route | `POST {api_base}/shares` | `POST /frontdoor/{frontdoorId}/shares`: unversioned, tenancy in the id segment |
| Target | `targetUrl` | `target` |
| Frontend | `frontend`, a name | `frontendIds`, an array of **ids** (`bMTHPrtQ`) |
| Type | absent | `"type":"http"`, required |
| Agent | absent | **`envZId` required**: the hosting agent's ziti identity |
| Listing | `_embedded.shares` | `{"content":[...],"pageable":...}` for `application/json`; paged, default size 20 |
| Auth | a static bearer from the vault | a bearer from an OAuth2 client-credentials exchange, so it **expires** |
| Ownership | a `tag` field | **no tag, label, description or metadata field exists on a share** |

The documented create call:

```json
{"type":"http","name":"publicdemo","envZId":"ijcrWb-ZOq",
 "frontendIds":["bMTHPrtQ"],"target":"http://backend.svc.cluster.local:8080"}
```

`shareRequest` now sends exactly that. `FrontdoorConfig` has `api_base` (which must end in the frontdoor id;
`checkFrontdoorAPIBase` refuses one that ends in `/frontdoor`), `frontend` (an id, required), `env_z_id`, and
`agent_reachable_host`. `Validate` warns once per boot while `env_z_id` is empty, because the gateway refuses every
share without it.

Responses are guarded rather than trusted. `shareResponse` reads the id as `id` or `zId` and the address as
`frontendEndpoint` or `url`, and `Publish` refuses a response with no id or address, naming the structs to fix. A
half-created share is deleted. `listShares` pages forward until a page comes back empty, never trusting
`totalPages`, and refuses an envelope with keys it does not recognise rather than reading it as no shares: a listing
that decodes to nothing makes every `Reap` find nothing, forever, while the tenant fills.

**The URL is derived from the name.** A standard frontend serves a share at `https://{share-name}.shares.netfoundry.io`,
so recreating a share under the same name returns the same URL and a restart does not edit every open comment.
`Publish` still reads the URL from the response, because a custom frontend serves the same share at a different
domain. `frontdoorOrigin` adds `https://` to a bare hostname, the same defence zrok needed.

**The collision check runs before the self-withdraw.** It used to run after, so a refused publish had already deleted
the preview's own share (`TestFrontdoorNameCollisionKeepsTheRefusedPreviewsOwnShare`).

**Retries.** Timeouts, 429, 502, 503 and 504 are retried, on zrok's 2 s and 6 s schedule (`frontdoorRetryable`);
every other status is not. A 404 on a retried `DELETE` is success, because the timed-out attempt usually worked. A
401 says the token has probably expired and names the client-credentials exchange.

**Two daemons on one tenant.** The tag carries the installation id (`nfpreview:<instance>:<key>`, `owner.go`), and
`Reap` deletes only its own stamp. This only helps if the tag survives the round trip, which the documentation says
it does not (below).

**Tests that 17 asked for and now exist:** `Reap` against a mixed listing (`TestFrontdoorReapDeletesOnlyTaggedOrphans`,
`...KeepsABuildShareOfAKeptPreview`, `...DoesNotDeleteAShareThisProcessIsServing`, `...PagesThroughTheListing`), the
replace-then-close order (`TestFrontdoorSurvivesTheDaemonsReplaceThenCloseOrder`), the name collision, and a `target`
port that really serves the handler (`TestFrontdoorTargetPortServesTheHandler`).

## Open

### Ownership has nowhere to live

A Frontdoor share has no free-form field except `name`. The `tag` nfpreview sends is probably discarded, so `Reap`
cannot recognise its own shares and deletes nothing. That fails safe: it never deletes the wrong share. But nothing
collects an orphan, and a hard kill or a failed delete leaks one share for good. So does a retried `POST /shares`
whose first attempt timed out but succeeded: `do` retries the create on the reasoning that the tagged duplicate is
reaped later, which holds only if the tag survives. A clean shutdown is fine, because `Close` deletes every live
share.

`Reap` logs an error when a share this process created comes back without its tag, so the first live run says which
case it is.

If the tag is dropped, ownership has to move into the name. That changes every public hostname and the
`name_template` contract, so it is a design decision, not a field rename. It is the largest thing still open.

### No adoption

`Frontdoor` does not implement `Adopter`. Its shares survive a restart, but each points at an ephemeral port the next
process will not get again, so adopting one means rewriting its `target`, and there is no verified endpoint for that.
Every restart therefore deletes and recreates. If names are unique per tenant, a share the last process leaked still
holds its name, and Frontdoor has no equivalent of zrok's `reapName` to reclaim it.

### Nobody notices an agent that cannot dial

The share is created, an id and URL come back, the publish succeeds, the row says `ready`, and the comment carries a
URL that answers nothing. Every other failure here is loud. A single fetch of the preview's own public URL after
publishing would close it, and would also prove the agent is up. Under systemd the agent is a separate unit, and
`Validate` talks to the gateway, not the agent, so a daemon that starts with the agent down publishes shares nothing
can reach.

### Previews are as public as the frontend is

`shareRequest` carries no access policy, and `FrontdoorConfig` has no setting about access. Whatever the named
frontend's default policy is, that is the policy. If the frontend is open, every preview is public, and the URL is
the repository name and branch.

Frontdoor *does* support per-share policy: `authProviderId`, `oauthEmailDomains`,
`oauthAuthorizationCheckInterval`. So this is a gap in nfpreview, not in the product. The fix is `FrontdoorConfig`
fields for those, and a `Validate` that refuses an open frontend without an explicit `public: true`, the same "say
what you mean" posture as zrok's `open`.

### The token expires and only the log says so

The documented bearer comes from an OAuth2 client-credentials exchange and expires. nfpreview reads a static token
from the vault. When it expires, live previews keep serving (the ports and the shares still exist), while every
publish and every reap fails and is logged. Previews continuing to serve is right. Leaving "the exposer stopped
working" only in the log is not: the dashboard is where it belongs. Whether nfpreview should do the exchange itself is
a question for the first live run.

### Smaller gaps

- **`agent_reachable_host` is not validated.** Reject wildcards, and warn when it is neither loopback nor a local
  address.
- **`frontend` is never checked.** `Validate` cannot ask whether the id exists; a typo shows up at the first publish
  at the earliest.
- **A quota refusal looks like any other API error.** The usual way to reach a share limit is a reap that has been
  failing quietly, so the fix is to escalate reap failures and count shares, not to improve the message.

## The order to do it in

1. **Run against a live tenant.** `POST /shares`, `GET /shares`, `DELETE /shares/{id}`, and whether `tag` round-trips
   (the `Reap` error says so). Confirm the URL shape and that names are unique per tenant. Record the answers here.
2. **Decide where ownership lives**, from step 1: keep the tag if it survives, or move the instance into the name.
3. **Add the reachability check** after publish.
4. **Validate `agent_reachable_host`.**
5. **Settle authorization**: the per-share OAuth fields in `FrontdoorConfig`, and a line in
   [10-security.md](10-security.md) either way.
6. **Surface an exposer that has stopped working** on the dashboard, not only in the log.
7. **Then switch a real repository to `frontdoor`** and push three commits in a minute, the same smoke test zrok had.

## Not verified

- Every claim about Frontdoor's behaviour comes from its published documentation, not from a request. The response
  field names and the listing envelope are documented but unobserved, which is why both are read through alternates.
- Whether names are unique per tenant. If they are not, the collision refusal is local bookkeeping only.
- The co-located, sidecar and separate-host arrangements come from `www/docs/guides/frontdoor.md`, not from a
  deployment.
- Port-exhaustion sizing is arithmetic, not a measurement.
