// Package scm abstracts the source-control host: how a webhook is
// authenticated, how a repository is cloned, and how the result of a build is
// reported back to the pull request.
//
// GitHub and Bitbucket differ in almost every detail — App-installation JWTs
// versus basic auth with an API token, check runs versus build statuses,
// PATCH versus PUT to edit a comment — but they agree on the shape nfpreview
// needs, which is what this package captures.
package scm

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/netfoundry/docpreview/internal/model"
)

// State is the lifecycle stage of a preview, as reported to the pull request.
type State string

const (
	// StateQueued means the change was accepted and a build is pending.
	StateQueued State = "queued"
	// StateBuilding means a build is running.
	StateBuilding State = "building"
	// StateReady means the preview is live at Report.URL.
	StateReady State = "ready"
	// StateSkipped means nothing in the change was documentation.
	StateSkipped State = "skipped"
	// StateFailed means the build or the publish failed.
	StateFailed State = "failed"
)

// Report is everything nfpreview knows about a preview at one moment. It is
// rendered into the pull request comment and, where the platform supports it,
// into a commit status.
type Report struct {
	PR        model.PullRequest
	PreviewID string
	State     State

	// URL is the public preview address. Set once State is StateReady.
	URL string

	// Name is the public hostname label, shown so a reviewer can tell at a
	// glance which branch a URL belongs to.
	Name string

	// Reason explains a skip or a failure in one line.
	//
	// Rendered into the comment only for a skip, where it is an explanation
	// written for the pull request author — "no documentation changes". A
	// failure's reason is an internal error string carrying host paths, internal
	// hostnames and API detail, and the comment is public on any public
	// repository. It stays in the daemon's log and the build log. See
	// RenderComment.
	Reason string

	// LogExcerpt is the tail of the build output. Kept out of the comment for
	// the same reason as a failure's Reason: it is the build host's stdout, and
	// what a build prints is not a decision anybody made about what to publish.
	//
	// Still carried on the Report because the dashboard and the local platform's
	// own pull request page render it, and neither is public.
	LogExcerpt string

	// DetailURL points at the build log for this preview. The comment links the state word to it,
	// and a failure names it again in the sentence that declines to quote the log.
	//
	// Empty when the operator has configured no address the link would work from, in which case
	// the state is plain text and the comment names the dashboard instead.
	DetailURL string

	// DashboardURL is the dashboard itself, which the comment's project column links to.
	//
	// Separate from DetailURL, which addresses one preview's log. This is where the previews live
	// and stays useful after this one is torn down — the same distinction Vercel draws between a
	// project and a deployment. Empty when no address is configured, and the project is then plain
	// text rather than a link to nowhere.
	DashboardURL string

	// Commit is the SHA that produced this state.
	Commit string

	// Duration is how long the build took.
	Duration time.Duration

	// UpdatedAt is when this report was generated.
	UpdatedAt time.Time

	// Title heads the pull request comment and names the Bitbucket build status. Empty means
	// DefaultTitle, so a report built anywhere other than the daemon still renders a heading.
	Title string

	// UpdateOnly says this report may edit the preview's comment and must not create one.
	//
	// A new comment notifies everybody subscribed to the pull request, so one is only worth
	// posting once there is a preview to talk about. Until detection has said the pull
	// request touches the documentation, nothing is: queued, the first building, and skipped
	// are all UpdateOnly. A pull request that already has a comment, from an earlier commit
	// that did build, still has it edited, so it never shows a state that has passed.
	//
	// It governs the comment alone. A check run or build status is written either way.
	UpdateOnly bool

	// Links are extra sites for the preview, such as a failed visual regression report.
	Links []Link
}

type Link struct {
	Title string
	URL   string
}

// DefaultTitle is the heading used when preview.title is not set.
const DefaultTitle = "NetFoundry Preview"

// TitleOf returns the report's heading, falling back to DefaultTitle.
func TitleOf(r Report) string {
	if t := strings.TrimSpace(r.Title); t != "" {
		return t
	}
	return DefaultTitle
}

// ErrBadSignature means a webhook delivery did not come from the platform it
// claims to, or the webhook secret is wrong.
//
// It lives here rather than in one platform's package because the ingress has to
// distinguish "this is not authentic" from "this is malformed" — the first is a
// 401 and gets logged as a rejection, the second is a 400 — and it cannot do
// that by asking whether the error came from GitHub. A bad signature on any
// platform must answer 401, not 400, which would tell a caller probing for a
// valid secret that its guess was structurally fine.
var ErrBadSignature = errors.New("webhook signature verification failed")

// VerifyHMACSHA256 checks header, of the form "sha256=<hex>", against the
// HMAC-SHA256 of body keyed by secret.
//
// Here rather than in each platform's package because this was written twice
// already — byte for byte, in the github and local clients — and Bitbucket would
// have been the third place somebody could accidentally write `==` instead of
// hmac.Equal. Both hosted platforms spell the *value* the same way; what they
// disagree about is the header *name*, which stays the caller's business:
// GitHub's `X-Hub-Signature` is a legacy SHA-1 digest while Bitbucket's
// `X-Hub-Signature` is SHA-256, so a shared "find the signature header" helper
// would be the bug this one avoids.
//
// A method other than sha256 is a verification failure, not an unknown to wave
// through — Atlassian reserves the right to send something else, and an
// accepted-but-unverified delivery is a build trigger.
func VerifyHMACSHA256(secret, body []byte, header string) bool {
	const prefix = "sha256="
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	want, err := hex.DecodeString(strings.TrimPrefix(header, prefix))
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	// Constant time: a byte-at-a-time comparison leaks the expected digest to a
	// caller willing to make a few thousand requests.
	return hmac.Equal(mac.Sum(nil), want)
}

// Client is everything nfpreview needs from one source-control platform.
type Client interface {
	// Platform names the host this client talks to.
	Platform() model.Platform

	// VerifyWebhook authenticates a raw webhook delivery and returns the
	// events it describes. A single delivery yields zero or one events today,
	// but the slice keeps the door open for batched payloads and makes
	// "nothing actionable here" the natural, allocation-free answer.
	VerifyWebhook(ctx context.Context, headers map[string][]string, body []byte) ([]Event, error)

	// CloneURL returns a URL that git can clone without further configuration,
	// including any short-lived credential. The result is a secret: it embeds
	// a token, so it must never be logged or written into a comment.
	CloneURL(ctx context.Context, pr model.PullRequest) (string, error)

	// ChangedFiles lists the repository-relative paths the pull request
	// touches.
	//
	// This comes from the platform rather than from git on purpose. Computing
	// it locally would mean finding the merge base, which means fetching
	// enough history to have one — and the whole appeal of a preview builder
	// is that it can clone at depth 1 and start building in two seconds. Both
	// hosts already know the answer; asking them costs one request.
	ChangedFiles(ctx context.Context, pr model.PullRequest) ([]string, error)

	// Publish writes the report to the pull request, editing the existing
	// nfpreview comment rather than adding another one.
	Publish(ctx context.Context, r Report) error

	// Retract removes nfpreview's comment and any status it owns. Called when
	// a pull request is closed and its preview torn down.
	Retract(ctx context.Context, pr model.PullRequest) error
}

// EventKind classifies what a webhook delivery is asking nfpreview to do.
type EventKind string

const (
	// EventBuild means "this pull request has new code; build it".
	EventBuild EventKind = "build"
	// EventTeardown means "this pull request is over; clean up".
	EventTeardown EventKind = "teardown"
	// EventRun means a CI workflow run on this pull request finished. It may carry a report to
	// serve on the dashboard.
	EventRun EventKind = "run"
)

// WorkflowRun is a CI run, as nfpreview needs it to fetch or drop a report.
type WorkflowRun struct {
	ID int64
	// Path is the workflow file, e.g. ".github/workflows/visual-regression.yml".
	Path string
	// Status is "completed" once the run is over. A run that asks for its own report from a
	// failing step is still "in_progress".
	Status string
	// Conclusion is "success", "failure" and so on once Status is "completed".
	Conclusion string
	HTMLURL    string
}

// RunReader is implemented by clients that can look up a CI run and download its artifacts.
//
// Optional, so a platform client may lack it.
type RunReader interface {
	// WorkflowRun looks up a run and the pull request it ran for. A run for a fork, or for
	// no pull request, is an error.
	WorkflowRun(ctx context.Context, repo model.Repo, runID int64) (model.PullRequest, WorkflowRun, error)

	// RepoFile reads one file from the repository at a commit. A missing file returns
	// (nil, nil).
	RepoFile(ctx context.Context, pr model.PullRequest, ref, path string) ([]byte, error)

	// DownloadArtifact writes the named artifact of a run, a zip, to w, and reports whether
	// the run had one. At most limit bytes are written.
	DownloadArtifact(ctx context.Context, pr model.PullRequest, runID int64, name string,
		w io.Writer, limit int64) (bool, error)
}

// Event is a normalized webhook delivery.
type Event struct {
	Kind EventKind
	PR   model.PullRequest

	// Delivery is the platform's delivery ID, carried into logs so a report of
	// "nothing happened when I pushed" can be traced to a specific request.
	Delivery string

	// Refresh means "rebuild this if it already exists, otherwise do nothing".
	//
	// Set by the push handlers, and only by them. A push to a default branch says the branch
	// moved; it does not say anybody wants a permanent preview of that repository. Without
	// this, installing the App on a repository would silently publish a `main` preview for it
	// the first time anyone pushed — for every repository the App can see, whether or not it
	// has a project row or has ever been previewed.
	//
	// Creating a branch preview stays where it was: adding a project, the startup backfill, and
	// the button on the project card. All three are somebody asking.
	Refresh bool

	// Rebuild means somebody asked for this commit to be built again.
	//
	// Set by the operator's rebuild, and only there. Every other event for a commit that is
	// already building leaves that build alone: GitHub sends ready_for_review and reopened
	// for a commit it has already sent, and replacing a build halfway through to produce
	// the same site again costs minutes and a comment edit for nothing. A rebuild is the
	// one case where the running build is the thing being replaced.
	Rebuild bool

	// Run is the CI run for an EventRun.
	Run *WorkflowRun
}

// RepoChecker is implemented by clients that can verify their credential reaches one
// repository, returning one entry per permission it tried.
//
// Optional, and needed by exactly one platform for a reason worth stating: a GitHub App is
// installed on repositories, so the installation *is* the check and a token that cannot
// reach a repository does not exist. A Bitbucket access token is scoped to a repository at
// creation and pasted in by hand, so nothing has confirmed it reaches anything until
// something tries — and both ways of getting it wrong are quiet, one failing twenty seconds
// into a clone and the other at the comment after a successful build.
//
// The error is for a check that could not start at all — no credential stored anywhere. A
// check that ran and was refused is not an error: it is a RepoCheck with a failed step,
// because which step failed is the answer the operator is asking for.
type RepoChecker interface {
	CheckRepo(ctx context.Context, repo model.Repo) (RepoCheck, error)
}

// The outcomes a CheckStep settles to.
//
// Three rather than two, because one of the permissions a build needs cannot be proven
// without writing to a pull request, and reporting it as a pass would be the page claiming
// something nobody checked — while reporting it as a failure would send somebody to fix a
// token that may be fine.
const (
	CheckPass         = "pass"
	CheckFail         = "fail"
	CheckNotAttempted = "not_attempted"
)

// RepoCheck is what a credential test found, structured so the page can say what was
// tested and how, rather than printing one sentence that does not say which half failed.
type RepoCheck struct {
	Credential CheckedCredential `json:"credential"`
	Checks     []CheckStep       `json:"checks"`
}

// OK reports whether nothing failed. A step that was not attempted is not a failure.
func (r RepoCheck) OK() bool {
	for _, c := range r.Checks {
		if c.Outcome == CheckFail {
			return false
		}
	}
	return len(r.Checks) > 0
}

// CheckedCredential says which credential the requests went out with.
//
// Masked by the client, before it leaves the process. Nothing in this system reads a
// secret back, and a test button is exactly the place that would quietly become the
// exception — so Header carries the shape of the Authorization header and at most the last
// four characters of the token, never the value, and there is no field that could hold it.
type CheckedCredential struct {
	// Source names where it came from: the project's own token or the workspace's.
	Source string `json:"source"`
	// Header is the Authorization header as sent, masked: "Authorization: Bearer ••••••9f2c".
	Header string `json:"header"`
}

// CheckStep is one request the check made, or declined to make.
type CheckStep struct {
	// Name is what the request proves, in the operator's terms: "Repository read".
	Name string `json:"name"`
	// Request is the method and URL, so the reader can see exactly what was asked.
	Request string `json:"request"`
	// Outcome is one of CheckPass, CheckFail, CheckNotAttempted.
	Outcome string `json:"outcome"`
	// Message is what came back. On a failure it is the platform's own message, which names
	// a missing scope in a way this code cannot.
	Message string `json:"message"`
}

// PullRequestLister is implemented by clients that can be asked what is open on a
// repository, rather than waiting to be told by a webhook.
//
// Optional rather than part of Client, because every other path into a build starts with
// a delivery and a platform that cannot answer this is still a usable platform. The one
// caller is adding a project from the dashboard: there is no delivery behind that, so
// without this a newly added repository does nothing until somebody happens to push, and
// "I added it and nothing happened" is indistinguishable from a broken install.
//
// Implementations must drop pull requests from forks, for the same reason the webhook
// path does: building a fork's branch runs its author's code on this host.
type PullRequestLister interface {
	OpenPullRequests(ctx context.Context, repo model.Repo) ([]model.PullRequest, error)
}

// BranchResolver is implemented by clients that can name a repository's default branch and
// the commit at its tip.
//
// Optional, like the two above, and needed for branch previews: the permanent preview of
// `main` cannot be built without knowing what "main" is called here and what it currently
// points at. Neither is guessable. A repository's default branch is `master` often enough
// that assuming `main` would silently build nothing on it, and a build needs a commit —
// passing an empty HeadSHA makes the clone take whatever the branch happens to be at, which
// is a different commit from the one the preview would claim to be showing.
//
// Both are returned together because both come from the same one or two API calls, and a
// caller that has one without the other cannot do anything with it.
type BranchResolver interface {
	// DefaultBranch names the repository's default branch and the commit at its tip.
	DefaultBranch(ctx context.Context, repo model.Repo) (branch, commit string, err error)

	// BranchTip is the same question for a branch the caller already knows the name of,
	// so rebuilding a branch preview does not have to assume the tip has not moved.
	BranchTip(ctx context.Context, repo model.Repo, branch string) (commit string, err error)
}

// MarkerStyle selects how the self-identifying marker is embedded in a comment
// body.
//
// The protocol is the same on every platform — list the comments, find ours, edit
// it — but the syntax that renders to nothing is not, and that is not a detail a
// platform can be trusted to get right by copying the other one.
type MarkerStyle int

const (
	// MarkerHTMLComment is `<!-- nfpreview:<id> -->`, and is what GitHub gets.
	// Invisible there, because GitHub's renderer honours raw HTML.
	MarkerHTMLComment MarkerStyle = iota

	// MarkerLinkRef is `[nfpreview]: #<id>`, a CommonMark link reference
	// definition: every conforming renderer consumes it as a definition and emits
	// nothing for it, whether or not raw HTML is allowed.
	//
	// It exists because Bitbucket Cloud escapes raw HTML, which turns
	// MarkerHTMLComment into a visible paragraph of literal text at the bottom of
	// the comment. That is not a guess — Vercel's own integration ships
	// `<!-- vercel-commit-author-required -->` and Bitbucket renders it as
	// `<p>&lt;!-- … --&gt;</p>` on a public pull request. Their *other* comment
	// uses a link reference definition and the line vanishes from the rendered
	// HTML entirely. See docs/design/09-scm.md.
	MarkerLinkRef
)

// Marker returns the marker that identifies nfpreview's own comment on a pull
// request, in the style GitHub wants.
//
// This is how the comment gets edited instead of duplicated. There is no platform
// API for "the comment I made earlier", and storing comment IDs in our database
// means a restored backup or a fresh install starts spamming. A marker in the body
// makes the comment self-identifying: list the comments, find ours, edit it. The
// preview ID is included so that two nfpreview instances watching the same
// repository — staging and production, say — do not fight over one comment.
//
// Kept as the one-argument form because every caller that writes a comment today
// writes a GitHub one, and a platform that needs the other style should reach for
// MarkerFor rather than change what this means.
func Marker(previewID string) string {
	return MarkerFor(previewID, MarkerHTMLComment)
}

// MarkerFor renders a marker in the given style.
func MarkerFor(previewID string, s MarkerStyle) string {
	if s == MarkerLinkRef {
		// A `#`-prefixed destination, so that a renderer which does resolve the
		// label produces a same-page anchor rather than a request to somewhere.
		return fmt.Sprintf("[nfpreview]: #%s", previewID)
	}
	return fmt.Sprintf("<!-- nfpreview:%s -->", previewID)
}

// HasMarker reports whether a comment body is nfpreview's, in any style.
//
// **Both styles, forever.** This is the load-bearing part of having two, and the
// reason introducing MarkerLinkRef is not just "change the constant": a daemon
// upgraded across a style change finds comments it wrote in the old one, and a
// matcher that knew only the new style would post a second comment on every open
// pull request at once — the exact failure the marker exists to prevent.
//
// So a style may be added here and none may ever be removed. Deleting a branch of
// this function is the one change that cannot be made safely, however dead the old
// style looks: the comments are on somebody else's server and outlive every release
// of this program.
//
// The same rule covers the program's own name. Releases up to v0.4.9 were called
// docpreview and wrote `docpreview` in both styles, and those comments are still on
// open pull requests. Matching them lets the first nfpreview build edit the existing
// comment, which rewrites its marker to the new spelling, instead of posting a second.
func HasMarker(body, previewID string) bool {
	return strings.Contains(body, MarkerFor(previewID, MarkerHTMLComment)) ||
		strings.Contains(body, MarkerFor(previewID, MarkerLinkRef)) ||
		strings.Contains(body, fmt.Sprintf("<!-- docpreview:%s -->", previewID)) ||
		strings.Contains(body, fmt.Sprintf("[docpreview]: #%s", previewID))
}
