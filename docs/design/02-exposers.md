# Exposers

An exposer turns an `http.Handler` into a URL a reviewer can open. It is the seam that makes nfpreview
portable across "on my laptop", "through zrok", "through a NetFoundry Frontdoor", and "on an OpenZiti overlay".

## The interface

```go
type Exposer interface {
    Kind() string
    Validate(ctx context.Context) error
    Publish(ctx context.Context, spec Spec, h http.Handler) (*Publication, error)
    Reap(ctx context.Context, keep map[string]bool) error
    Close() error
}
```

`Spec` carries `PreviewID`, `Name`, `BaseURL`, `BuildID` and the `PullRequest`. `Publication` carries the resulting
`URL`, the `Name` actually used, and a close function.

`Spec.BuildID` is empty for a preview's own share and set for one build's share; `Spec.Key()` folds the two into
the one string every implementation keys on. See "The key is the publication, not the preview" below — that
distinction is what made a second share per preview possible.

There is a fifth, optional interface, implemented only by `zrok`:

```go
type NameReleaser interface {
    ReleaseName(ctx context.Context, name string) error
}
```

It exists because under zrok a name is a remote object with a lifetime of its own, separate from the shares bound
to it, and something has to delete it when the pull request is gone. `local` mounts a path, `frontdoor` names the
share itself, `ziti` derives a hostname — none of them has anything left over to release, and giving all four a
method that returns nil would suggest they do (`internal/expose/expose.go:112`).

### Why a handler and not a port

zrok's Go SDK gives back a `net.Listener` on the OpenZiti overlay. A zrok preview binds no local TCP port and
does not appear in `netstat`. An interface that asked for a port would force zrok to bind one pointlessly to
satisfy an abstraction only Frontdoor needs — and Frontdoor needs it because its agent dials *in* from the
outside, which is Frontdoor's problem to solve internally.

## The four implementations

| Kind | URL is | Binds | Remote objects |
|---|---|---|---|
| `local` | a path on the daemon's own listener | nothing | none |
| `zrok2` | a zrok share hostname | nothing (overlay listener) | share, name |
| `frontdoor` | a Frontdoor hostname | one port per publication | share |
| `ziti` | a hostname on an OpenZiti service | nothing (overlay listener) | none per preview |

### `local` — paths, not ports

Previews are served at `/preview/<name>/` on the address the daemon already answers on. It implements a second,
optional interface:

```go
type PathExposer interface {
    MountPath(name string) string   // "/preview/<name>/"
    Handler() http.Handler          // routes every mounted preview
}
```

`Ingress.Handler()` mounts `Handler()` at `expose.MountPrefix` when the exposer implements it.

It does not bind a port per preview, which would be wrong three ways at once:

1. **A port does not survive a restart.** Every URL the database recorded would go dead the moment the daemon
   restarted, while the row still said `ready`.
2. **A hundred open pull requests would mean a hundred listeners.**
3. **`http://127.0.0.1:62725/` says nothing** about which preview it is.

**Invariant: `MountPath` is pure and callable before anything is published.** The daemon needs it *before the
build*, because Docusaurus bakes `baseUrl` in at build time — see [03-build-pipeline.md](03-build-pipeline.md).

`Handler()` strips nothing from the path. Each `preview.Site` was built knowing its full prefix and strips its
own; handing it a shortened path would make it 404 the only URL it accepts.

A withdrawn preview returns `404 no preview named X is published` rather than the dashboard's generic 404, so an
expired link is distinguishable from a routing bug.

### `zrok2`

zrok v2 decouples names from shares: a name lives in a namespace independently of any share, so a fresh share
can be attached to the same name on every rebuild and a reviewer's bookmark keeps working. That property is why
the pull request comment can be written once and edited thereafter.

Shares are tagged `Target: "nfpreview:<instance>:<key>"`, where the key is `Spec.Key()` and the instance is a
random id the installation generates once and keeps in its database (`internal/expose/owner.go`). The prefix is
how `Reap` tells a share nfpreview made from one an operator made by hand. The instance is how it tells its own
shares from those of another nfpreview on the same zrok environment or Frontdoor tenant: `Reap` deletes only
shares carrying its own instance. Releases up to v0.5.1 wrote `nfpreview:<key>` with no instance. Those are
adopted when the database lists their key and are never reaped.

#### There is no reserved share, only a reserved name

In zrok v1 a stable public address meant a *reserved share*. In v2 that idea is gone from the API surface.
`sdk.ShareRequest` still declares `Reserved` and `UniqueName`, but nothing in the SDK reads them, and the wire model
has no `reserved` field. Every share nfpreview creates is the same kind of share. Permanence moved to the **name**:
`rest_model_zrok.Name` carries a `Reserved` flag, and the name has a lifecycle of its own (`CreateShareName`,
`UpdateShareName`, `DeleteShareName`, the list calls).

The URL is therefore a function of the name, the name a function of the template, and the template a function of the
repository and branch. A restart or a rebuild binds a new or adopted share to the same name, gets the same hostname
back, and rewrites neither the row nor the comment.

#### A name must exist before a share can bind it

zrok v2 does not create a name implicitly. `CreateShare` with an unregistered `NameSelection` answers 409, and every
publish failed until `ensureName` was added (`internal/expose/zrok.go`). Nothing in the local git simulator or any
test creates a share, so this was invisible until a real account was used.

`ensureName` treats "the name already exists" as success, because asking first and then creating is a race against
another publish. Recognising that answer is narrower than it looks: **four situations answer 409 from
`POST /share/name`, and only one of them is this one.**

| Payload | Situation |
|---|---|
| empty | the name already exists: the success case |
| `names limit reached; cannot reserve additional names` | the account is at its reserved-name limit |
| `'...' is not a valid share name; failed profanity or DNS check` | the name will never be registrable |
| a stale-frontend-mapping message | the controller could not heal the mapping |

All four are `*share.CreateShareNameConflict`, so an empty payload is the only discriminator (`isNameAlreadyExists`).
Matching on the type alone reported a registered name to an account that had hit its quota, and the `CreateShare` a
few lines later then failed for a reason that never mentioned quotas. The quota answer is matched on its text and
returned as `ErrNameQuota`, whose message tells the operator what to release. Per-build shares made this likely
rather than theoretical, because one name per commit reaches a limit far sooner than one per branch.
`TestQuotaConflictIsNotAnExistingName` uses the controller's own strings as fixtures.

The empty body also means `ensureName` cannot tell a name this account owns from one another account holds. Treating
both as success is safe because the `CreateShare` that follows binds the name and fails on its own if it is not ours.

#### Publishing

`Publish` (`internal/expose/zrok.go`) does this, in order:

1. If this publication already has a live share under the same name and base URL, it swaps the handler and returns
   (`reuse`). A push to a branch costs no zrok calls at all.
2. Otherwise it withdraws this publication's old share, refuses the name if a *different* preview holds it (naming
   that preview and the template that separates them), and withdraws an earlier build of the same preview that holds
   it. A preview holds a name when its share is live, and also while its own `Publish` or `Adopt` is still running:
   `claimName` reserves the name in the same locked step as the check and releases it when the call returns. The
   commit lock is per preview, so without the reservation two previews rendering to one name could both pass the
   check and both create. One preview can hold a name twice at once, since two builds of one commit share it, and
   the reservation counts each holder.
3. It registers the name (`ensureName`), then creates a public, proxy-backend share through the share gate
   (`gatedCreate`). If that fails, `reapName` reclaims the name once from a share left behind by a dead process and
   the create is retried once. Exactly once: a retry loop against a name somebody else owns is a busy-wait. Like
   `Reap`, `reapName` skips every share this process is serving. A share that is about to be served is not in `live`
   yet, so `Publish` does not call `reapName` at all while another publish or adopt holds the name (`sharedClaim`).
   A different preview cannot be that holder, so the only one is this preview's other build, and its share may be
   the one holding the name.
4. It opens an overlay listener for the share token and serves the handler on it. No TCP port is bound.
5. It takes `FrontendEndpoints[0]` as the origin. **The controller reports a bare hostname, not a URL**, so `Publish`
   prefixes `https://` when there is no scheme. Without that, every preview link in a pull request comment resolved
   relative to github.com and 404ed there, and nothing logged an error. A share with no frontend endpoint is torn
   down and reported as an error.

Every state-changing call (register a name, create a share, open a listener, delete) goes through `retryZrokTo`.
It retries timeouts after 2 s and 6 s, and the controller's rate limit after 15 s, 45 s and 90 s, narrating each wait
into the build log. The rate limit arrives two ways: a `(status 429)` on create, and an authentication failure naming
`SERVER_TOO_MANY_REQUESTS` when the listener opens. The second one reads as a credential problem. `paceZrok` also
spaces every such call at least 250 ms apart, process-wide, because the limit is per account.

**The share gate** (`internal/expose/sharegate.go`) caps share creation at 15 per 10 minutes and goes quiet for 10
minutes after two 429s in a row. The count lives in `nfpreview-share-gate.json` in the zrok environment directory,
under a lock file, so the daemon, `webhook-only` and `dashboard-only` spend from one budget. A queued publish says so
in the build log with the next slot's time.

A timed-out create may have succeeded on the controller, so its retry can leave a second share holding nothing. That
share carries this installation's stamp, so the next startup's `Reap` collects it. A preview that built and is not
served because one request was slow is the worse failure.

#### Namespaces, and the `public` default

`NewZrok` falls back to the environment's default namespace when `exposer.zrok2.namespace` is blank, and errors if
that is empty. It is never empty: `DefaultNamespace` returns the literal `"public"` unless config or
`ZROK2_DEFAULT_NAMESPACE` overrides it (zrok v2.0.4 `environment/env_v0_4/api.go`). So the error branch is dead, and a
blank namespace publishes into a namespace shared with every other zrok user. There, `docs-main` is contested by
strangers, not by your other repository.

`DefaultNameTemplate` is `{{.Repo.Name}}-{{.Name}}`, so two repositories with a `main` branch do not collide. What a
collision looks like depends on who holds the name:

- **Another live preview in this process.** `Publish` refuses and names the other publication and the template
  `{{.Repo.Owner}}-{{.Repo.Name}}-{{.Name}}` that would separate them.
- **A share this installation left behind.** `reapName` reclaims it and the create is retried once.
- **Anyone else, including another nfpreview.** The build fails with `creating zrok share "<name>" in namespace
  "<ns>": ...`. The message cannot say whether a stranger or the operator's second daemon holds the name.

Two installations on one zrok account avoid that last case with a **name prefix**: `exposer.prefix` in the config, or
the stored override that `nfpreview settings prefix` and the Settings page write (`Daemon.NamePrefix`). An
installation with prefix `a` publishes `a-<name>`. Changing it renames nothing already published.

#### Who can read a preview

The config has three controls, and they are not three points on one scale. Two gate *zrok accounts*; one gates
*browsers*.

- `open: true` sets permission mode `open`. `open: false` sets `closed` and sends `access_grants`, which is a list of
  **zrok accounts**. A reviewer of a docs pull request usually has none, so `open: false` with grants is authorization
  for people who already use zrok, and an outage for everyone else.
- `oauth_provider` gates the browser. `Publish` sends the provider, `oauth_email_domains` as email patterns, and a
  three-hour refresh interval. The reviewer is sent to Google or GitHub and comes back authenticated. A blank domain
  list admits any account at that provider, which is barely a gate.
- `open` and `oauth_provider` are orthogonal. Setting both keeps permission mode `open` and still applies the OAuth
  gate, which is what a private repository wants: no zrok account needed, a real identity check at the frontend.

**The shipped default is anyone with the link** (`Open: true`, no provider). That is right for public docs. For a
private repository, an unreleased change is one hostname away, and `<repo>-<branch>` in a shared namespace is
enumerable rather than secret.

`Publish` never makes a zrok *private* share. A reviewer would have to install a zrok client and run `zrok access`,
and the SDK sends `NameSelections` only for public shares, so a private share would have no stable name. The `ziti`
exposer serves the audience that accepts an installed client.

#### Two installations, one zrok account

`Reap` lists shares by the environment's ziti identity and the tag prefix. Two daemons enrolled from one environment
directory share that identity, so without the instance stamp the second daemon's startup deleted every share the
first was serving, while the first went on reporting `ready`. Two fixes shipped:

1. **The instance stamp in the target**, described above. `Reap` deletes only its own stamp.
2. **A per-installation environment.** The stored setting `exposer.zrok.scope` chooses between `system` (the
   machine's `~/.zrok2`) and `project` (`<data_dir>/zrok2`). `applyZrokScope` (`cmd/nfpreview/zrok.go`) calls
   `environment.SetRootDirName` before the exposer is built, because `NewZrok` loads the root at construction. With
   one environment enrolled and nothing stored, startup adopts it *and records the choice*, so enrolling the other
   later cannot silently move the daemon to another account. With both enrolled it uses `project`, warns, and
   records nothing, so the dashboard keeps asking. `chooseZrokScope` is that decision, separate so it can be tested.

`SetRootDirName` sets a process-wide variable, so `UseZrokRoot` refuses a second, different root, and
`InspectZrokRoots` restores it under a mutex (`TestInspectingDoesNotChangeWhichRootIsInForce`). `webhook-only` and
`dashboard-only` read no config file, so they take the directory as `-zrok-home`.

The environment directory is state: it holds the account token and the ziti identity the listener loads. Losing it
means a new enrolment, a new identity, and every existing share becoming invisible to `Reap`. In a container, keep it
on a volume. Never bake an enrolled environment into an image: two containers from it share one identity.

#### What the controller does with a name

Read out of `github.com/openziti/zrok/v2@v2.0.4`; paths below are relative to that module. The load-bearing files are
`controller/createShareName.go`, `deleteShareName.go`, `updateShareName.go`, `unshare.go`, `share.go`, `util.go`,
`controller/limits/`, `util/names.go`, and the `034_v2_0_0_namespaces.sql` migration.

**Deleting.** `DELETE /share/name` (`client.Share.DeleteShareName`, body `{name, namespaceToken}`) answers:

| Code | Meaning |
|---|---|
| 200 | deleted |
| 401 | this account does not own the name or the namespace; the two cases look the same |
| 404 | the namespace or the name does not exist, with an empty body |
| 409 | a live share is still bound; the payload names the share token |

`unshare` already deletes a bound name whose `reserved` flag is false, and `createShareName` hardcodes
`Reserved: true`. That one line is why names leaked, and it is why `ReleaseName` de-reserves first (see "Releasing
the name" below). `PATCH /share/name` has no live-share check, so it works on a bound name. Unlike `sdk.CreateShare`,
these calls take a context.

**Counting.** The controller has a limit class with these dimensions, all `Unlimited` and `Enforcing: false` by
default (`controller/limits/config.go`), so the numbers that apply to a hosted account are the operator's data, not
code:

| Dimension | Counts |
|---|---|
| `environments` | enabled environments per account |
| `shares` | live shares across all of an account's environments |
| `reservedShares`, `uniqueNames` | names with `reserved = true`; both are compared to the same count, so the lower wins |
| `shareFrontends` | frontends per share |
| bandwidth | bytes over a period |

Reserved names are counted **per account, across all namespaces**, so another namespace buys no headroom. A share
made through `POST /share` counts against `shares` only: **the name is the quota-bearing object**, and a leaked name
is a used slot. `DeleteName` is a soft delete and every query filters `not deleted`, so releasing a name frees both
the slot and the name.

The controller source has no rate limiter. Hosted zrok.io does refuse bursts of state changes with a 429 ("Too many
requests to alter state"), which is what `RateLimitedZrok`, `paceZrok` and the share gate answer. That limit lives
somewhere other than this source, and its numbers are not published.

**The hostname.** The controller composes it as `name + "." + namespace.name` (`util.NameInNamespace`) and returns it
in `FrontendEndpoints`. `NameSelection.NamespaceToken` selects the namespace row by its token (`public` on hosted
zrok.io); the DNS suffix is that row's `name` (`shares.zrok.io` on hosted zrok.io, as production's URLs show), which
the client never sends. So reading the endpoint back, never composing it, is the only correct approach. A name cannot
contain a dot, so nesting is always a namespace decision.

An owned subdomain such as `*.nfpreview.shares.zrok.io` is therefore a namespace whose name is that suffix. Creating
one (`zrok2 admin create namespace`), mapping it to a frontend (`zrok2 admin create namespace-frontend`), and the
wildcard DNS record and certificate it needs are all admin-only. On hosted zrok.io that is a commercial arrangement
with NetFoundry, not an API call. Until then the structure goes in the first label, which `name_template` and the name
prefix already control.

One share can carry several names (`NameSelections` is a slice the controller loops), but one name binds one share
(`uk_share_name_mappings_name`). nfpreview has only ever sent one name per share.

**Name rules.** `util.IsValidNameInNamespace` checks `^[a-z0-9-]{3,63}$` and a profanity screen, on
`createShareName` only. Names are unique per namespace among names not deleted. `SanitizeName` already lowercases,
maps every other character to a hyphen and caps the label at 48 characters, so the rendered `name_template` meets the
pattern except for two cases: a result shorter than three characters, and the profanity screen. Either answers 409
with `failed profanity or DNS check`, and that payload now reaches the operator, but from the API rather than from the
config that caused it.

#### Known gaps

Found when the exposer was first run against a real account; none is built yet.

- **No config refusals.** `config.validate` has no zrok checks. It should refuse a blank `zrok2.namespace` (the
  `public` fallback above), `open: false` with neither grants nor a provider (a share nobody can reach), and an
  `oauth_provider` other than `google` or `github`. `init` restricts these; a hand-edited file does not.
- **A world-readable preview is not announced.** A one-time boot warning naming the namespace would tell the operator
  who inherited the default.
- **`Limited` is not read.** `ShareSummary.Limited` marks a share the account's limits have disabled. Nothing reads
  it, so a limited share leaves a `ready` row at a URL that does not serve.
- **A version mismatch reads as unreachable.** `root.Client()` runs a version check on every call. A controller that
  rejects this client's version fails every publish with `client version error`, and the message does not say
  "upgrade".
- **The rendered name is not checked locally.** A name under three characters, or one the profanity screen
  refuses, fails at the API. Checking the rendered `name_template` output before the call would name the template as
  the thing to change.
- **No offline seam.** `sdk.CreateShare`, `sdk.DeleteShare` and `sdk.NewListener` are package-level functions, so
  `Publish`, `Reap` and `reapName` have no tests. A narrow `zrokAPI` interface over the calls the exposer makes would
  make the race, `ReleaseName`'s order, and the scheme fix testable without an account.
- **A ziti context per listener.** `sdk.NewListenerWithOptions` builds a new `ziti.NewContext` on every call and
  returns only the listener, so closing the listener leaves the context. Swapping handlers on rebuild and adopting on
  restart make this rarer. What it costs over a week is not measured.

Not verified against a real controller:

- That the frontend endpoint's first DNS label is always the requested name. `endpointsMatchName` and `reapName`
  rely on it.
- What `permissionMode: closed` with `accessGrants` enforces on a *public* share.
- Whether `CreateShare` fails, or succeeds under another name, when the requested name is registered but bound to
  someone else's share. The retry-once logic assumes it fails.
- The reserved-name limit on a hosted account. The error text is known; the number is not published, and
  `adminListAppliedLimitClasses` is admin-only, so an account cannot read its own. Measuring it means reserving names
  on a throwaway account until `names limit reached` answers. Do not encode the result as a constant: it is operator
  policy and can change without a zrok release.
- Whether more than one `NameSelections` entry works end to end on hosted zrok.io.
- Whether `ListShares` pages. It takes no limit or offset, and `Reap` is only correct if the list is complete.

### `frontdoor`

Frontdoor's agent dials out to a target URL, so each preview needs a real TCP port the agent can reach. It
reuses `Local`'s port machinery (`serve`, `closeLocal`) rather than reimplementing it.

**Unverified.** The share endpoint path and payload field names are modelled on the documented API convention
but have never been exercised against a live tenant. The guard that makes this safe to ship: `encoding/json`
does not error on absent fields, it leaves them zero and reports success — so a wrong field name would make
every publish "succeed" with an empty ID and URL, comment a link to `/`, orphan the local listener, and leak the
remote share. `Publish` therefore rejects a response with an empty `ID` or `URL`, naming the two structs to fix.

### `ziti`

One wildcard service, with previews separated by the HTTP `Host` header. `hostLabel` takes the first DNS label.

**Open:** this is not zero trust. The header is client-supplied, so anyone holding the `nfpreview-reader`
attribute can reach every preview by sending any hostname. Which alternative to take is an open question; the one worth
noting is that `edge.Conn` carries the dialing identity, so authorization could move into the handler without
multiplying management-API objects per pull request.

## Naming

```
name_template  →  RenderName  →  SanitizeName  →  the label
```

`config.DefaultNameTemplate` is `{{.Repo.Name}}-{{.Name}}`, where `{{.Name}}` is the sanitized branch.

The branch alone ("the URL is the branch name") reads better, but it is not unique. Four projects each with a
`new-install-guide` branch all render to `new-install-guide`.

`SanitizeName` appends a short hash **only when the transformation is lossy**, so `main` stays `main` but
`feature/foo` and `feature_foo` do not collapse onto each other.

The template is re-sanitized after rendering, because a repository name can contain characters legal on GitHub
and illegal in a hostname.

Deliberately **not** the commit SHA by default. Vercel gives every deployment an immutable URL plus a branch
alias; nfpreview has one comment per pull request edited in place, so the link a reviewer already opened has to
survive the next push. `{{.HeadSHA}}` is available for anyone who wants per-commit URLs.

## The two bugs that keying got wrong

Both were found by the demo, not by reading. Both are now guarded by tests.

### 1. Keyed by name instead of preview ID

Every implementation kept its live publications in a map keyed by `spec.Name`. Names are branches; branches are
not unique across repositories. So `mydocs/new-install-guide` publishing withdrew `handbook/new-install-guide`.

Nothing logged an error, because withdrawing a preview you believe you own is a normal thing to do. The only
symptom was a dashboard full of `ready` rows whose links answered connection-refused. Measured: **1 of 10 ready
previews answered.**

**Invariant: a publication is identified by `Spec.Key()`, not by `Spec.Name`.** `local`, `zrok` and `frontdoor`
key their `live` map on it. `ziti` cannot — that map is the router, so it must be keyed by hostname — and instead
stores the key on the entry and compares that (`internal/expose/ziti.go:246`). The consequence is that
`Ziti.Reap` has nothing to prune on: its keys and the keep-set are in different vocabularies, so entries are
removed only by `Publication.Close`, which both teardown and supersede call.

Consequence, since the name is now free to collide: `zrok`, `frontdoor` and `ziti` **refuse** a name another
publication holds, with an error naming the other one and the template that would separate them. Serving the
wrong site under somebody else's URL is worse than failing the build. `local` refuses too, since the name is
the path.

### The key is the publication, not the preview

`Spec.Key()` is the preview id for a preview's own share and `<preview>/<build>` for one build's share. That
distinction arrived with per-build publishing and it was the whole blocker, because `Publish` withdraws whatever
holds the key before taking it — so while the key *was* the preview id, publishing a build share tore down the
branch share it was meant to sit beside. One live share per *publication*, by construction, in all four
implementations — which is the invariant "one live share per preview" turned into, not one it replaced.

A preview's own share keeps the **bare preview id** as its key, which is not cosmetic: the key is the remote tag
(`nfpreview:<key>`) and the vocabulary of `Reap`'s keep-set. Change the branch share's spelling and the first
sweep after an upgrade finds an unfamiliar tag on every share it just restored and deletes all of them.

`TestTwoPublicationsPerPreview` pins the property: three publications of one preview live at three URLs, and
closing one leaves its siblings alone — which matters because the daemon closes the old publication *after*
publishing the new one.

### 2. Close matched on key instead of identity

The daemon replaces a preview in this order, deliberately, so nothing is ever unserved:

```go
pub, _ := exposer.Publish(...)          // installs the new entry
if old := d.live[id]; old != nil {
    old.Close()                         // ← removed the entry just installed
}
d.live[id] = pub
```

Both publications carry the same key. A close that deleted by key alone tore down its own replacement.
Every **rebuilt** preview went 404 while the database still said `ready`; the only survivors were previews
nobody had pushed to twice. Under zrok and Frontdoor the consequence is worse — their close deletes the
*remote share*, so a republish would destroy the share it had just created.

**Invariant: a withdraw triggered by a `Publication`'s close must verify the map still holds that exact entry.**

```go
func (l *Local) unmount(previewID string, entry *mount) {
    if l.mounted[previewID] == entry {   // identity, not key
        delete(l.mounted, previewID)
    }
}
```

The parameter is still named `previewID` (`internal/expose/local.go:213`) and the value passed is now `Spec.Key()`.
Worth renaming; not worth confusing with a behaviour change.

The same shape guards `d.running` in the daemon and `z.live` in the ziti exposer: **an object that outlives its
successor must not be able to clean up on its behalf.** Per-build shares made it matter twice over —
`publishBuildShare` closes a build's previous publication *after* installing the new one, on exactly the same
reasoning (`internal/daemon/daemon.go:1458-1464`).

Test: `TestLocalExposerSurvivesTheDaemonsReplaceThenCloseOrder`. Verified to fail without the guard.

## One preview, several publications

A pull request has a **branch** share following its newest successful build. With `exposer.build_shares` on, it also
has a share per **build** pinned to its commit. The option is off by default: each build share is one more share
creation, and zrok rate-limits those per account, so one per commit plus all of them again on every restart ran
production into 429s. With it off, a preview has one share, created once and reused by every rebuild, and startup
reaps any build shares left from when it was on and clears their URLs (`restoreBuildShares`).

The branch share is what the pull request comment links to and is the contract; a build share is best effort.
Every way the second publish can fail (a reserved-name quota, a collision, an exposer that will not mint two) logs a
warning and costs one URL, because the alternative is a comment saying the docs did not build when they did
(`publishBuildShare`, `internal/daemon/daemon.go`).

### Releasing the name

**The name is the quota-bearing object, not the share.** It is a separate object that outlives its share, because
that keeps a URL stable across rebuilds and restarts. `reapName` deletes shares *holding* a name, never the name, so
a name that nothing releases stays on the account: one per branch, or one per commit with per-build shares.

**Releasing is not in `close`.** Three callers reach `Zrok.close` and only one of them is a teardown: `Publish`'s own
withdraw on a rebuild, the `Publication.Close` the daemon issues when it supersedes a build, and daemon shutdown
(`internal/expose/zrok.go`). Releasing there would rehost every rebuilt preview at a new address on every push,
while the pull request comment still advertises the old one. **Invariant: `close` must never touch a name.**
`TestRebuildMustNotReleaseTheName` (`internal/daemon/releasename_test.go`) is what keeps that true.

Releasing is the daemon's decision, made once, in `Daemon.releaseNames` (`internal/daemon/daemon.go`), through the
optional `NameReleaser` interface. It releases every name the preview ever took — its own and one per build share
— and reads the `previews` and `builds` rows as well as the live publications, because a preview restored after a
restart whose republish failed has a recorded name and no publication, and those are exactly the names most likely
to be leaked already.

`Zrok.ReleaseName` de-reserves before it deletes, and the order is load-bearing. The controller's `unshare` already
collects a bound name whose `reserved` flag is false, and `createShareName` hardcodes that flag to true. So
`PATCH /share/name` first makes the name something the platform will collect on its own, which makes a crash
mid-teardown self-heal at the next `Reap`. The `DELETE` that follows is the mop-up for a name with no live share to
reap it. A 409 from that delete means a share is still bound, which is the expected, successful path.

A release failure cannot fail a teardown. The pull request is gone either way; what is left is one name against a
quota, worth a warning and not worth stranding the artifacts, the workspace, the cache and the comment for
(`TestTeardownSurvivesAReleaseFailure`).

**Teardown still misses names, so an hourly sweep catches them.** Teardown releases only the names the database
recorded, and three paths leave a reserved name with no record: a publish that reserved its name and then failed to
create the share, a share `Reap` deleted as an orphan while its name stayed reserved, and a release that failed during
a teardown that then deleted the row anyway.

The sweep cannot work from the controller's listing alone, because a zrok name carries no owner and the account is often
shared with other tools. So `ensureName` writes every name it registers to a ledger, `nfpreview-names.json` in the zrok
environment directory beside the share gate's files, stamped with the installation id. A name the controller says
already exists is not recorded, because "already exists" says somebody holds it, not that this installation does; an
entry of ours for it is only refreshed (`nameLedger.note`). The one exception is an "already exists" after an earlier
attempt in the same call failed for a reason other than the rate limit, such as a timeout: that attempt may have created
the name and lost the answer. `ReleaseName` removes the entry. Each hour, after `Reap`, the daemon passes `SweepNames`
(`internal/expose/zrokledger.go`) the names its `previews` and `builds` rows claim, built from the same read as the
keep-set and skipped on the same failure. A ledger name is released only when it is this installation's, the controller
still lists it, nothing claims it, no share is bound to it, and it was not reserved in the last hour. A bound name is
left for `Reap` to free first, and the hour covers a publish that has reserved its name but not yet written its row.
Claimed names missing from the ledger are added, so names reserved before the ledger existed are covered once their
previews go. `planNameSweep` holds every rule and `TestTheNameSweepReleasesOnlyWhatIsSafe` pins them.

The plan is made from one listing, and each release takes two controller calls, so the sweep looks again just before
each one (`stillReleasable`): no publication in this process serves or is publishing the name, and the ledger entry is
still ours and still older than the hour. A publish that reuses a leaked name refreshes its entry in `ensureName`, so
this catches a publish that began after the plan. It narrows the window and does not close it: a publish that claims
the name between that check and the release loses it and fails once.

Names leaked before the ledger existed and no longer claimed by any row are not in it, and the sweep never finds them.
Release those by hand with `zrok2 delete name`. "What the controller does with a name" above covers what an
account's limits count.

## Reaping

`Reap(ctx, keep)` deletes anything the exposer owns whose publication key is not in `keep`. The keep-set is spelled
in `Spec.Key()`, so it holds both a preview's own id and `<preview>/<build>` for every build share that should
survive — a startup that forgot the build keys would reap every build share on the first sweep, which is why the
`builds` table records `name` and `url` at all (see [08-storage.md](08-storage.md)).

- **At startup**, `keep` is what the database claims, the same set as a sweep tick. A nil `keep` would turn every
  restart into "delete all thirteen, then create thirteen identical ones": 85 seconds followed by 183 against the
  hosted zrok controller, versus 3 seconds when they are adopted instead. See **Adoption** below. Reaping still
  matters, because zrok accounts have share limits and a daemon that leaks a share per restart eventually stops
  working. But what leaks is what the database no longer claims, not everything.
- **On every reaper tick** (hourly), `keep` is the set of keys the database still holds — every preview id, plus
  `<preview>/<build>` for each build row that recorded a URL (`internal/daemon/daemon.go:1770`). Build rows with no
  URL never had a share, so adding them would enlarge the set and keep nothing. If listing a preview's builds
  fails, the whole sweep is skipped rather than run on partial truth: an incomplete keep-set does not under-delete,
  it deletes live shares.
- **`Preview.TTL`** tears down previews nobody has touched, which removes them from `keep` and so from the
  remote on the next pass.

`local.Reap` was a no-op, on the reasoning that a loopback listener cannot outlive its process. True of a port;
false of a map entry. A mount left behind after its preview is deleted keeps serving a URL nothing records.

`nfpreview shares list` (`cmd/nfpreview/shares.go`) lays the account's shares beside the database and reports each
as `ok`, `orphan` (the account holds it and nothing claims it), `missing` (a recorded URL the account no longer
serves) or `never` (a preview that has not published yet). It is the audit for the one orphan class `Reap` cannot
see: a share created by a daemon whose database was then deleted.

## Adoption

`Adopter` is an optional interface: `Adoptable(ctx)` reports what this exposer already has published, keyed by
publication key, and `Adopt(ctx, spec, candidate, h)` serves `h` on one of them instead of creating anything.

The distinction it rests on is worth stating plainly, because the old code had it wrong in a way that looked
right: **a share outlives the process that created it; its listener does not.** Under zrok the share is a
controller-side object holding a name and a frontend endpoint, and `sdk.NewListener(token, root)` binds a fresh
listener to it by token. So the expensive half of a restart — two controller round trips per publication, at ten
to fifteen seconds each — is avoidable whenever the database still claims what the exposer still has.

Implemented for zrok only. `local` cannot adopt: its URLs are paths on a listener that no longer exists, so there
is nothing to take over. `frontdoor` and `ziti` are unimplemented rather than impossible.

Three rules, each of which is a way to get this wrong:

1. **Match on the publication key, never on the name.** Adopting by name would let a preview serve a share
   belonging to a different preview — the same collision `Publish` refuses, arrived at from the other direction.
2. **A candidate with no reported origin is not adoptable.** The URL goes into a pull request comment, and one
   reconstructed by guessing a frontend's DNS suffix works until the day it does not.
3. **A failed adoption falls through to `Publish`.** Publishing replaces whatever holds the name, so the fallback
   is also the cleanup — and a share that cannot be bound must not cost the preview.

## Invariants

1. A publication is identified by `Spec.Key()`, never by `Spec.Name`. `local`, `zrok` and `frontdoor` key `live`
   on it directly; `ziti` has to key on the hostname label because that map *is* its router, so it stores the key
   in the entry and compares that instead (`internal/expose/ziti.go:243-253`).
2. A preview's own share keys on the bare preview id, so the remote tag of an existing share is unchanged and a
   daemon upgraded in place does not reap every preview it just restored.
3. A close verifies entry identity before deleting.
4. Publishing the same publication twice replaces, never fails.
5. Publishing a *different* preview under a name in use fails, and says which preview holds it.
6. `MountPath` is pure, and callable before the build.
7. `Reap(ctx, nil)` means "keep nothing", and a keep-set that cannot be assembled completely means "do not reap".
   Startup passes a real keep-set; nothing should pass nil any more.
8. `Publication.Close` is safe to call twice.
9. `Zrok.close` never touches a name. Releasing a name happens once, in teardown, through `NameReleaser`.
