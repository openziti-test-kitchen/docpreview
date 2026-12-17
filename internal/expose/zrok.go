package expose

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-openapi/runtime"
	httptransport "github.com/go-openapi/runtime/client"
	"github.com/openziti/zrok/v2/environment"
	"github.com/openziti/zrok/v2/environment/env_core"
	"github.com/openziti/zrok/v2/rest_client_zrok/metadata"
	"github.com/openziti/zrok/v2/rest_client_zrok/share"
	"github.com/openziti/zrok/v2/sdk/golang/sdk"

	"github.com/netfoundry/docpreview/internal/config"
)

// targetPrefix tags every share nfpreview creates.
//
// zrok's Target field is free-form for our purposes — with an SDK listener we
// serve the traffic ourselves, so nothing dials the target — which makes it a
// convenient place to stamp ownership. ListShares supports a substring filter
// on Target, so this prefix is how Reap tells "a share nfpreview made" from
// "a share the operator made by hand in another terminal". Deleting the latter
// would be rude.
const targetPrefix = "nfpreview:"

// legacyTargetPrefix is the tag releases up to v0.4.9 wrote, when the program was called
// docpreview.
//
// Recognised as ours wherever a share is listed: adopted at startup, reaped when nothing
// claims it, and reclaimed when it holds a name a preview needs. Without this an upgraded
// daemon neither adopts nor reaps the shares the old one left, and each of them still holds
// the reserved name its preview republishes under, so every restored preview fails to publish.
// An adopted share keeps the old tag until its preview next gets a share of its own, so this
// stays.
const legacyTargetPrefix = "docpreview:"

// listTargetFilter is the substring passed to ListShares. The controller's Target filter is a
// substring match, so this one call returns every spelling; parseTag then reads the tag.
const listTargetFilter = "preview:"

// Zrok publishes previews over an OpenZiti overlay using zrok v2.
//
// The v2 model is what makes this work cleanly. In v1 a stable public address
// meant a "reserved share", and moving or rebuilding it churned the URL. In v2
// names live in a namespace independently of any share, so we can attach the
// name "my-feature-branch" to a share once and keep it across rebuilds and
// restarts, and the reviewer's bookmark keeps working. That property is the whole reason the PR comment can
// be written once and edited thereafter.
type Zrok struct {
	cfg config.ZrokConfig
	log *slog.Logger

	root      env_core.Root
	namespace string

	// instance is this installation's id, stamped into the Target of every share it creates.
	// See owner.go. Set once, before the first call, by SetInstance.
	instance string

	mu   sync.Mutex
	live map[string]*zrokShare // keyed by preview id

	// reserving holds each name a Publish has claimed and not yet recorded in live, mapped to the
	// publication keys that hold the claim and how many publishes of each are running. One
	// preview can hold a name twice at once: two builds of one commit share a name. See claimName.
	reserving map[string]map[string]int
}

type zrokShare struct {
	token     string
	previewID string
	name      string
	listener  interface{ Close() error }
	server    *http.Server
	site      *swapHandler
	url       string
}

// swapHandler is the handler a share serves, replaceable while the share stays up.
//
// A rebuild of a branch changes what is served, not where. Swapping the handler keeps the share
// and its listener, so a push costs no zrok calls at all — where deleting the share and creating
// another cost one share creation per commit against the account's rate limit.
type swapHandler struct{ h atomic.Pointer[http.Handler] }

func newSwapHandler(h http.Handler) *swapHandler {
	s := &swapHandler{}
	s.h.Store(&h)
	return s
}

func (s *swapHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	(*s.h.Load()).ServeHTTP(w, r)
}

// NewZrok builds a zrok exposer. It loads the on-disk zrok environment
// immediately so that a missing or unenabled environment is reported at
// construction rather than on the first build.
func NewZrok(cfg config.ZrokConfig, log *slog.Logger) (*Zrok, error) {
	root, err := environment.LoadRoot()
	if err != nil {
		return nil, fmt.Errorf("loading zrok environment (is zrok2 installed and enabled?): %w", err)
	}

	z := &Zrok{
		cfg:  cfg,
		log:  log.With("exposer", "zrok2"),
		root: root,
		live: map[string]*zrokShare{},
	}

	z.namespace = cfg.Namespace
	if z.namespace == "" {
		ns, src := root.DefaultNamespace()
		if ns == "" {
			return nil, errors.New("no zrok namespace configured and the environment has no default; " +
				"set exposer.zrok2.namespace or run 'zrok2 config set defaultNamespace <ns>'")
		}
		z.namespace = ns
		z.log.Debug("using zrok default namespace", "namespace", ns, "source", src)
	}

	return z, nil
}

func (z *Zrok) Kind() string { return "zrok2" }

// SetInstance gives the exposer the installation id it stamps shares with and reaps by. Called
// once, before anything is published or reaped.
func (z *Zrok) SetInstance(id string) { z.instance = id }

// Validate confirms the local zrok environment is enabled and that the
// controller is reachable and agrees we exist.
//
// Checking IsEnabled alone is not enough: the on-disk environment can be
// present and enabled while the account token has been revoked server-side, in
// which case every share creation fails with an opaque 401. One round trip here
// converts that into a startup error with a fix in it.
func (z *Zrok) Validate(ctx context.Context) error {
	if !z.root.IsEnabled() {
		// Names the built-in path first, rather than `zrok2 enable`, which needs a second
		// binary and its own account. The same message covers no account, the wrong
		// environment directory, and a revoked token — Validate cannot tell those apart
		// from IsEnabled alone.
		return errors.New("no zrok environment is enrolled here; sign up and enrol from the " +
			"dashboard at /secrets, or run 'nfpreview zrok invite <email>'. If you already " +
			"have an environment, 'nfpreview zrok status' says which directory this " +
			"installation is looking in")
	}

	// Refused before the round trip, because the round trip against the wrong version does not
	// fail cleanly: a v1 controller answers the v2 paths with a 404 that reads as a deleted
	// environment, which sends the operator to re-enrol against the same wrong service.
	apiEndpointForCheck, _ := z.root.ApiEndpoint()
	if why := zrokUnsupported(z.root, apiEndpointForCheck); why != "" {
		return errors.New(why + "; 'nfpreview zrok status' says which directory this " +
			"installation reads, and 'nfpreview zrok disable -yes' then a fresh enrolment " +
			"moves it")
	}

	client, err := z.root.Client()
	if err != nil {
		return fmt.Errorf("building zrok client: %w", err)
	}

	params := metadata.NewGetEnvironmentDetailParamsWithContext(ctx)
	params.EnvZID = z.root.Environment().ZitiIdentity
	if _, err := client.Metadata.GetEnvironmentDetail(params, z.auth()); err != nil {
		return fmt.Errorf("zrok controller rejected this environment "+
			"(token revoked, or environment deleted server-side? try 'zrok2 disable' then 'zrok2 enable'): %w", err)
	}

	apiEndpoint, _ := z.root.ApiEndpoint()
	z.log.Info("zrok environment validated",
		"api", apiEndpoint,
		"namespace", z.namespace,
		"identity", z.root.Environment().ZitiIdentity)
	return nil
}

func (z *Zrok) auth() runtime.ClientAuthInfoWriter {
	return httptransport.APIKeyAuth("X-TOKEN", "header", z.root.Environment().AccountToken)
}

// Publish creates a public zrok share bound to spec.Name, opens an overlay
// listener for it, and serves h there.
func (z *Zrok) Publish(ctx context.Context, spec Spec, h http.Handler) (*Publication, error) {
	// A second push to the same branch: the share this preview already has keeps serving, now
	// the new build. See swapHandler.
	if pub := z.reuse(spec, h); pub != nil {
		return pub, nil
	}

	// Otherwise whatever this preview had is replaced: a name that changed, or a share that
	// was never opened by this process. Do it before creating the new share so the name is free.
	//
	// Keyed by preview id, not by name. Name is the label, and two previews can
	// ask for one label if the name_template does not separate them — keyed by
	// name, this line would tear down a different pull request's live share.
	// The name collision itself is refused below, which is the correct answer
	// for zrok: names are unique per namespace, so the second preview cannot
	// have it and should be told so rather than quietly taking it.
	z.withdraw(spec.Key())

	superseded, release, err := z.claimName(spec)
	if err != nil {
		return nil, err
	}
	defer release()

	for _, id := range superseded {
		z.log.Info("replacing an earlier build's share of this name",
			"name", spec.Name, "superseded", id, "publication", spec.Key())
		z.withdraw(id)
	}

	req := &sdk.ShareRequest{
		ShareMode:      sdk.PublicShareMode,
		BackendMode:    sdk.ProxyBackendMode,
		Target:         stampTag(z.instance, spec.Key()),
		NameSelections: []sdk.NameSelection{{NamespaceToken: z.namespace, Name: spec.Name}},
		PermissionMode: sdk.ClosedPermissionMode,
		AccessGrants:   z.cfg.AccessGrants,
	}
	if z.cfg.Open {
		req.PermissionMode = sdk.OpenPermissionMode
	}
	if z.cfg.OauthProvider != "" {
		req.OauthProvider = z.cfg.OauthProvider
		req.OauthEmailAddressPatterns = z.cfg.OauthEmailDomains
		req.OauthRefreshInterval = 3 * time.Hour
	}

	// The name has to exist before a share can bind it. zrok v2 does not create
	// one implicitly for a named share — it answers 409 "error finding name … in
	// namespace" — so every preview needs its name registered first. Naming a
	// share is the whole point of name_template, so the alternative is ephemeral
	// shares whose hostname changes on every rebuild.
	spec.say("registering the zrok name %s", spec.Name)
	if err := z.ensureName(ctx, spec); err != nil {
		return nil, err
	}

	// Retried on a controller timeout, and this one is not free.
	//
	// The deadline is the SDK client's, so a timed-out create may well have succeeded on
	// the controller — in which case the retry creates a second share and the first is an
	// orphan holding nothing. That is recoverable: it carries this installation's stamp,
	// so the next startup's Reap collects it, and the newer share is the one
	// bound to the name. The alternative is what this replaced — a preview that built
	// successfully, has its artifacts on disk, and is not served because one HTTP request
	// was slow. A leaked share until the next restart is the cheaper failure.
	spec.say("creating the public share")
	shr, err := func() (*sdk.Share, error) {
		var out *sdk.Share
		err := z.retryTransientTo(ctx, spec.Progress, "create share "+spec.Name, func() error {
			return z.gatedCreate(ctx, spec, req, &out)
		})
		return out, err
	}()
	if err != nil {
		// A name held by a share we do not know about — left behind by a
		// previous process that died without cleaning up — is the one failure
		// worth retrying, because it is self-inflicted and recoverable. Not while
		// another publish or adopt of this preview holds the name: its share may be the
		// one holding it, created and not yet live.
		if z.sharedClaim(spec.Name) {
			z.log.Warn("not reclaiming a zrok name another publication of this preview is publishing",
				"name", spec.Name, "publication", spec.Key())
		} else if reaped := z.reapName(ctx, spec.Name); reaped {
			z.log.Warn("reclaimed orphaned zrok name and retrying", "name", spec.Name)
			reclaim := spec
			reclaim.ShareReason = ShareReasonReclaim
			err = z.gatedCreate(ctx, reclaim, req, &shr)
		}
		if err != nil {
			return nil, fmt.Errorf("creating zrok share %q in namespace %q: %w", spec.Name, z.namespace, err)
		}
	}

	// Retried, and retried *before* the share is deleted.
	//
	// Opening a listener is a second round trip to the controller and fails for the same reasons
	// creating the share does — a timeout, or the rate limit that a burst of publishes provokes.
	// Unretried, a share created successfully was then thrown away because the call after it was
	// refused for a reason that clears in seconds, and the build reported "did not publish".
	spec.say("opening the listener for share %s", shr.Token)
	listener, err := func() (net.Listener, error) {
		var out net.Listener
		err := z.retryTransientTo(ctx, spec.Progress, "open listener "+shr.Token, func() error {
			var attempt error
			out, attempt = sdk.NewListener(shr.Token, z.root)
			return attempt
		})
		return out, err
	}()
	if err != nil {
		// Every attempt failed. The share exists and nothing can serve it, so leaving it would
		// burn the name and confuse the next attempt.
		if delErr := sdk.DeleteShare(z.root, shr); delErr != nil {
			z.log.Error("failed to clean up share after listener error", "token", shr.Token, "error", delErr)
		}
		return nil, fmt.Errorf("opening zrok listener for share %s: %w", shr.Token, err)
	}

	site := newSwapHandler(h)
	srv := &http.Server{
		Handler:           site,
		ReadHeaderTimeout: 15 * time.Second,
	}
	go func() {
		if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			z.log.Error("preview server stopped", "name", spec.Name, "error", err)
		}
	}()

	entry := &zrokShare{
		token:     shr.Token,
		previewID: spec.PreviewID,
		name:      spec.Name,
		listener:  listener,
		server:    srv,
		site:      site,
	}
	z.mu.Lock()
	z.live[spec.Key()] = entry
	z.mu.Unlock()

	origin := ""
	if len(shr.FrontendEndpoints) > 0 {
		// The controller reports a bare hostname, not a URL. Without the scheme
		// every preview link in a pull request comment renders as a relative
		// path, so it resolves against github.com and 404s there.
		origin = shr.FrontendEndpoints[0]
		if !strings.HasPrefix(origin, "http://") && !strings.HasPrefix(origin, "https://") {
			origin = "https://" + origin
		}
	} else {
		// Should not happen for a public share, but a preview with no URL is
		// useless and silently returning "" would surface as a broken comment.
		if err := z.close(entry); err != nil {
			z.log.Error("cleanup after missing frontend endpoint failed", "error", err)
		}
		z.mu.Lock()
		delete(z.live, spec.Key())
		z.mu.Unlock()
		return nil, fmt.Errorf("zrok share %s returned no frontend endpoints", shr.Token)
	}

	url := JoinURL(origin, spec.BaseURL)
	z.mu.Lock()
	entry.url = url
	z.mu.Unlock()
	spec.say("published %s", url)
	z.log.Info("published preview",
		"preview", spec.PreviewID, "build", spec.BuildID,
		"name", spec.Name, "url", url, "token", shr.Token)

	return NewPublication(url, spec.Name, func() error {
		z.withdrawEntry(spec.Key(), entry)
		return nil
	}), nil
}

// claimName refuses spec.Name when a different preview holds it, and otherwise holds it for spec
// until the release it returns is called.
//
// A different preview holds a name when it is live under that name, or when its own Publish
// has claimed the name and not finished. The second case is why this is a reservation and not
// only a look at live. Publish registers the name and creates the share outside the lock, and
// the daemon serializes builds per preview, not per name. Two previews that render to one name
// would both pass a check of live and both create a share. The loser's create fails, its
// reapName deletes the winner's share, and the winner reports ready on a deleted share.
//
// It also returns the publications of this same preview that hold the name: earlier builds,
// which the newer build takes the name from (see expose.Collides). Publish withdraws them after
// this returns, because withdraw takes the lock itself.
func (z *Zrok) claimName(spec Spec) (superseded []string, release func(), err error) {
	key := spec.Key()
	taken := func(holder string) error {
		return fmt.Errorf("the name %q is already serving a different preview (%s); "+
			"two previews render to the same name under this name_template — "+
			"use \"{{.Repo.Owner}}-{{.Repo.Name}}-{{.Name}}\" to separate them",
			spec.Name, holder)
	}

	z.mu.Lock()
	defer z.mu.Unlock()
	for id, entry := range z.live {
		if entry.name != spec.Name || id == key {
			continue
		}
		if Collides(id, spec) {
			return nil, nil, taken(id)
		}
		superseded = append(superseded, id)
	}
	for holder := range z.reserving[spec.Name] {
		if Collides(holder, spec) {
			return nil, nil, taken(holder)
		}
	}

	if z.reserving == nil {
		z.reserving = map[string]map[string]int{}
	}
	holders := z.reserving[spec.Name]
	if holders == nil {
		holders = map[string]int{}
		z.reserving[spec.Name] = holders
	}
	holders[key]++
	return superseded, func() {
		z.mu.Lock()
		defer z.mu.Unlock()
		holders := z.reserving[spec.Name]
		if holders[key]--; holders[key] <= 0 {
			delete(holders, key)
		}
		if len(holders) == 0 {
			delete(z.reserving, spec.Name)
		}
	}, nil
}

// sharedClaim reports whether more than one publish or adopt holds name's reservation, that is,
// whether one besides the caller is running. Only the caller's own preview can be the other one;
// claimName refuses a different preview.
func (z *Zrok) sharedClaim(name string) bool {
	z.mu.Lock()
	defer z.mu.Unlock()
	n := 0
	for _, c := range z.reserving[name] {
		n += c
	}
	return n > 1
}

// nameBusy reports whether a publication in this process serves name or is publishing it.
func (z *Zrok) nameBusy(name string) bool {
	z.mu.Lock()
	defer z.mu.Unlock()
	if len(z.reserving[name]) > 0 {
		return true
	}
	for _, e := range z.live {
		if e.name == name {
			return true
		}
	}
	return false
}

// reuse points this preview's live share at h, when it has one under the same name and base URL,
// and returns the publication for it. Nil means there is nothing to reuse.
//
// The entry is copied rather than updated in place: the daemon closes the previous Publication
// after this returns, and withdrawEntry only tears down the entry it was given. A new entry makes
// that close a no-op while the share carries on.
func (z *Zrok) reuse(spec Spec, h http.Handler) *Publication {
	key := spec.Key()
	z.mu.Lock()
	old, ok := z.live[key]
	if !ok || old.site == nil || old.name != spec.Name || old.url == "" ||
		!strings.HasSuffix(old.url, JoinURL("", spec.BaseURL)) {
		z.mu.Unlock()
		return nil
	}
	entry := *old
	z.live[key] = &entry
	z.mu.Unlock()

	entry.site.h.Store(&h)
	spec.say("serving the new build on the existing share %s", entry.url)
	z.log.Info("published preview on its existing share",
		"preview", spec.PreviewID, "build", spec.BuildID, "name", spec.Name, "url", entry.url)
	return NewPublication(entry.url, spec.Name, func() error {
		z.withdrawEntry(key, &entry)
		return nil
	})
}

// gatedCreate creates one share when the share gate lets it, saying so in the build log while it
// waits: a queued share can sit for minutes, and the log must not read as a hang.
func (z *Zrok) gatedCreate(ctx context.Context, spec Spec, req *sdk.ShareRequest, out **sdk.Share) error {
	reason := spec.ShareReason
	if reason == "" {
		reason = ShareReasonPublish
	}
	gate := DefaultShareGate()
	if gate != nil {
		if st, err := gate.Status(0); err == nil && st.NextSlot.After(time.Now()) {
			spec.say("zrok share queued: %d of %d used in this window, next slot at %s",
				st.Used, st.Limit, st.NextSlot.UTC().Format(time.RFC3339))
		}
	}
	return gate.CreateShare(ctx, spec.Name, reason, func() error {
		var err error
		*out, err = sdk.CreateShare(z.root, req)
		return err
	})
}

// Adoptable lists the shares this installation may take over, keyed by publication key: the ones
// carrying its own stamp, and the unstamped ones an earlier release wrote. A share another
// installation stamped is never listed. The daemon adopts only the keys its database lists, so
// an unstamped share of another installation's preview is listed and left alone.
//
// One ListShares call, which is the same call Reap makes — so a startup that reaps and
// then adopts pays for two listings rather than one per candidate. Worth keeping them
// separate anyway: Reap decides what to delete and this decides what to keep, and
// merging them into one pass that does both is how a keep-set bug deletes live shares.
func (z *Zrok) Adoptable(ctx context.Context) (map[string]Adoptable, error) {
	client, err := z.root.Client()
	if err != nil {
		return nil, fmt.Errorf("building zrok client: %w", err)
	}

	envZID := z.root.Environment().ZitiIdentity
	prefix := listTargetFilter

	params := metadata.NewListSharesParamsWithContext(ctx)
	params.EnvZID = &envZID
	params.Target = &prefix

	resp, err := client.Metadata.ListShares(params, z.auth())
	if err != nil {
		return nil, fmt.Errorf("listing zrok shares: %w", err)
	}
	if resp.Payload == nil {
		return map[string]Adoptable{}, nil
	}

	out := make(map[string]Adoptable, len(resp.Payload.Shares))
	for _, shr := range resp.Payload.Shares {
		if shr == nil {
			continue
		}
		origin := ""
		if len(shr.FrontendEndpoints) > 0 {
			origin = shr.FrontendEndpoints[0]
		}
		offerAdoption(out, z.instance, shr.Target, shr.ShareToken, origin)
	}
	return out, nil
}

// offerAdoption adds one listed share to the adoption candidates, when it is one the
// installation `mine` may take over.
func offerAdoption(out map[string]Adoptable, mine, target, token, origin string) {
	instance, key, ours := parseTag(target)
	if !ours || (instance != "" && instance != mine) {
		return
	}
	// No endpoint, no adoption. The URL goes into a pull request comment, so a
	// reconstructed one — guessing the frontend's DNS suffix — is a link that
	// works until the day it does not.
	if origin == "" {
		return
	}
	if !strings.HasPrefix(origin, "http://") && !strings.HasPrefix(origin, "https://") {
		origin = "https://" + origin
	}
	unstamped := instance != mine
	// Two shares can carry one key, when a release that stamps republished a preview whose
	// unstamped share was still there. The stamped one is this installation's for certain.
	if have, clash := out[key]; clash && !have.Unstamped && unstamped {
		return
	}
	out[key] = Adoptable{Handle: token, Origin: origin, Unstamped: unstamped}
}

// Adopt binds an overlay listener to a share that already exists and serves h on it.
//
// Everything Publish does except the two controller calls: no name to register — the
// share already holds it — and no share to create. What is left is the listener and the
// HTTP server, which are the parts that genuinely died with the previous process.
func (z *Zrok) Adopt(ctx context.Context, spec Spec, a Adoptable, h http.Handler) (*Publication, error) {
	if a.Handle == "" || a.Origin == "" {
		return nil, fmt.Errorf("adopting %s: incomplete candidate", spec.Key())
	}

	// Same guard and reservation as Publish, for the same reason: two previews rendering to
	// one name must be refused rather than resolved, and adoption is not an exception — the
	// share being adopted holds the name either way. Two builds of one preview under one name
	// is not that case, and the newer one takes it. The reservation also tells a failed
	// publish's reapName that this share is about to be served.
	superseded, release, err := z.claimName(spec)
	if err != nil {
		return nil, err
	}
	defer release()

	for _, id := range superseded {
		z.withdraw(id)
	}

	// Retried for the same reasons as the one in Publish, and it matters more here: this runs
	// once per preview during startup recovery, so a rate limit provoked by the burst falls on
	// exactly the calls that are restoring the installation.
	listener, err := func() (net.Listener, error) {
		var out net.Listener
		err := z.retryTransient(ctx, "adopt listener "+a.Handle, func() error {
			var attempt error
			out, attempt = sdk.NewListener(a.Handle, z.root)
			return attempt
		})
		return out, err
	}()
	if err != nil {
		// Deliberately not deleted. Publish deletes a share it cannot serve because it
		// had just created it; this one predates the process and something else may yet
		// serve it. The caller falls back to Publish, which replaces it by name.
		return nil, fmt.Errorf("opening zrok listener for existing share %s: %w", a.Handle, err)
	}

	site := newSwapHandler(h)
	srv := &http.Server{
		Handler:           site,
		ReadHeaderTimeout: 15 * time.Second,
	}
	go func() {
		if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			z.log.Error("preview server stopped", "name", spec.Name, "error", err)
		}
	}()

	entry := &zrokShare{
		token:     a.Handle,
		previewID: spec.PreviewID,
		name:      spec.Name,
		listener:  listener,
		server:    srv,
		site:      site,
	}
	z.mu.Lock()
	z.live[spec.Key()] = entry
	z.mu.Unlock()

	url := JoinURL(a.Origin, spec.BaseURL)
	z.mu.Lock()
	entry.url = url
	z.mu.Unlock()
	z.log.Info("adopted preview",
		"preview", spec.PreviewID, "build", spec.BuildID,
		"name", spec.Name, "url", url, "token", a.Handle)

	return NewPublication(url, spec.Name, func() error {
		z.withdrawEntry(spec.Key(), entry)
		return nil
	}), nil
}

// withdraw tears down whatever publication currently holds this key.
func (z *Zrok) withdraw(key string) { z.withdrawEntry(key, nil) }

// withdrawEntry tears down a publication. If want is non-nil it must still be
// the live one, or nothing happens.
//
// The daemon replaces a preview by publishing the new one and then closing the
// old Publication, in that order. A close that deleted by key alone would tear
// down its own replacement — and here that means deleting the share on the
// zrok controller, so the preview would not merely 404, it would stop existing.
func (z *Zrok) withdrawEntry(key string, want *zrokShare) {
	z.mu.Lock()
	entry, ok := z.live[key]
	if ok && (want == nil || entry == want) {
		delete(z.live, key)
	} else {
		ok = false
	}
	z.mu.Unlock()
	if !ok {
		return
	}
	if err := z.close(entry); err != nil {
		z.log.Error("withdrawing preview", "publication", key, "error", err)
	}
}

// close stops serving a share and deletes it from the controller.
//
// It must never touch the *name* bound to the share. Three callers reach here and
// only one of them is a teardown: Publish's own withdraw on a rebuild, the
// Publication's Close when the daemon supersedes a build, and daemon shutdown. In
// two of the three the name is the reviewer's stable URL and has to survive — so
// releasing the name here would silently rehost every rebuilt preview while the
// pull request comment went on advertising the old address. That is worse than the
// leak it would fix, and much harder to notice.
//
// Releasing is therefore the daemon's decision, made once, in teardown, through
// ReleaseName. See NameReleaser.
func (z *Zrok) close(entry *zrokShare) error {
	err := z.stopServing(entry)
	if derr := sdk.DeleteShare(z.root, &sdk.Share{Token: entry.token}); derr != nil {
		err = errors.Join(err, fmt.Errorf("deleting share %s: %w", entry.token, derr))
	}
	return err
}

// stopServing closes a share's server and listener and leaves the share itself on the controller.
func (z *Zrok) stopServing(entry *zrokShare) error {
	var errs []error
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := entry.server.Shutdown(shutdownCtx); err != nil {
		errs = append(errs, fmt.Errorf("shutting down preview server: %w", err))
	}
	if err := entry.listener.Close(); err != nil {
		errs = append(errs, fmt.Errorf("closing overlay listener: %w", err))
	}
	return errors.Join(errs...)
}

// Reap deletes the shares this installation stamped whose publication keys are not in keep.
//
// Only its own stamp. The zrok environment can be shared — a second daemon enrolled from the
// same directory lists the same shares — and keep comes from one daemon's database, so a reap
// that took every tagged share for its own deleted every live preview of the other daemon. An
// unstamped share, from a release before the stamp, is not attributable and is never reaped
// here: it is adopted if the database lists its key, reclaimed by name if a publish needs the
// name, and otherwise left for `nfpreview shares` to show.
//
// At startup keep is the set of previews the database says should exist, and
// since no listener has been opened yet, every matching share found on the
// controller is dead weight from a previous process. Deleting them is not
// merely tidy: zrok accounts have share limits, and a daemon that leaks a share
// per restart eventually stops working.
func (z *Zrok) Reap(ctx context.Context, keep map[string]bool) error {
	client, err := z.root.Client()
	if err != nil {
		return fmt.Errorf("building zrok client: %w", err)
	}

	envZID := z.root.Environment().ZitiIdentity
	prefix := listTargetFilter

	params := metadata.NewListSharesParamsWithContext(ctx)
	params.EnvZID = &envZID
	params.Target = &prefix

	resp, err := client.Metadata.ListShares(params, z.auth())
	if err != nil {
		return fmt.Errorf("listing zrok shares: %w", err)
	}

	liveTokens := z.liveTokens()

	if resp.Payload == nil {
		return nil
	}

	// The doomed set, decided before anything is deleted.
	var doomed []string
	for _, shr := range resp.Payload.Shares {
		if shr == nil || liveTokens[shr.ShareToken] {
			continue
		}
		if !doomedShare(z.instance, shr.Target, keep) {
			continue
		}
		z.log.Info("reaping orphaned zrok share", "token", shr.ShareToken, "target", shr.Target)
		doomed = append(doomed, shr.ShareToken)
	}

	// Deleted concurrently, bounded.
	//
	// Serially this is the slowest thing the daemon does: each DeleteShare is a client
	// construction, a version check and the call itself — five to fifteen seconds against
	// the hosted controller — and startup does not finish, so no worker starts and no
	// queued build runs, until every one of them has returned. A handful of leftover
	// build shares would then cost minutes of a daemon that looks started and will not
	// build anything, which reads as a stuck queue.
	//
	// Safe to parallelise because each deletion is independent: a share token is only ever
	// in this list once, nothing here reads shared state after the list is built, and the
	// controller is the serialisation point. What is *not* safe is overlapping this with
	// the republish that follows — see the reap-before-republish rule in
	// docs/design/02-exposers.md — and that ordering is unchanged.
	//
	// Eight at a time: enough to turn minutes into seconds, few enough not to look like an
	// attack to a controller that rate-limits.
	const parallel = 8
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
		sem  = make(chan struct{}, parallel)
	)
	for _, token := range doomed {
		wg.Add(1)
		go func(token string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			// Retried, because a share this fails to delete is an orphan that survives
			// into the next run: its name stays bound, so the next publish under that
			// name has to reclaim it, and it counts against the account either way.
			// Deleting an already-deleted share is harmless, which is what makes the
			// retry safe here and delicate on the create path.
			var attempts int
			err := z.retryTransient(ctx, "unshare "+token, func() error {
				attempts++
				err := sdk.DeleteShare(z.root, &sdk.Share{Token: token})
				// A 404 on a retry means the attempt that timed out actually worked.
				//
				// The deadline is the client's, not the controller's, so a timed-out
				// delete has usually already happened, and the retry then sees the
				// controller's "unshareNotFound" for a deletion that already succeeded.
				// Treating that as a failure would turn a successful deletion into a
				// startup error. Only on a retry: a 404 on the *first* attempt means the
				// share was already gone when the reap listed it, which is worth knowing
				// about.
				if attempts > 1 && isNotFound(err) {
					return nil
				}
				return err
			})
			if err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("deleting orphaned share %s: %w", token, err))
				mu.Unlock()
			}
		}(token)
	}
	wg.Wait()
	return errors.Join(errs...)
}

// transient reports whether a zrok controller error is worth trying again.
//
// The hosted controller times a request out under load — `Post
// "https://api-v2.zrok.io/api/v2/share": context deadline exceeded` — and the SDK's
// CreateShare takes no context, so the deadline is its own HTTP client's and cannot be
// lengthened from here. Retrying is the only lever available.
//
// Matched on the message: the SDK returns these as a url.Error wrapping the client's
// deadline rather than a typed error. Unrecognised errors are not retried, so a
// permission failure or quota refusal fails once rather than three times.
func transient(err error) bool { return TransientZrok(err) }

// TransientZrok is the same test, exported for the tunnel commands.
//
// `webhook-only` and `dashboard-only` create shares of their own through the same SDK against the
// same controller. Without a retry, a controller that does not answer in time kills the process
// outright, leaving the share record behind so the frontend answers 502 for a backend that no
// longer exists.
//
// Exported rather than copied because "which failures are worth retrying" is a judgement that
// must not exist twice — a second copy is one that will not learn the next symptom.
func TransientZrok(err error) bool {
	if err == nil {
		return false
	}
	if RateLimitedZrok(err) {
		return true
	}
	msg := err.Error()
	for _, s := range []string{
		"context deadline exceeded",
		"Client.Timeout",
		"connection reset",
		"unexpected EOF",
		"TLS handshake timeout",
		"i/o timeout",
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// RateLimitedZrok recognises the controller refusing because too many state changes were asked
// for too quickly.
//
// A distinct test from the rest of TransientZrok because the right answer is a distinct wait.
// A timeout means the controller was busy for a moment and two seconds is enough; a rate limit
// means it is deliberately refusing and will keep refusing for as long as its window lasts, so
// retrying on the same schedule spends all three attempts inside the same refusal.
//
// It arrives two ways and both are matched. Creating a share reports the code directly, and
// opening the listener afterwards reports it as an authentication failure — `no apiSession,
// authentication attempt failed: ... SERVER_TOO_MANY_REQUESTS` — because the SDK could not
// establish a session to do the work. The second is the confusing one: nothing about it looks
// like a rate limit, and it reads as a credential problem.
//
// Publishing several previews at once is what reaches it. Each publication is a name
// registration, a share creation and a listener bind, so a restart or a queue draining with more
// than one worker issues them in a burst.
func RateLimitedZrok(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	// "(status 429)" is how the generated client renders a 429 it has no type for, which is what
	// creating a share gets: `[POST /share] share (status 429): {}`.
	return strings.Contains(msg, "SERVER_TOO_MANY_REQUESTS") ||
		strings.Contains(msg, "Too many requests to alter state") ||
		strings.Contains(msg, "(status 429)")
}

// RetryZrok runs fn, trying again while it fails transiently.
//
// The package-level form of Zrok.retryTransient, for callers that hold no Zrok — the two tunnel
// commands. Same backoff, same test, one implementation.
//
// ctx is honoured between attempts, so a shutdown does not sit through the wait.
func RetryZrok(ctx context.Context, log *slog.Logger, what string, fn func() error) error {
	return retryZrok(ctx, log, what, fn)
}

// retryZrok is the one implementation behind RetryZrok and Zrok.retryTransient.
//
// The schedule is chosen per attempt from the error in hand rather than fixed up front, because a
// call can fail one way and then the other: a timeout retried two seconds later can come back rate
// limited, and that attempt needs the longer wait rather than the one the first failure earned.
func retryZrok(ctx context.Context, log *slog.Logger, what string, fn func() error) error {
	return retryZrokTo(ctx, log, nil, what, fn)
}

// retryZrokTo is retryZrok with somewhere to narrate the waits.
//
// A backoff is the one thing here that takes long enough to be mistaken for a hang: a publish can
// sit for two and a half minutes while the controller refuses state changes, and from the build
// log it is indistinguishable from a build that stopped. progress is nil for every caller that has
// nowhere to say it.
func retryZrokTo(ctx context.Context, log *slog.Logger, progress io.Writer, what string, fn func() error) error {
	// Paced here rather than at each call site, because every state-altering call already comes
	// through this function — creating a share, opening a listener, registering a name, deleting
	// any of them. A pacer at the call sites would be a rule to remember at the next one.
	paced := func() error {
		paceZrok(ctx)
		return fn()
	}

	err := paced()
	for attempt := 1; ; attempt++ {
		if !TransientZrok(err) {
			return err
		}
		waits := zrokBackoff
		reason := "zrok call timed out, retrying"
		if RateLimitedZrok(err) {
			waits = zrokRateLimitBackoff
			reason = "zrok is rate limiting state changes, backing off"
		}
		if attempt > len(waits) {
			return err
		}
		wait := waits[attempt-1]
		if log != nil {
			log.Warn(reason, "call", what, "attempt", attempt, "in", wait, "error", err)
		}
		if progress != nil {
			fmt.Fprintf(progress, "$ %s (%s) — retrying in %s\n", reason, what, wait)
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(wait):
		}
		err = paced()
	}
}

// isNotFound recognises the controller's answer for a share that is not there.
//
// Matched on the rendered error for the same reason `transient` is: the SDK's
// DeleteShare returns the runtime's formatted "[DELETE /unshare][404] unshareNotFound"
// rather than a typed value that can be asserted on.
func isNotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "[404]")
}

// zrokBackoff is the wait before each retry. Three attempts, and the gaps are seconds
// rather than milliseconds: the failure being retried is a controller that did not
// answer in time, so retrying immediately asks the same overloaded thing the same
// question.
var zrokBackoff = []time.Duration{2 * time.Second, 6 * time.Second}

// zrokRateLimitBackoff is the wait when the controller is refusing state changes outright.
//
// Tens of seconds, and more attempts, because the refusal has a window and retrying inside it is
// refused again. The short schedule spent every attempt in the same window and reported the
// publish as failed — which for a build that succeeded means a preview with no URL and a comment
// that says so.
//
// The last wait is long enough to outlast a burst from a restart republishing several previews,
// which is when this is met.
var zrokRateLimitBackoff = []time.Duration{
	15 * time.Second,
	45 * time.Second,
	90 * time.Second,
}

// zrokMinInterval is the smallest gap between two state-altering calls to the controller.
//
// Backing off after a refusal is the cure. This is the prevention, and it is the half that
// matters: the controller limits *how fast state changes are asked for*, so the fix for hitting it
// is not to ask faster than that and then wait. Publishing one preview is three calls — register
// the name, create the share, open the listener — and there are two places that issue many at
// once: startup recovery, which republishes every preview, and more than one build worker
// finishing together.
//
// Process-wide rather than per-Zrok, because the limit is per account and a process holds one
// environment. The tunnel commands share it through RetryZrok for the same reason.
//
// The cost is bounded and small. One publish gains under a second; recovering seventeen shares
// gains about ten. Against that, a refused publish is a build that succeeded with no URL, and the
// backoff that recovers it costs fifteen seconds at best.
const zrokMinInterval = 250 * time.Millisecond

var (
	zrokPaceMu   sync.Mutex
	zrokLastCall time.Time
)

// paceZrok blocks until zrokMinInterval has passed since the previous state-altering call.
//
// The lock is held across the wait deliberately. Callers are meant to queue here: releasing it
// early would let every waiter compute the same deadline, sleep concurrently, and then issue
// together — which is the burst this exists to break up.
//
// A cancelled context shortens the wait and does not refuse the call. Deciding not to call at all
// belongs to the caller: `Publish` runs to completion on purpose once it has started, because a
// share created and then abandoned is a leak, and the retry loop already declines to try *again*
// after a cancellation.
func paceZrok(ctx context.Context) {
	zrokPaceMu.Lock()
	defer zrokPaceMu.Unlock()

	if wait := zrokMinInterval - time.Since(zrokLastCall); wait > 0 {
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
	zrokLastCall = time.Now()
}

// retryTransient runs fn, trying again while it fails in a way that looks like the
// controller rather than the request.
//
// ctx is honoured between attempts, so a shutdown does not sit through the backoff.
func (z *Zrok) retryTransient(ctx context.Context, what string, fn func() error) error {
	return retryZrokTo(ctx, z.log, nil, what, fn)
}

// retryTransientTo is retryTransient for the calls a publish makes, which have a build log to
// narrate their waits into.
func (z *Zrok) retryTransientTo(ctx context.Context, progress io.Writer, what string, fn func() error) error {
	return retryZrokTo(ctx, z.log, progress, what, fn)
}

// ensureName registers a name in the namespace, tolerating one that is already
// there.
//
// Idempotent by design rather than by check: asking whether the name exists and
// then creating it is a race against another publish, and the create is the
// cheaper of the two calls anyway. An "already exists" answer is the success
// case, so it is matched on rather than returned.
//
// The name outlives the share bound to it. That is what keeps a preview's URL
// stable across rebuilds and restarts — the same reason the webhook tunnel
// reserves its own name — and it means the account accumulates one name per
// preview name ever published. See the note on Withdraw.
func (z *Zrok) ensureName(ctx context.Context, spec Spec) error {
	name := spec.Name
	client, err := z.root.Client()
	if err != nil {
		return fmt.Errorf("building zrok client: %w", err)
	}

	params := share.NewCreateShareNameParamsWithContext(ctx)
	params.Body = share.CreateShareNameBody{Name: name, NamespaceToken: z.namespace}

	// The third state-altering call in a publish, after the name and the listener, and so the
	// third that a burst of publishes can have refused. Retried on the same schedule: an
	// unretried one turns a rate limit into a preview with no URL.
	//
	// existed and failedBefore decide whether the ledger gets the name; see noteName.
	existed, failedBefore := false, false
	err = z.retryTransientTo(ctx, spec.Progress, "register name "+name, func() error {
		_, attempt := client.Share.CreateShareName(params, z.auth())
		// An existing name is the success case and must not be retried — asking again would
		// spend the whole schedule on an answer that is already the one wanted.
		if isNameAlreadyExists(attempt) {
			existed = true
			return nil
		}
		if mayHideACreate(attempt) {
			failedBefore = true
		}
		return attempt
	})

	if err != nil {
		if isNameAlreadyExists(err) {
			z.log.Debug("zrok name already registered", "name", name, "namespace", z.namespace)
			z.noteName(name, false)
			return nil
		}
		if isNameQuotaExhausted(err) {
			// Logged here as well as returned, because the caller for a build share
			// swallows the error into a warning: a build with no URL of its own is not a
			// failed build. Without this line the account's limit is visible only as a
			// preview that quietly stopped getting per-build URLs.
			z.log.Error("zrok reserved-name quota is exhausted",
				"name", name, "namespace", z.namespace)
			return fmt.Errorf("registering zrok name %q: %w", name, ErrNameQuota)
		}
		if isNameRefused(err) {
			// ZrokAcceptableName applies the controller's own filter first, so this is a
			// controller whose filter has drifted from the one nfpreview builds with.
			z.log.Error("zrok refused a name that passed nfpreview's copy of its name filter",
				"name", name, "namespace", z.namespace)
		}
		return fmt.Errorf("registering zrok name %q in namespace %q: %w", name, z.namespace, err)
	}
	if existed {
		z.log.Debug("zrok name already registered", "name", name, "namespace", z.namespace)
		// An earlier attempt that failed for a reason other than the rate limit may have created
		// the name before its answer was lost, as a timed-out create can. Then the name may be
		// ours, and an unrecorded name of ours leaks for good. Recording a stranger's name costs
		// more only if the sweep later finds it unbound, and that needs a timeout on this exact
		// call first.
		z.noteName(name, failedBefore)
		return nil
	}
	z.log.Info("registered zrok name", "name", name, "namespace", z.namespace)
	z.noteName(name, true)
	return nil
}

// mayHideACreate reports whether a failed attempt to register a name may have registered it
// anyway, its answer lost. A rate limit is refused before the controller acts, so it cannot.
func mayHideACreate(err error) bool {
	return err != nil && !RateLimitedZrok(err)
}

// isNameAlreadyExists recognises the one conflict that means the name is present.
//
// Four situations answer 409 from POST /share/name and only one of them is the
// success case being looked for. Reading the controller, the discriminator is
// whether the response carries a payload:
//
//	empty      the name already exists                     <- success
//	non-empty  "names limit reached; cannot reserve additional names"
//	non-empty  "… is not a valid share name; failed profanity or DNS check"
//	non-empty  a stale-frontend-mapping conflict
//
// All four arrive as *share.CreateShareNameConflict, so matching the type alone would
// report a registered name to an account that has hit its reserved-name quota. The
// CreateShare that follows would then fail for a reason that never mentions quotas.
//
// One name per commit reaches a name limit far sooner than one per branch, so build
// shares make this failure mode likely rather than theoretical.
//
// It still cannot tell a name this account owns from one another account holds:
// nothing can, given the empty body. Treating both as success is safe because the
// CreateShare that follows binds the name and fails on its own if it is not ours.
func isNameAlreadyExists(err error) bool {
	var conflict *share.CreateShareNameConflict
	return errors.As(err, &conflict) && conflict.Payload == ""
}

// ErrNameQuota reports that the zrok account holds every reserved name it is allowed.
//
// A distinct sentinel because the operator's response is distinct. Every other publish
// failure is answered by retrying or fixing configuration, and this one is answered by
// releasing names or moving to an account without the limit — so anything reporting it
// has to say which of those it is, and the raw controller text does not.
//
// One name per commit reaches this far sooner than one per branch, so it is the ordinary
// consequence of retaining a URL per build rather than a rare account problem.
var ErrNameQuota = errors.New(
	"this zrok account holds the maximum number of reserved names, so no new preview URL " +
		"can be registered. Tear down previews for closed pull requests, lower " +
		"preview.keep_builds so fewer per-build URLs are retained, or use an exposer with " +
		"no name quota")

// isNameQuotaExhausted recognises the quota 409 among the four that share its type.
//
// Matched on the payload text because the controller offers nothing else: all four
// conflicts arrive as *share.CreateShareNameConflict and the status code is the same.
// A wording change upstream turns this back into an unrecognised publish failure, which
// is the safe direction — the publish still fails and still says so.
func isNameQuotaExhausted(err error) bool {
	var conflict *share.CreateShareNameConflict
	return errors.As(err, &conflict) && strings.Contains(string(conflict.Payload), "names limit reached")
}

// isNameRefused recognises the 409 for a name the controller will not register at all: one that
// fails its profanity filter or is not a DNS label. Matched on payload text, as
// isNameQuotaExhausted is.
func isNameRefused(err error) bool {
	var conflict *share.CreateShareNameConflict
	return errors.As(err, &conflict) && strings.Contains(string(conflict.Payload), "failed profanity or DNS check")
}

// ReleaseName gives up a reserved name, the other half of ensureName. Skipping it
// leaks one name per preview name ever published — one per branch, and one per
// commit once build shares exist.
//
// # Why this is not part of withdrawing a share
//
// A name deliberately outlives the share bound to it: that is what keeps a preview's
// URL stable across rebuilds and restarts, and every republish depends on it. So this
// is called from teardown, when the pull request is gone and the URL is never coming
// back — never from the withdraw that replaces a preview's share on a rebuild. See
// the comment on close.
//
// # Two steps, in this order, and the order is what makes it safe
//
// Clearing the reserved flag first is the load-bearing part. The controller's unshare
// already deletes any name bound to the share it is deleting whose reserved flag is
// false (controller/unshare.go, cleanupShareNameMappings) — createShareName hardcodes
// Reserved: true, and that one line is the whole leak. So a de-reserved name is
// something the platform will collect on its own.
//
// That makes this self-healing. Crash between de-reserving and withdrawing and the
// next startup's Reap deletes the share, and the name goes with it. An explicit
// delete that never runs leaks silently and forever.
//
// The DELETE that follows is the mop-up for a name with no live share to reap it: a
// preview whose share was already gone, or one restored after a restart whose
// publish failed. When a share *is* still bound the controller answers 409 and that
// is the expected, successful path — unshare will finish the job.
//
// Both orders therefore work, so callers may release before or after withdrawing. It
// is called before, so the flag is already clear if the withdraw is the thing that
// fails.
func (z *Zrok) ReleaseName(ctx context.Context, name string) error {
	if name == "" {
		return nil
	}

	client, err := z.root.Client()
	if err != nil {
		return fmt.Errorf("building zrok client: %w", err)
	}

	// Reserved is deliberately left at its zero value rather than written out: the
	// generated body tags it `omitempty`, so false is not serialized at all, and the
	// controller reads an absent flag as false. Setting it explicitly would be the
	// same request. Do not "fix" this by inventing a pointer field.
	upd := share.NewUpdateShareNameParamsWithContext(ctx)
	upd.Body = share.UpdateShareNameBody{Name: name, NamespaceToken: z.namespace}

	if _, err := client.Share.UpdateShareName(upd, z.auth()); err != nil {
		var gone *share.UpdateShareNameNotFound
		if errors.As(err, &gone) {
			// Already deleted, which is what was wanted. Treating it as a failure
			// would log one on every second teardown.
			z.log.Debug("zrok name was already gone", "name", name, "namespace", z.namespace)
			z.forgetName(name)
			return nil
		}
		return fmt.Errorf("de-reserving zrok name %q in namespace %q "+
			"(it stays counted against the account's name limit until it is): %w",
			name, z.namespace, err)
	}

	del := share.NewDeleteShareNameParamsWithContext(ctx)
	del.Body = share.DeleteShareNameBody{Name: name, NamespaceToken: z.namespace}

	if _, err := client.Share.DeleteShareName(del, z.auth()); err != nil {
		var bound *share.DeleteShareNameConflict
		if errors.As(err, &bound) {
			z.log.Debug("zrok name is no longer reserved and still has a share; "+
				"the controller deletes it when that share is withdrawn",
				"name", name, "namespace", z.namespace)
			return nil
		}
		var gone *share.DeleteShareNameNotFound
		if errors.As(err, &gone) {
			z.forgetName(name)
			return nil
		}
		return fmt.Errorf("deleting zrok name %q in namespace %q: %w", name, z.namespace, err)
	}

	z.log.Info("released zrok name", "name", name, "namespace", z.namespace)
	z.forgetName(name)
	return nil
}

// liveTokens is the set of share tokens this process is serving.
func (z *Zrok) liveTokens() map[string]bool {
	z.mu.Lock()
	defer z.mu.Unlock()
	tokens := make(map[string]bool, len(z.live))
	for _, entry := range z.live {
		tokens[entry.token] = true
	}
	return tokens
}

// reapName deletes any share currently bound to name that this installation stamped or that
// carries no stamp, and that this process is not serving. A share this process is about to
// serve is not in live yet, so Publish does not call this while another publication holds the
// name (see sharedClaim). It reports whether it deleted anything, so Publish knows a retry is
// worthwhile. A share another installation stamped is left alone: the name is theirs.
func (z *Zrok) reapName(ctx context.Context, name string) bool {
	client, err := z.root.Client()
	if err != nil {
		return false
	}

	envZID := z.root.Environment().ZitiIdentity
	prefix := listTargetFilter

	params := metadata.NewListSharesParamsWithContext(ctx)
	params.EnvZID = &envZID
	params.Target = &prefix

	resp, err := client.Metadata.ListShares(params, z.auth())
	if err != nil || resp.Payload == nil {
		return false
	}

	live := z.liveTokens()
	deleted := false
	for _, shr := range resp.Payload.Shares {
		if shr == nil || !reapNameTarget(z.instance, name, live, shr.ShareToken, shr.Target, shr.FrontendEndpoints) {
			continue
		}
		if err := sdk.DeleteShare(z.root, &sdk.Share{Token: shr.ShareToken}); err == nil {
			deleted = true
		}
	}
	return deleted
}

// reapNameTarget is reapName's decision for one listed share: it is bound to name, it is this
// installation's or unstamped, and this process is not serving it. The last test matters
// because a share this process serves is a live preview, never an orphan, even when a failed
// create sent reapName looking for one.
func reapNameTarget(mine, name string, live map[string]bool, token, target string, endpoints []string) bool {
	return !live[token] && reclaimable(mine, target) && endpointsMatchName(endpoints, name)
}

// endpointsMatchName reports whether any frontend endpoint is hosted at the
// given name — that is, whether the hostname's first label equals name.
func endpointsMatchName(endpoints []string, name string) bool {
	for _, ep := range endpoints {
		host := ep
		if i := strings.Index(host, "://"); i >= 0 {
			host = host[i+3:]
		}
		host, _, _ = strings.Cut(host, "/")
		label, _, _ := strings.Cut(host, ".")
		if strings.EqualFold(label, name) {
			return true
		}
	}
	return false
}

// Close tears down every live publication.
//
// It stops serving and leaves every share on the controller. The next start adopts them through
// Adoptable, so a restart costs no share creations; deleting them here made every restart create
// one share per preview at once, which is what ran the account into zrok's rate limit. A share
// the next start does not want is deleted by its Reap.
func (z *Zrok) Close() error {
	z.mu.Lock()
	entries := make([]*zrokShare, 0, len(z.live))
	for name, entry := range z.live {
		entries = append(entries, entry)
		delete(z.live, name)
	}
	z.mu.Unlock()

	var errs []error
	for _, entry := range entries {
		if err := z.stopServing(entry); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
