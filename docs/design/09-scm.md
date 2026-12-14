# Source control integration

## The interface

```go
type Client interface {
    Platform() model.Platform
    VerifyWebhook(ctx, headers map[string][]string, body []byte) ([]Event, error)
    CloneURL(ctx, pr) (string, error)
    ChangedFiles(ctx, pr) ([]string, error)
    Publish(ctx, Report) error
    Retract(ctx, pr) error
}
```

`Publish` takes a `Report`, not a string. The client renders it. That is what keeps the comment identical across
platforms and keeps `daemon` from knowing Markdown.

Events are `EventBuild` and `EventTeardown`. A delivery that is ignored produces no event, so why it was ignored
reaches the log and nowhere else. One delivery can produce several: a push touching three pull requests is three
events, which is why `VerifyWebhook` returns a slice.

## One sentinel for "not authentic"

`scm.ErrBadSignature` (`internal/scm/scm.go`) is the error every client returns when a delivery cannot be
authenticated. The ingress tests for it to choose 401 over 400 (`internal/daemon/ingress.go`).

Every client must return this one sentinel. A verification failure that returns anything else falls through to the
generic branch and answers **400**, which tells a caller probing for a valid secret that its guess was structurally
fine, and hands it an oracle the 401 path is written to deny. The local client returns it
(`internal/scm/local/local.go`), and `github.ErrBadSignature` (`internal/scm/github/webhook.go`) is an alias of it.

**Deliberate limit.** The HMAC check itself is still duplicated: `verifySignature` exists in
`internal/scm/github/webhook.go:65` and again in `internal/scm/local/local.go:209`, byte for byte. Two copies of
twelve lines is cheaper than a shared helper nobody can find; extracting it is worth doing when a third caller
appears — Bitbucket, which signs differently, will be that caller and will show what the shared shape should be.

## The single-comment protocol

The requirement was "update, don't duplicate". A twelve-commit pull request must not have twelve bot comments.

```markdown
<!-- nfpreview:<previewID> -->
| | |
|---|---|
| **Preview** | https://mydocs-new-install-guide.share.zrok.io/ |
| **Status** | ✅ Ready |
| **Commit** | `4f0c2a1` |
| **Updated** | 2026-07-28 14:22 UTC |
```

The marker is one line in the body, and it is the whole of how the comment gets edited instead of duplicated: there
is no platform API for "the comment I made earlier", and storing comment IDs in the database means a restored backup
or a fresh install starts spamming. So the comment identifies itself. Upsert is: list the pull request's comments,
find the one whose body `scm.HasMarker` recognises, `PATCH` it if found, `POST` if not.

The marker carries the preview ID rather than a fixed string, so two nfpreview instances watching the same
repository — staging and production, say — do not fight over one comment.

**Invisible is a property of the renderer, not of the syntax**, and that turned one function into three
(`internal/scm/scm.go:152-221`):

| | |
|---|---|
| `MarkerStyle` | which syntax, because the protocol is platform-neutral and the syntax is not |
| `MarkerFor(id, style)` | renders one. `MarkerHTMLComment` is `<!-- nfpreview:<id> -->`; `MarkerLinkRef` is `[nfpreview]: #<id>` |
| `HasMarker(body, id)` | matches **every style there has ever been**, which is what every caller must use |

`scm.Marker(previewID)` remains, as the one-argument form meaning "the style GitHub wants" — every caller writing a
comment today writes a GitHub one, and a platform needing the other reaches for `MarkerFor` rather than changing
what `Marker` means.

`MarkerLinkRef` exists because Bitbucket Cloud escapes raw HTML, so an HTML comment renders there as a visible
paragraph of literal text at the bottom of the comment. Not a guess: Vercel's own integration ships
`<!-- vercel-commit-author-required -->` and Bitbucket renders it as `<p>&lt;!-- … --&gt;</p>` on a public pull
request, while their *other* comment uses a link reference definition and vanishes from the rendered HTML entirely.
A CommonMark link reference definition is consumed as a definition and emits nothing, whether or not the renderer
allows raw HTML. Its destination is `#`-prefixed so that a renderer which *does* resolve the label produces a
same-page anchor rather than a request to somewhere. See [Bitbucket](#bitbucket).

**A style may be added to `HasMarker` and none may ever be removed.** This is the load-bearing half of having two,
and the reason introducing `MarkerLinkRef` was not simply "change the constant": a daemon upgraded across a style
change finds comments it wrote in the old one, and a matcher that knew only the new style would post a second
comment on every open pull request at once — the exact failure the marker exists to prevent. The comments live on
somebody else's server and outlive every release of this program.
`TestHasMarkerMatchesEveryStyleEverWritten` (`internal/scm/marker_test.go:16`) enumerates the styles for that
reason, and `TestFindCommentMatchesEitherMarkerStyle` (`internal/scm/github/findcomment_test.go:49`) pins the same
property one layer up, where the comment list actually comes from the API.

The local simulator also shows a revision counter, so a reviewer can tell "still says building" from "stuck". The
count lives in the store's `comments` table, and only the local client writes there (`UpsertComment`,
`internal/scm/local/local.go:309`). `RenderComment` does not emit it, so a GitHub or Bitbucket comment has no
revision. Making the GitHub client record into the same table and the renderer print the count would close that.

**Rendering is deterministic and stays that way.** `RenderComment` is a pure function of `Report`. An agent
writing free text through the app's installation token would be an unaccountable actor with write access to
every repository the app is installed on; any generated content belongs in a clearly-labelled `<details>` block
inside a comment the code still renders. None is written yet.

## GitHub

Auth is a GitHub App, not a personal access token: installation tokens are scoped to the repositories the app
is installed on and expire in an hour, where a PAT carries the whole user.

- A JWT signed with the app's RSA private key (RS256), 10-minute expiry
- Exchanged for an installation token per installation, cached until shortly before expiry
- The private key and webhook secret live in the vault

`VerifyWebhook` checks `X-Hub-Signature-256` with `hmac.Equal`. The body must be fully read before it can be
verified, which is why `maxWebhookBody` caps it — GitHub's own limit is 25 MB, and accepting that from an
internet-facing endpoint means an attacker with or without a valid signature can make the process allocate it.

A failed verification returns **401 with no explanation**. Saying which part of the signature was wrong is a
hint.

### The request path retries two things, and deliberately not a third

`Client.do` (`internal/scm/github/github.go:742`) wraps `doOnce` in a loop over exactly two cases.

**A 401, exactly once, with a fresh installation token.** A cached token can die without expiring: the App's
permissions change, the installation is suspended, someone reinstalls. None of those move the clock, so
`tokenRefreshMargin` never notices, and the daemon holds a dead token while every request 401s until the cached
expiry finally passes — up to the better part of an hour of a repository looking broken for no visible reason. A
401 is the only signal GitHub gives, so `authenticator.invalidate` (`internal/scm/github/auth.go:172`) is called
from the request path. It is guarded by a **flag, not a counter** (`triedFreshToken`): a genuine auth failure — a
wrong app ID, a revoked App — then costs two requests instead of looping. Retrying a POST here is safe because a
401 is refused *before* authorization, so nothing was created by the attempt that failed.

**A rate limit, up to `rateLimitAttempts` times** (three, `internal/scm/github/github.go:717`), waiting exactly as
long as GitHub asks. If the context ends inside the wait, the return is `errors.Join(ctxErr, apiErr)` — the
cancellation *and* the rate limit, because the limit is what the operator has to act on and a bare
`context.Canceled` names nothing actionable.

**Not a 5xx**, even though `APIError.Retryable` says it could be (`internal/scm/github/github.go:862`). The
asymmetry is about effects, not about likelihood of success: a rate limit is refused before GitHub acts, so
repeating it cannot repeat an effect, but a 500 may well have created the comment and then failed to say so. The
comment upsert finds-then-creates (`upsertComment`, `internal/scm/github/github.go:478`), so a retry after that
posts a **second** comment and breaks invariant 1. Making 5xx safe needs a re-find before each retry, or an
idempotency key; either belongs with the upsert, not in the transport, which is why `Retryable` stays honest about
what *could* be retried and `do` stays conservative about what *is*.

### Rate-limit classification was inert before this

`errorFromResponse` (`internal/scm/github/github.go:866`) sets `RateLimited` and `RetryAfter`. Both halves were
broken in ways that only showed up under load.

- **`X-RateLimit-Reset` is epoch seconds** and was parsed as RFC3339, which never matches, so every rate-limited
  response reported a zero wait. Anything acting on it would have retried immediately into the same limit. It is
  `strconv.ParseInt` and `time.Unix` now (`internal/scm/github/github.go:944`).
- **A secondary rate limit is a 403 with a *non-zero* remaining count.** That is the one a supersede storm hits —
  it fires on burst rather than on volume. The remaining-count test alone classified it as a permissions error, so
  a wait-and-retry became a failed build and a comment stuck on "Building". The fix adds a second case: a 403
  carrying `Retry-After`, or whose message contains GitHub's secondary-limit wording
  (`isSecondaryLimitMessage`, `internal/scm/github/github.go:915`). The string match is the fallback, never the
  primary test — `Retry-After` is what GitHub documents sending.

Every 403 is still not retryable. A permissions problem is the commoner cause of one, and treating them all as
transient spins forever on a misconfigured App.

`RetryAfter` needs a companion boolean. `retryAfterFrom` returns `(duration, ok)` and `APIError.retryAfterKnown`
carries it (`internal/scm/github/github.go:851`): **zero with the header present means "retry now", absent means
"no idea"**. They are opposite instructions that both leave the duration at zero, and collapsing them made every
explicit zero turn into a pointless `rateLimitFallback` delay.

Tests are in `internal/scm/github/api_test.go`, which stands a fake `api.github.com` in front of the client through
the existing `api_base` config field — the same field GitHub Enterprise uses, so the seam is production code rather
than a test hook. It covers the epoch parsing, both secondary-limit shapes, the genuine 403, the retry bound, the
zero-versus-absent distinction, context cancellation mid-wait, the 5xx non-retry, and both 401 paths.

### Only repositories with a project build

Installing the App on a repository does not opt it in. A delivery builds only if the repository has a project row
(`Daemon.DeliveryAllowed`, `internal/daemon/daemon.go:1746`); anything else is an info line in the log, because on
a publicly installable App a stranger's install is ordinary, not a fault. A failed lookup refuses. The local
platform is exempt, since its repositories are directories the operator created.

The first report a build makes, "queued", is `UpdateOnly`: it edits a comment that already exists and never posts
one. Nothing is known yet about whether the pull request touches the documentation, so a pull request that turns out
to touch none never gets a comment.

### Fork pull requests are refused

Building one executes a stranger's `package.json` under an installation token. There is no flag for this and
there should not be. See [10-security.md](10-security.md).

The check compares `head.repo.full_name` to the base repository, case-insensitively
(`internal/scm/github/webhook.go:142`). A null head repository is refused too: GitHub sends one when the fork was
deleted after the pull request opened, and the head commit is still fetchable from the base repository.

Two weaknesses remain. The invariant lives in that one `if` and nowhere else: `model.PullRequest` has no fork field,
so the daemon cannot check it a second time, and each new platform client has to remember it. And the refusal is
silent: a log line, and nothing on the pull request, so a contributor from a fork sees no preview and no reason.

### What GitHub support does not do yet

- **Uninstalling the App changes nothing.** The App does not handle `installation` or `installation_repositories`
  deliveries, so removing it from a repository leaves every preview, share and comment in place. Mapping `deleted`
  and `removed` onto the teardown path is the fix. It is the one gap here that leaves resources running that the
  affected repository cannot stop.
- **The check run can pick up another App's run.** `findCheckRun` filters by `check_name` and takes the first result
  (`internal/scm/github/github.go:618`). That endpoint returns runs from every App, so another App's check named
  `nfpreview` would be PATCHed and fail with a permission error. Comparing each run's `app` field closes it.
- **The check run's summary is the whole comment**, marker and build-log excerpt included
  (`internal/scm/github/github.go:591`). It wants its own short rendering, with the log in `output.text`.
- **"Re-run" on the check does nothing.** `check_run` deliveries are not handled, so `rerequested` is ignored. A
  rebuild button in a place reviewers already look needs that event plus a mapping back to the pull request.
- **A new private key is not checked when it is saved.** `rewireGitHub` installs a client without calling
  `Validate`, which runs only at startup (`cmd/nfpreview/main.go:1104`). A wrong key shows up first as a build that
  fails at clone.
- **`findComment` has no page limit.** It walks every page of comments until a short one. The in-memory comment ID
  cache means that happens once per preview per process, not on every report.
- **Two organizations can collide on a name.** The default name template, `{{.Repo.Name}}-{{.Name}}`
  (`internal/config/config.go:680`), has no owner, so `acme/docs` and `beta/docs` with the same branch render the
  same name. Adding the owner moves every live preview's URL, so it is cheaper done early.
- **A final report that fails is lost.** Retries cover rate limits and one 401, but if the "ready" report still
  cannot be written, the comment says "Building" until the next push. A persistent table of reports owed, drained
  by the worker loop, is the real fix.
- **`Validate` is not on `scm.Client`**, so `cmd/nfpreview` type-asserts to the concrete client to call it.
- **`Draft` is decoded and never read** (`internal/scm/github/webhook.go:89`).

Deliberate limits, written down so nobody finds them as bugs:

- The build queue is global and first-in first-out. One organization's twenty pull requests delay another's one.
- A redelivered webhook is not deduplicated. The ingress answers 202 before doing the work, so GitHub rarely
  redelivers, and a duplicate costs one superseded build.
- `edited` does not rebuild, even when the base branch changed: the head did not move, so there is nothing new to
  build (`internal/scm/github/webhook.go:159`).
- GitHub Enterprise is untested. `api_base` is honoured, and `CloneURL` derives the git host from it, but nothing
  checks the GHE version, and a GHE instance behind a private CA has no trust-store setting.

## The local simulator

`internal/scm/local` is a real `scm.Client` against **bare git repositories on disk**. It exists so the entire
loop — push, detect, build, publish, comment, update — runs with no GitHub account, no network, and no tunnel.

`nfpreview sim init <name>` creates a bare repo with a generated `post-receive` hook that `curl`s
`/webhook/local`. **Nothing monitors git** — no polling, no file watching. A push is a webhook delivery, exactly
as on GitHub; only the sender differs.

The hook is the *only* simulated part. Everything downstream of the webhook is the production path. A mock that
short-circuited the queue would not have caught the supersede races, and a fake builder would not have caught
the base-URL failures.

Three decisions in the hook:

- **Pushing the base branch does nothing.** A preview belongs to a branch under review.
- **The pull request number is `cksum` of the branch name**, so repeated pushes update one comment rather than
  opening a new one each time. Collisions across branches are possible and harmless.
- **Deleting a branch sends `closed`**, which is how the teardown path gets exercised.

`sim init` refuses when the ingress has no TCP listener. The hook is a `curl`, so an overlay-only configuration
has nowhere to post, and a hook written against an empty address fails on every push with a bare curl error
rather than anything that names the cause.

There is nowhere to put a comment, so `GET /pr` renders the same `Report` as a page — the identical renderer
that produces the GitHub comment.

`ChangedFiles` is `git diff --name-only base...head`. Three dots: changes since the branch diverged, not since
the tip of base, or every commit landing on main would show as a change to every open branch. The hosted
clients ask the platform because a depth-1 clone lacks the history; here the bare repository *is* the platform.

`repoPath` rejects a name containing `/`, `\`, `:`, or equal to `.` or `..`, and requires the directory to
exist. The name arrives from a webhook and selects a directory to run git against.

`gitOutput` captures stderr separately and runs it through `scrubGitOutput`, because git puts the userinfo
component of a URL into its own error messages.

**`/webhook/local` has no signature.** It is unauthenticated by design, for a loopback development loop against
repositories you created. It must not be enabled on a daemon whose ingress is reachable by anyone untrusted.

This is not a test fixture. It is how the demo runs, and it is how every bug in the exposer and concurrency
sections was found.

## Bitbucket

Bitbucket Cloud is the second implementation of `scm.Client` (`internal/scm/bitbucket`). Most of what follows was
checked against a live workspace, including one where Vercel's own Bitbucket integration does the same job, rather
than taken from documentation. The differences from GitHub that cost the most when forgotten are the short commit
hash, the signature header, and the credential that never expires.

### The credential

A GitHub App is three things at once: a bot identity, a grant scoped to the repositories it is installed on, and one
webhook subscription for all of them. Bitbucket sells those separately, and no single construct gives all three.

| Construct | Why not, or why |
|---|---|
| Forge app | The structural match, but its code runs on Atlassian's servers. nfpreview's job is to run `npm install` on hardware the operator controls, so a Forge app would only be a control plane in front of the daemon, plus a manifest and an Atlassian developer account. |
| Connect app | Closed to new apps since 2 Feb 2026. |
| OAuth 2.0 consumer | The only expiring credential, but refresh tokens rotate, which makes the credential state the request path must write back into a vault that can be locked. Two `Publish` calls would race to store two refresh tokens. |
| App password | Removed 28 July 2026. |
| **Access token** (repository, project or workspace) | **Used.** A bot identity and an explicit scope list. It does not expire on its own. |
| Atlassian API token | Supported as `auth: api_token`. It carries everything its owner can see, so it is the fallback. |

`bitbucket.auth` picks the mode and is never inferred from which vault keys exist: a vault mid-setup holds a subset
of everything, and a client that fell back to the wider credential would authenticate as the wrong identity with
nothing in the config saying so. `access_token` sends `Bearer`; `api_token` sends `Basic` with `bitbucket.email` and
`bitbucket.api_token`. A project can carry its own credential, which wins outright over the workspace-wide one
(`Client.credentialFor`, `internal/scm/bitbucket/bitbucket.go:194`).

There is no authenticator, token cache or invalidate-on-401, because nothing expires on a schedule. The cost is that
whatever `CloneURL` returns is as long-lived as the stored credential. It is **not** registered with
`internal/redact`, which only sees shell-shaped build secrets. What keeps it out of logs is `pipeline.scrub`, which
strips userinfo from git's output, and `vault.Secret`'s redacting formatters. A new code path that printed
`CloneURL`'s result, assuming the redactor knows the value, would leak it.

Comments are attributed to whoever owns the credential. Vercel's integration has the same limit: every comment it
posts comes back with `user.type: "user"` and the name of the person who connected it.

Authenticated REST calls must go to `https://api.bitbucket.org` (required since 4 May 2026), and `checkAPIBase`
rejects anything else with that value in the error. The HTTP transport dials IPv4 first (`ipv4First`), because an
IPv6 connection to that host can complete TLS and then be reset mid-response, which Go's fallback does not retry
and which looks like a bad token.

### Webhooks

The signature header is `X-Hub-Signature`, with a value of `sha256=<hex>` over the raw body. On GitHub that header
name is the legacy SHA-1 one, so the two clients never share a "find the signature header" helper. The HMAC check
itself is shared, `scm.VerifyHMACSHA256` (`internal/scm/scm.go:150`), and a method other than `sha256` fails.

A missing header is `ErrBadSignature`, with a message that names the secret to set. Bitbucket sends no signature at
all when the webhook's secret is blank, so accepting unsigned deliveries would turn one empty form field into an
unauthenticated build trigger.

`X-Attempt-Number` above 1 is logged and never used to deduplicate: `store.Enqueue` already collapses repeat work for
one preview, and dropping attempt 2 would drop the retry of a delivery that never landed.

| `X-Event-Key` | Kind |
|---|---|
| `pullrequest:created`, `pullrequest:updated` | `EventBuild` |
| `pullrequest:fulfilled` (merged), `pullrequest:rejected` (declined) | `EventTeardown` |
| `repo:push` | a rebuild of the default branch's preview |
| anything else | ignored |

`pullrequest:updated` also fires for a title, description, reviewer or target change, so a typo fix in a description
rebuilds the site. That is accepted: suppressing it means remembering the last SHA per pull request across restarts,
and a client that reads the database to decide what a webhook means behaves differently on a fresh install. Enqueue
and supersede absorb the churn. Drafts are built, as on GitHub.

**The commit hash in a pull request object is twelve characters.** Git resolves the abbreviation, so the clone and
build work and nothing visibly fails, while every comparison against a full hash disagrees. `resolveCommit` turns it
into the full SHA with one request while the webhook is verified, and a failure is an error rather than a fallback to
the short form.

The fork check compares `source.repository.full_name` with the destination, and an absent source repository is
refused, as on GitHub. The repository's `parent` field answers "is this repository a fork", not "is this pull
request from one", and is ignored.

### Cloning, changed files and the comment

`CloneURL` is built, not decorated: `https://<user>:<secret>@bitbucket.org/<workspace>/<slug>.git`, with both halves
escaped. The user is the literal `x-token-auth` for an access token, or the email for an API token. The clone link
Bitbucket returns already carries a username, so adding credentials to it would put two `@` in the authority.

`ChangedFiles` reads the pull request's diffstat. A rename contributes both paths, and an added or removed file has
no `old` or `new` object respectively. The last page has no `next` at all. A `next` link to another host is refused
(`samePage`), and the walk stops at the same 30-page bound as GitHub's.

The comment uses `MarkerLinkRef`, because Bitbucket escapes raw HTML and an HTML-comment marker would render as a
visible line of text (see the marker section above). `findComment` skips `deleted` comments, which the list endpoint
returns with their bodies intact, and `pending` ones, which are unpublished review drafts. Matching either would
edit a comment nobody can see.

The create is the one request `do` does not send: it goes through `create`, which retries a 429 but not a 5xx. A 500
on that POST does not say the comment was not made, and a retry would post a second one (invariant 8). The report
fails instead, and the next report finds the comment by its marker and edits it. Every other request is a read, a
PUT of a known comment, or a build status keyed by `(commit, key)`, and is safe to send twice.

### Build statuses instead of check runs

A commit build status is keyed by `(commit, key)`, so re-posting the same `key` is the update and no lookup is
needed. Bitbucket has no neutral and no queued state: a skip is `STOPPED` with a description saying why, and queued
is reported as `INPROGRESS`. `url` is required, so no status is posted until the preview has a URL. Like the check
run, the status is best effort, and `Retract` leaves it alone. A status posted through the API does not necessarily
satisfy a pull request's merge check for builds, so a required docs preview is not something this can promise.

### Known gaps

- **`Retry-After` is parsed only as seconds.** Bitbucket may send an HTTP-date, and that parses to no wait.
- **The error envelope's `detail` is decoded as a string.** A missing-scope 403 sends `detail` as an object with
  `required` and `granted` lists, so the decode fails and the message falls back to the raw body.
- **`Validate` is not on `scm.Client`**, as on GitHub.
- **Bitbucket Data Center is not supported.** It is a different API, event set and auth, not Cloud at another
  address, so it would be its own platform, config block, route and package, not a `kind` field here.

## Report and state

```go
type Report struct {
    PR        model.PullRequest
    PreviewID string
    State     State      // queued | building | ready | skipped | failed
    URL       string
    Name      string
    Commit    string
    Reason    string     // already scrubbed
    Duration  time.Duration
    UpdatedAt time.Time
}
```

`Reason` is scrubbed by the daemon before it gets here (`d.scrub`), because it carries build output and a
comment is the most public place a leaked credential could land.

`report` uses a **detached context with a 30-second timeout**, so a cancelled build can still say why it
stopped.

A superseded build writes no report at all: a newer build is already updating the same comment, and a late
failure would overwrite a perfectly good "ready".

## Invariants

1. One comment per pull request per nfpreview instance, matched by marker.
2. Comment rendering is a pure function of `Report`.
3. An unverified webhook is rejected with 401 and no diagnostic detail, on **every** platform. A client that
   cannot authenticate a delivery returns `scm.ErrBadSignature` and nothing else.
4. The webhook body is capped before it is read.
5. Fork pull requests never reach the builder.
6. `Reason` is scrubbed before it reaches a client.
7. A superseded build publishes nothing.
8. No request whose failure might have taken effect is retried in `do`. Adding a status to the retry set requires
   showing that repeating it cannot repeat an effect, or making the caller idempotent first.
