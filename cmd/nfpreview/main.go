// Command nfpreview (NetFoundry Preview) builds a preview site for every pull request and posts
// the resulting URL back to the pull request.
//
// It is a single binary with no runtime dependencies beyond git, a Node
// toolchain (or Docker), and whichever exposer is configured. Run
// `nfpreview serve` to start the daemon; the vault and doctor subcommands
// exist to make the first ten minutes of setup survivable.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/netfoundry/docpreview/internal/config"
	"github.com/netfoundry/docpreview/internal/daemon"
	"github.com/netfoundry/docpreview/internal/expose"
	"github.com/netfoundry/docpreview/internal/model"
	"github.com/netfoundry/docpreview/internal/pipeline"
	"github.com/netfoundry/docpreview/internal/scm"
	"github.com/netfoundry/docpreview/internal/scm/bitbucket"
	"github.com/netfoundry/docpreview/internal/scm/github"
	"github.com/netfoundry/docpreview/internal/scm/local"
	"github.com/netfoundry/docpreview/internal/store"
	"github.com/netfoundry/docpreview/internal/vault"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "nfpreview: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		usage()
		return errors.New("no command given")
	}

	switch args[0] {
	case "init":
		return cmdInit(args[1:])
	case "configure":
		return cmdConfigure(args[1:])
	case "preview":
		return cmdPreview(args[1:])
	case "sim":
		return cmdSim(args[1:])
	case "serve":
		return cmdServe(args[1:])
	case "doctor":
		return cmdDoctor(args[1:])
	case "webhook-only":
		return cmdWebhookOnly(args[1:])
	case "webhook-check":
		return cmdWebhookCheck(args[1:])
	case "dashboard-only":
		return cmdDashboardOnly(args[1:])
	case "shares":
		return cmdShares(args[1:])
	case "console":
		return cmdConsole(args[1:])
	case "settings":
		return cmdSettings(args[1:])
	case "zrok":
		return cmdZrok(args[1:])
	case "vault":
		return cmdVault(args[1:])
	case "version", "-v", "--version":
		fmt.Println(versionLine())
		return nil
	case "help", "-h", "--help":
		usage()
		return nil
	default:
		usage()
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `nfpreview (NetFoundry Preview): a preview site for every pull request

Usage:
  nfpreview init      [-advanced] [-yes] One question, then write a config
  nfpreview configure ziti               Provision an OpenZiti network and use it
  nfpreview preview [-build] <dir>       Publish one directory, no GitHub needed
  nfpreview sim     <subcommand>         Local git remotes that trigger builds
  nfpreview serve   [-config FILE]       Run the webhook daemon
  nfpreview doctor  [-config FILE]       Check the configuration and exit
  nfpreview shares  list [-json]         Audit the exposer account against the database
  nfpreview console <subcommand>         The password on the admin surface
  nfpreview settings <subcommand>        Settings the daemon keeps in its database
  nfpreview zrok    <subcommand>         Sign up for zrok and enrol this host
  nfpreview vault   <subcommand>         Manage stored credentials

Reaching a loopback daemon from the internet. All three take -zrok-name, never
-config, and each publishes one thing rather than the whole daemon:

  nfpreview webhook-only   -zrok-name N   Publish POST /webhook/* and nothing else
  nfpreview dashboard-only -zrok-name N   Publish the dashboard, read-only
  nfpreview webhook-check  [-config FILE] Send one signed ping and report the answer

Sharing the daemon itself would publish /api/secrets, whose write gate only asks
whether the daemon's own listeners are loopback — and they are.

Publish one directory, no source control at all:

  nfpreview init
  nfpreview preview -build ./www

Or previews that are reachable only through an OpenZiti tunneler, from nothing:

  ziti edge quickstart            # in another terminal, leave it running
  nfpreview configure ziti       # every object, both identities, the config
  nfpreview serve

Or feel the whole push-build-comment flow, still with no GitHub App:

  nfpreview sim init mydocs      # a bare repo whose pushes trigger builds
  nfpreview serve                # in another terminal
  git remote add preview <path>
  git push preview my-branch      # watch http://127.0.0.1:8471/pr

What is this exposer account actually holding?

  nfpreview shares list                  Every share, cross-referenced with the database
  nfpreview shares list -json            The same report, for a monitoring check

Read-only, and safe against a running daemon. An orphaned share and a recorded
preview whose share has gone are opposite problems; Reap, inside the daemon, is
the only thing that deletes either.

Every dashboard request needs a password. Everything but the previews,
the webhooks and the health endpoints asks for a login, including from loopback:

  nfpreview console password -role admin   Read a password from stdin and store its hash
  nfpreview console password -role viewer  The read-only password, for colleagues
  nfpreview console password -clear        Remove it
  nfpreview console oauth-domains D        Let a Google sign-in at domain D read it
  nfpreview console status                 What is set, and what this daemon listens on

The hash lives in the database rather than the vault, because the page that unlocks the
vault is behind this gate — a password inside it could not be checked in order to reach
the form that opens it.

Settings subcommands. These have a dashboard field each; the command is for scripts and
for a host whose dashboard is not reachable yet:

  nfpreview settings prefix              Print the installation's hostname prefix
  nfpreview settings prefix P            Publish previews as P-<name>, read at startup
  nfpreview settings prefix -clear       Back to bare preview names

zrok subcommands. The same things the zrok panel on /secrets does, for a host with no
browser on it — and "zrok use", which the daemon reads at startup:

  nfpreview zrok status                  Both environments, and which one is in use
  nfpreview zrok use system|project      Which one the daemon adopts; needs a restart
  nfpreview zrok invite <email>          Ask zrok to email a registration link
  nfpreview zrok register <link>         Turn that link into an account and enrol
  nfpreview zrok enable                  Enrol with an account token you already have
  nfpreview zrok disable -yes            Remove this host from the account
  nfpreview zrok access -zrok-home D T   Let the zrok environment in D dial share T, for good

There are two possible zrok environments and they are usually different accounts: the
machine's ~/.zrok2, which the zrok CLI uses, and this installation's own beside the
vault. Startup adopts the shares it still needs and deletes every other share it
recognises as its own, so a daemon on the wrong one deletes whatever else is using that
account. "zrok status" says which is which.

Vault subcommands:
  nfpreview vault keygen [-out FILE]     Mint a new master key
  nfpreview vault list   [-config FILE]  List stored secret names
  nfpreview vault set    <key> [-file F] Store a secret (from -file, or stdin)
  nfpreview vault delete <key>           Remove a secret
  nfpreview vault rekey  -generate -yes  Change the master key, keeping every secret

The master key comes from vault.key_source in the config — a file, or a command
that prints it — then $NFPREVIEW_MASTER_KEY, then a prompt on a terminal. With
none of the three the daemon starts locked and is unlocked from the dashboard.

  vault:
    key_source: "file:/etc/nfpreview/master.key"
    key_source: "exec:op read op://ops/nfpreview/master-key"

Mint one straight into a file, keeping it out of your shell history:

  nfpreview vault keygen -out /etc/nfpreview/master.key

Changing that key later keeps every secret. Stop the daemon first — a running one holds
the old key in memory and its next write would undo the change:

  nfpreview vault rekey -generate -yes
`)
}

func defaultConfigPath() string {
	if p := os.Getenv("NFPREVIEW_CONFIG"); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "nfpreview.yml"
	}
	return filepath.Join(home, ".nfpreview", "config.yml")
}

func newLogger(level string) *slog.Logger {
	return newLoggerTo(level, "")
}

// newLoggerTo builds the logger, optionally teeing it to a file.
//
// stderr alone means the daemon's own log is readable by whoever started the process and
// by nobody else — which is most of the time, since it is normally started in a terminal
// somebody has since closed. "Are there logs for this?" had no good answer.
//
// Both, not either. A file only would take the output away from the terminal it is being
// watched in, and this is the one process where somebody is often watching both.
//
// A failure to open the file is a warning on the logger that does work, not a refusal to
// start: a daemon that will not boot because it cannot write a log is worse than a daemon
// with no log.
func newLoggerTo(level, path string) *slog.Logger {
	lvl := slog.LevelInfo
	switch strings.ToLower(level) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	}

	var w io.Writer = os.Stderr
	var openErr, modeErr error
	if path != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			openErr = err
		} else if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640); err != nil {
			openErr = err
		} else {
			// The mode above only applies to a file this call created. A log from an earlier
			// release is 0644, and it holds remote addresses, usernames and build output.
			modeErr = closeToOthers(path)
			// Never closed, deliberately: it lives as long as the process, and closing it
			// on any path short of exit would leave the logger writing to a closed file.
			// Appended to rather than truncated, because the interesting content is
			// usually from before the restart that is being investigated.
			w = io.MultiWriter(os.Stderr, f)
		}
	}

	log := slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: lvl}))
	if openErr != nil {
		log.Warn("log_file could not be opened; logging to stderr only",
			"path", path, "error", openErr)
	}
	if modeErr != nil {
		log.Warn("log_file is readable by other users and could not be closed to them",
			"path", path, "error", modeErr)
	}
	return log
}

// wiring is everything a command needs after configuration is resolved.
type wiring struct {
	cfg     config.Server
	log     *slog.Logger
	store   *store.Store
	exposer expose.Exposer
	clients map[model.Platform]scm.Client

	// vault is opened on first use, not at startup. Opening it means producing
	// a master key, and a setup with the local exposer and no source-control
	// integration needs no secrets at all — demanding a passphrase to serve a
	// directory on loopback would be pure ceremony.
	vaultOnce sync.Once
	vaultRef  *vault.Vault
	vaultErr  error
	vaultPath string

	// unlockedMu guards unlocked, which is written once during cmdServe wiring
	// and read from request and build goroutines afterwards.
	unlockedMu sync.Mutex
	// unlocked returns a vault opened after startup, by the setup page. Nil when
	// nothing can unlock one — every command except serve.
	unlocked func() *vault.Vault
}

// setUnlockSource installs the runtime source of an unlocked vault.
func (w *wiring) setUnlockSource(f func() *vault.Vault) {
	w.unlockedMu.Lock()
	defer w.unlockedMu.Unlock()
	w.unlocked = f
}

// CurrentVault returns an open vault, preferring one unlocked at runtime.
//
// Vault caches its result — including its error — forever, which is right for a
// one-shot command and wrong for a daemon: a vault that was locked at boot must
// not still look locked here after somebody unlocks it from the dashboard. So
// the runtime source is consulted first, and the once-opened one is the
// fallback for every command that has no dashboard.
func (w *wiring) CurrentVault() (*vault.Vault, error) {
	w.unlockedMu.Lock()
	f := w.unlocked
	w.unlockedMu.Unlock()

	if f != nil {
		if v := f(); v != nil {
			return v, nil
		}
	}
	return w.Vault()
}

func (w *wiring) Close() {
	if w.exposer != nil {
		w.exposer.Close()
	}
	if w.store != nil {
		w.store.Close()
	}
}

// Vault opens the credential store, once.
func (w *wiring) Vault() (*vault.Vault, error) {
	w.vaultOnce.Do(func() {
		w.vaultRef, w.vaultErr = vault.OpenFrom(w.vaultPath, w.cfg.KeySource())
	})
	return w.vaultRef, w.vaultErr
}

// setup builds every component, in dependency order, failing on the first
// problem with a message that names the fix.
//
// Source-control integration is optional. An App ID of zero means "not wired up
// yet", which is the state everyone is in for their first ten minutes and the
// permanent state of anyone using Bitbucket. Refusing to start in that state
// would make `nfpreview preview` — the whole point of which is to try this
// before committing to a GitHub App — impossible to run.
func setup(configPath, logLevel string) (*wiring, error) {
	cfg, err := config.LoadServer(configPath)
	if err != nil {
		return nil, err
	}
	// Teed to a file when the config names one. After LoadServer, because the path comes
	// from the config — so a failure to parse the config still logs, to stderr.
	log := newLoggerTo(logLevel, cfg.LogFile)

	for _, dir := range []string{cfg.DataDir, cfg.WorkspacesDir(), cfg.ArtifactsDir()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("creating %s: %w", dir, err)
		}
	}

	// MkdirAll's mode is for a directory it creates and does nothing to one that exists, so a
	// data directory made by hand, or by a package under a loose umask, stays as open as it
	// was. It holds the database, with the password hashes in it, and the workspaces.
	if err := closeToOthers(cfg.DataDir); err != nil {
		log.Warn("the data directory is readable by other users and could not be closed to them",
			"dir", cfg.DataDir, "error", err)
	}

	st, err := store.Open(cfg.DatabasePath())
	if err == nil {
		// sqlite creates its files at the process umask, which is usually 0644.
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if err := closeToOthers(cfg.DatabasePath() + suffix); err != nil {
				log.Warn("the database is readable by other users and could not be closed to them",
					"file", cfg.DatabasePath()+suffix, "error", err)
			}
		}
	}
	if err != nil {
		return nil, err
	}

	w := &wiring{
		cfg:       cfg,
		log:       log,
		store:     st,
		clients:   map[model.Platform]scm.Client{},
		vaultPath: cfg.VaultPath(),
	}

	// Exposer settings the dashboard can change without rewriting the config file.
	//
	// Applied before the exposer is built, and to w.cfg as well, since everything downstream
	// reads that copy.
	if err := applyStoredExposerSettings(st, &cfg, log); err != nil {
		w.Close()
		return nil, err
	}
	w.cfg = cfg

	// Which zrok environment directory this process uses, decided before anything loads one.
	//
	// zrok's root directory is a process-wide global read by every LoadRoot, so this must happen
	// before buildExposer and can never happen again — see internal/expose/zrokenv.go. It runs
	// whatever the exposer is, because `shares list` and the enrolment endpoints load a root too,
	// on a daemon whose exposer is `local`.
	if err := applyZrokScope(st, cfg, log); err != nil {
		w.Close()
		return nil, err
	}
	installShareGate("daemon", log)

	w.exposer, err = buildExposer(w, cfg, log)
	if err != nil {
		w.Close()
		return nil, err
	}

	if cfg.GitHub.AppID != 0 {
		v, err := w.Vault()
		switch {
		case errors.Is(err, vault.ErrLocked):
			// A locked vault is not a configuration error, it is a daemon that
			// has not been unlocked yet — and the page that unlocks it is
			// served by this process, so failing here would make that page
			// unreachable and leave the terminal as the only way in.
			//
			// Start without a GitHub client. serve installs one the moment the
			// vault opens, and until then /webhook/github answers 501.
			log.Warn("github is configured but the vault is locked, so no GitHub client was built",
				"fix", "unlock the vault from the dashboard, or set vault.key_source",
				"key_source", cfg.KeySource().Describe(),
				"vault", w.vaultPath)
		case err != nil:
			w.Close()
			return nil, err
		default:
			gh, err := github.New(cfg.GitHub, v, log)
			if err != nil {
				w.Close()
				return nil, fmt.Errorf("configuring github: %w", err)
			}
			w.clients[model.PlatformGitHub] = gh
		}
	}

	// Bitbucket, on the same terms: a locked vault leaves the client unbuilt and
	// /webhook/bitbucket answering 501, and rewireBitbucket installs one at unlock.
	if cfg.Bitbucket.Enabled {
		v, err := w.Vault()
		switch {
		case errors.Is(err, vault.ErrLocked):
			log.Warn("bitbucket is configured but the vault is locked, so no Bitbucket client was built",
				"fix", "unlock the vault from the dashboard, or set vault.key_source",
				"key_source", cfg.KeySource().Describe(),
				"vault", w.vaultPath)
		case err != nil:
			w.Close()
			return nil, err
		default:
			bb, err := bitbucket.New(cfg.Bitbucket, v, log)
			if err != nil {
				// A warning, not a refusal to start, and the difference is
				// load-bearing: the webhook secret is *generated by this daemon* —
				// there is a Generate button on /secrets and an endpoint behind it —
				// so a daemon that will not boot without it cannot be used to create
				// it.
				//
				// The same shape as a locked vault, for the same reason. Until the
				// client exists /webhook/bitbucket answers 501, which is the truth,
				// and rewireBitbucket installs it the moment the keys are stored.
				log.Warn("bitbucket is enabled but its credentials are not complete yet",
					"reason", err,
					"fix", "generate the webhook secret on /secrets, then store the access token")
				break
			}
			// The per-project resolver, here as well as in rewireBitbucket.
			//
			// Without it here, the client built at startup can only ever see the
			// workspace-wide credential: on a daemon whose vault is already unlocked
			// (the normal case, with vault.key_source set), every per-project token
			// would be invisible, and Test credential would answer "no Bitbucket
			// credential for owner/repo" about a token sitting in the vault.
			w.clients[model.PlatformBitbucket] = bb.WithProjectCredentials(
				projectBitbucketCredentials(w))
		}
	}

	if cfg.Local.Enabled {
		lc, err := local.New(cfg.Local, st, log)
		if err != nil {
			w.Close()
			return nil, fmt.Errorf("configuring the local platform: %w", err)
		}
		w.clients[model.PlatformLocal] = lc
	}

	return w, nil
}

// hasSCM reports whether any source-control platform is configured.
//
// Configured, not built: an App ID with a locked vault has no client yet, but
// warning "no source control is configured" in that state would name the wrong
// problem — setup already logged the real one.
func (w *wiring) hasSCM() bool {
	return len(w.clients) > 0 || w.cfg.GitHub.AppID != 0 || w.cfg.Bitbucket.Enabled
}

// localOrigin is the scheme and authority the daemon answers on, for building
// preview URLs under the local exposer.
//
// The first TCP listener wins. A wildcard bind is rewritten to loopback,
// because "http://0.0.0.0:8471/" is not an address a browser can use — it means
// "every interface" to a listener and nothing at all to a client.
func localOrigin(cfg config.Server) string {
	for _, l := range cfg.Listeners {
		if l.TCP == "" {
			continue
		}
		host, port, err := net.SplitHostPort(l.TCP)
		if err != nil {
			continue
		}
		if host == "" || host == "0.0.0.0" || host == "::" {
			host = "127.0.0.1"
		}
		return "http://" + net.JoinHostPort(host, port)
	}
	return ""
}

// closeToOthers removes every permission on path for users who are neither its owner nor in its
// group. A path that does not exist is not an error.
//
// The group's access is left as it is: an installation may give operators group access to the
// data directory so the CLI works for them, and taking that away would break it. Nothing here
// applies on Windows, where these bits do not describe who can read a file.
func closeToOthers(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	// Lstat, and a link is left alone: chmod follows it, and what it points at is not ours to
	// change.
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	mode := fi.Mode().Perm()
	if mode&0o007 == 0 {
		return nil
	}
	return os.Chmod(path, mode&^0o007)
}

func buildExposer(w *wiring, cfg config.Server, log *slog.Logger) (expose.Exposer, error) {
	ex, err := newExposer(w, cfg, log)
	if err != nil {
		return nil, err
	}
	// Refused rather than run without one: an exposer with no installation id reaps by the bare
	// tag, which is what let one daemon delete another's live shares.
	if st, ok := ex.(interface{ SetInstance(string) }); ok {
		id, err := instanceID(context.Background(), w.store)
		if err != nil {
			if c, ok := ex.(io.Closer); ok {
				c.Close()
			}
			return nil, err
		}
		st.SetInstance(id)
	}
	return ex, nil
}

// instanceID returns this installation's id, generating and storing it on first use.
func instanceID(ctx context.Context, st *store.Store) (string, error) {
	if st == nil {
		return "", errors.New("no database to read the installation id from")
	}
	id, _, err := st.Setting(ctx, store.SettingInstanceID)
	if err != nil {
		return "", err
	}
	if expose.ValidInstanceID(id) {
		return id, nil
	}
	if id, err = expose.NewInstanceID(); err != nil {
		return "", fmt.Errorf("generating the installation id: %w", err)
	}
	if err := st.SetSetting(ctx, store.SettingInstanceID, id); err != nil {
		return "", fmt.Errorf("storing the installation id: %w", err)
	}
	return id, nil
}

func newExposer(w *wiring, cfg config.Server, log *slog.Logger) (expose.Exposer, error) {
	switch cfg.Exposer.Kind {
	case "local":
		// Previews are served from the daemon's own listener, so their URLs
		// need the address it answers on. A ziti-only listener has no such
		// address, and localOrigin returns "" — the comment then carries a
		// site-relative link, which is correct from a browser already on the
		// dashboard and useless from anywhere else. That is a property of
		// choosing the local exposer, not something to paper over.
		return expose.NewLocal(log, localOrigin(cfg)), nil
	case "zrok2":
		return expose.NewZrok(cfg.Exposer.Zrok, log)
	case "ziti":
		return expose.NewZiti(cfg.Exposer.Ziti, log)
	case "frontdoor":
		// A provider, not the token. Reading the vault here made a locked vault
		// fatal, and the page that unlocks it is served by this daemon — the
		// same boot-order trap the GitHub client was just lifted out of.
		return expose.NewFrontdoor(cfg.Exposer.Frontdoor, func() (vault.Secret, error) {
			v, err := w.CurrentVault()
			if err != nil {
				return vault.Secret{}, err
			}
			return v.MustGet(vault.KeyFrontdoorToken)
		}, log)
	default:
		return nil, fmt.Errorf("unknown exposer %q", cfg.Exposer.Kind)
	}
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	configPath := fs.String("config", defaultConfigPath(), "path to the server config file")
	logLevel := fs.String("log-level", "info", "debug, info, warn, or error")
	if err := fs.Parse(args); err != nil {
		return err
	}

	// Handed to the daemon so the dashboard can show it. The stamp lives in this package because
	// that is where -ldflags writes it, and the daemon cannot import its own command.
	daemon.SetBuildVersion(versionStamp())

	w, err := setup(*configPath, *logLevel)
	if err != nil {
		return err
	}
	defer w.Close()

	// A daemon nothing can reach looks healthy while being inert, but refusing to
	// start is worse: configuring GitHub means storing a private key and a webhook
	// secret from the dashboard, and refusing to boot until that is done would
	// leave the only route back to a terminal — the ceremony the page exists to
	// remove.
	//
	// So: start, and say plainly on the way up that nothing can arrive yet.
	if !w.hasSCM() {
		w.log.Warn("no source control is configured, so no webhooks can arrive",
			"fix", "add github.app_id, or set local.enabled for the git simulator",
			"config", *configPath)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Validate before binding a port. Discovering that the zrok environment is
	// not enabled after the first webhook arrives means a pull request comment
	// that never appears and no obvious place to look.
	if err := validate(ctx, w); err != nil {
		return err
	}

	secrets, err := buildSecrets(w)
	if err != nil {
		return err
	}

	// Probe once, at startup, and say so in the log either way. Which driver runs is
	// the difference between a pull request's build scripts executing in a container
	// and executing on this host, and an operator should be able to answer "which one
	// am I getting?" from the log rather than from a build.
	dockerOK, dockerWhy := pipeline.ProbeDocker(ctx)
	if dockerOK {
		w.log.Info("docker is available", "server_version", dockerWhy)
	} else {
		w.log.Warn("docker is not available, so no build can be isolated from this host",
			"reason", dockerWhy)
	}

	// No silent downgrade. Falling back to the local driver here would run branch
	// code on the host because a daemon failed to start, which is the one thing
	// build.allow_local_driver exists to make impossible — so builds fail instead,
	// with driverAllowed's message, and the operator decides.
	if !dockerOK && w.cfg.Build.Driver == config.DriverDocker {
		if w.cfg.Build.AllowLocalDriver {
			w.log.Warn("no docker, and the local driver is enabled; builds will run on this host",
				"fix", "start docker, or set build.driver: local to stop seeing this warning")
		} else {
			w.log.Error("no usable build driver: docker is unavailable and the local driver "+
				"is not enabled, so every build will fail",
				"fix", "start docker, or set build.allow_local_driver: true and accept that "+
					"pull request build scripts then run on this host")
		}
	}

	d := daemon.New(w.cfg, w.store, w.exposer, w.clients, w.log).WithBuildSecrets(secrets)

	// The setup page can change the vault while the daemon is serving, so it
	// gets a callback that re-derives everything read out of the vault at wiring
	// time: build.secrets and the redactor compiled from them, and the GitHub
	// client, which holds a parsed private key and the webhook secret.
	//
	// ingress is declared here rather than at its assignment because the
	// callback installs a client on it, and the callback has to exist before
	// NewIngress can be handed it.
	var admin *daemon.SecretsAdmin
	var ingress *daemon.Ingress
	admin = daemon.NewSecretsAdmin(w.cfg, w.log, func(changed string) {
		v := admin.Vault()
		if v == nil {
			return
		}
		next := map[string]string{}
		// Every shell-shaped key, injected under its own name. The same rule startup
		// uses, and it has to be the same rule: a token stored from the page would
		// otherwise apply only after a restart, which is the trap this whole callback
		// exists to avoid.
		for _, key := range v.Keys() {
			if !vault.IsBuildEnvKey(key) {
				continue
			}
			if s, err := v.Get(key); err == nil {
				next[key] = s.RevealString()
			}
		}
		for env, key := range w.cfg.Build.Secrets {
			s, err := v.Get(key)
			if err != nil {
				// A build secret that is configured but absent is a real
				// problem, and it already fails startup. At runtime the
				// operator is mid-setup, so log it and carry the rest rather
				// than taking the daemon down.
				w.log.Warn("build secret is not in the vault", "env", env, "key", key)
				continue
			}
			next[env] = s.RevealString()
		}
		d.SetBuildSecrets(next)
		rewireGitHub(w, d, ingress, v, changed)
		rewireBitbucket(w, d, ingress, v, changed)
		revalidateExposer(w, changed)
	})

	// From here on, anything that needs the vault sees the one the setup page
	// opened rather than the locked answer cached at boot.
	w.setUnlockSource(admin.Vault)

	// A project's own environment variables come out of the same vault, read at the
	// start of each build rather than cached here. That is deliberate: it needs no
	// entry in the rearm callback, and a token added from the projects page applies
	// to the next build — which is what the operator expects, since they are usually
	// looking at the build that just failed without it.
	d.SetProjectSecrets(func(platform, owner, repo string) map[string]string {
		v := admin.Vault()
		if v == nil {
			return nil
		}
		return v.RevealPrefix(vault.ProjectSecretPrefix(platform, owner, repo))
	})

	ingress = daemon.NewIngress(d, w.clients, w.store, w.log).
		WithSecrets(admin).
		WithProjects(daemon.NewProjectsAdmin(w.store, w.cfg, w.log).
			WithVault(admin.Vault).
			// So adding a project builds what is already open, instead of waiting for
			// somebody to push to a repository that was added precisely because nobody
			// had.
			WithScanner(d.ScanRepo).
			// So a build wedged on a slow registry can be stopped without restarting the
			// daemon, which was the only remedy.
			WithCanceller(d.CancelBuild).
			// Rebuilds the commit already on the row, which is what fixes a build that
			// failed for a reason outside the branch: a bad cache entry, a timeout, an
			// image since corrected.
			WithRebuilder(d.RebuildPreview).
			// So a pull request nobody wants a preview of can be removed and stay
			// removed. Without the ignore half, discovery finds it again on the next
			// delivery or the next scan and the removal looks like it did nothing.
			WithLinking(d.UnlinkPreview, d.LinkPR).
			// So a new project has a URL within a minute instead of waiting for somebody
			// to open a pull request. The preview of the default branch is permanent: no
			// comment to post, no pull request to close it, and the TTL reaper skips it.
			WithBrancher(d.BuildBranch).
			// So the setting that lets two installations share one exposer account can be
			// changed from the dashboard. Stored in the database, because config.yml is
			// hand-written and rewriting it would destroy its comments.
			WithNamePrefix(d.NamePrefix, d.SetNamePrefix).
			// So the form can state the command that will run, rather than leaving the
			// operator to resolve a preset against a server default against a file in
			// the repository and hope they got it right.
			WithPlanNamer(d.PreviewName).
			// So the form can grey out a driver that would fail rather than offering
			// it and letting the operator discover the refusal from a failed build.
			// So a pasted token can be checked before it is discovered wrong by a build
			// that clones for twenty seconds and then fails to authenticate.
			WithSCMChecker(d.CheckRepoCredential).
			WithDocker(dockerOK, dockerWhy)).
		// Signing up for zrok, enrolling this host, and choosing between the machine's zrok
		// environment and this installation's own. Wired whatever the exposer is: the usual
		// order is to install nfpreview, discover it needs a way onto the internet, and then
		// change exposer.kind — so a panel that only appeared once zrok was already configured
		// would only appear to people who no longer needed it.
		//
		// The vault accessor rather than the vault, for the reason every credential here is
		// deferred: it may be locked at startup, and enrolment still works when it is.
		WithZrok(daemon.NewZrokAdmin(w.cfg, w.store, w.log, func() (*vault.Vault, error) {
			if v := admin.Vault(); v != nil {
				return v, nil
			}
			return nil, vault.ErrLocked
		}).
			// So a pasted Frontdoor token can be checked against the tenant before it is
			// switched to, rather than discovered wrong by the first build that clones for
			// twenty seconds and then cannot publish. Built here because assembling an exposer
			// is wiring's job and the daemon package knows nothing about how one is made.
			WithExposerTester(func(ctx context.Context, kind string) error {
				probe := w.cfg
				probe.Exposer.Kind = kind
				ex, err := buildExposer(w, probe, w.log)
				if err != nil {
					return err
				}
				if c, ok := ex.(io.Closer); ok {
					defer c.Close()
				}
				return ex.Validate(ctx)
			}).
			// So a ziti identity can be enrolled from a pasted JWT, which was the last thing on
			// this panel that needed a second binary. The SDK does the same exchange
			// `ziti edge enroll` does.
			WithZitiEnroller(func(ctx context.Context, jwt, name string) (string, error) {
				return enrollZitiIdentity(ctx, w.cfg, jwt, name)
			}))

	// The login gate. The hashes live in the database rather than the vault, because the page
	// that unlocks the vault is behind this gate — so it is wired from the store and needs
	// nothing unlocked to work.
	if ingress, err = ingress.WithLogin(w.store); err != nil {
		return err
	}
	// Google sign-in, which grants viewer and never admin.
	//
	// A closure over the vault rather than the values, for the reason every other credential
	// here is deferred: the vault may be locked at startup and unlocked later without a
	// restart. A locked vault means the login page offers the password field alone.
	ingress = ingress.WithGoogleAuth(func() (string, string, bool) {
		v := admin.Vault()
		if v == nil {
			return "", "", false
		}
		id, err := v.Get(vault.KeyGoogleClientID)
		if err != nil {
			return "", "", false
		}
		secret, err := v.Get(vault.KeyGoogleClientSecret)
		if err != nil {
			return "", "", false
		}
		return id.RevealString(), secret.RevealString(), true
	})

	listeners, err := daemon.Open(w.cfg.Listeners, w.log)
	if err != nil {
		return err
	}
	defer listeners.Close()

	srv := &http.Server{
		Handler:           ingress.Handler(),
		ReadHeaderTimeout: 10 * time.Second,

		// Hand the signal context to every request, so cancelling it unblocks
		// handlers that are deliberately long-lived.
		//
		// Shutdown waits for in-flight requests and does not cancel their
		// contexts. The server-sent-events handlers block until their client
		// disconnects, and the dashboard opens two of them the moment it loads
		// — so without this, one open browser tab makes every Ctrl-C sit for
		// the full 30-second shutdown timeout and then log a failure.
		BaseContext: func(net.Listener) context.Context { return ctx },

		// Who dialed, for a request that arrived over an OpenZiti listener.
		//
		// It marks the request as arriving over the overlay, a private path on which an admin
		// session is honoured. ConnContext is the only hook that sees the connection.
		ConnContext: daemon.ConnContext,
	}

	// One http.Server, several listeners, one goroutine each. Serve returns as
	// soon as its listener fails, and a failure on any one of them is fatal:
	// the remaining listeners would keep the process looking healthy while the
	// address someone is actually pointed at has gone away. Buffered by the
	// number of listeners so that a goroutine losing the race to report still
	// exits rather than blocking forever on send.
	errCh := make(chan error, len(listeners.Net))
	for i, ln := range listeners.Net {
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("%s: %w", listeners.Descriptions[i], err)
			}
		}()
	}
	w.log.Info("listening", "listeners", strings.Join(listeners.Descriptions, ", "),
		"exposer", w.exposer.Kind())

	daemonErr := make(chan error, 1)
	go func() { daemonErr <- d.Run(ctx) }()

	select {
	case err := <-errCh:
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
		w.log.Info("shutting down")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		w.log.Error("shutting down http server", "error", err)
	}
	return <-daemonErr
}

// rewireGitHub builds a GitHub client from the vault and installs it on the
// running daemon and ingress.
//
// This is the answer to the boot order. github.New reads the App private key and
// the webhook secret out of the vault, so a daemon started with a locked vault
// has no GitHub client — and the page that unlocks the vault is served by that
// daemon. So the client is built here instead, after the fact, whenever the
// vault gains or changes something it depends on.
//
// changed is the key that moved, empty when the vault was just unlocked. Both
// credentials are read at construction, so either one changing means rebuilding:
// a rotated webhook secret that left the old client in place would reject every
// delivery, and a rotated private key would fail every API call.
//
// A rebuild drops the cached installation token. That is the point — the token
// was minted by the key being replaced.
func rewireGitHub(w *wiring, d *daemon.Daemon, ingress *daemon.Ingress, v *vault.Vault, changed string) {
	if w.cfg.GitHub.AppID == 0 {
		return
	}
	switch changed {
	case "", vault.KeyGitHubPrivateKey, vault.KeyGitHubWebhookSec:
	default:
		return
	}

	gh, err := github.New(w.cfg.GitHub, v, w.log)
	if err != nil {
		// Not an error. Storing one of the two credentials and not yet the other
		// is the normal middle of setup, and this fires on the first of the two
		// every time. The page shows which are still missing.
		w.log.Info("github client not built yet", "reason", err)
		return
	}

	d.SetClient(model.PlatformGitHub, gh)
	ingress.SetClient(model.PlatformGitHub, gh)
	w.log.Info("github client installed", "app", w.cfg.GitHub.AppID)
}

// rewireBitbucket installs the Bitbucket client, on the same terms as GitHub's.
//
// Deferred construction rather than wiring, for the reason the whole rearm mechanism
// exists: the vault may be locked at startup, and the page that unlocks it is served
// by this daemon. Until a client exists, /webhook/bitbucket answers 501 — which is
// the truth, since nothing could verify a signature.
//
// One shape difference from GitHub: which vault keys matter depends on the auth mode,
// so the filter has to know the mode. Rebuilding on a key belonging to the *other*
// mode would discard a working client because an unrelated credential was stored.
func rewireBitbucket(w *wiring, d *daemon.Daemon, ingress *daemon.Ingress, v *vault.Vault, changed string) {
	if !w.cfg.Bitbucket.Enabled {
		return
	}

	interesting := map[string]bool{"": true, vault.KeyBitbucketHookSec: true}
	if w.cfg.Bitbucket.Auth == config.BitbucketAuthAPIToken {
		interesting[vault.KeyBitbucketEmail] = true
		interesting[vault.KeyBitbucketAPIToken] = true
	} else {
		interesting[vault.KeyBitbucketAccessToken] = true
	}
	if !interesting[changed] {
		return
	}

	bb, err := bitbucket.New(w.cfg.Bitbucket, v, w.log)
	if err != nil {
		// Storing one credential and not yet the other is the normal middle of setup,
		// and this fires on the first of them every time. The page shows what is still
		// missing.
		w.log.Info("bitbucket client not built yet", "reason", err)
		return
	}
	bb = bb.WithProjectCredentials(projectBitbucketCredentials(w))

	d.SetClient(model.PlatformBitbucket, bb)
	ingress.SetClient(model.PlatformBitbucket, bb)
	w.log.Info("bitbucket client installed", "auth", w.cfg.Bitbucket.Auth)
}

// projectBitbucketCredentials resolves one repository's own Bitbucket credential.
//
// A resolver rather than a map captured at construction, for the same three reasons
// Daemon.SetProjectSecrets is one: the vault may be locked when the client is built, a
// token added from the projects page has to apply to the next delivery without a restart,
// and the answer differs per repository.
//
// CurrentVault, not the cached Vault: the latter caches its error forever, which is right
// for a one-shot command and wrong for a daemon whose vault is unlocked from a web page
// after startup.
func projectBitbucketCredentials(w *wiring) func(owner, repo string) bitbucket.ProjectCredential {
	return func(owner, repo string) bitbucket.ProjectCredential {
		v, err := w.CurrentVault()
		if err != nil || v == nil {
			return bitbucket.ProjectCredential{}
		}
		get := func(name string) string {
			s, err := v.Get(vault.ProjectSCMKey(string(model.PlatformBitbucket), owner, repo, name))
			if err != nil {
				return ""
			}
			return s.RevealString()
		}
		return bitbucket.ProjectCredential{
			AccessToken: get(vault.SCMAccessToken),
			Email:       get(vault.SCMEmail),
			APIToken:    get(vault.SCMAPIToken),
		}
	}
}

// revalidateExposer re-runs the exposer's startup check after the vault changes.
//
// Startup downgrades a locked-vault validation failure to a warning, which means
// nothing has yet confirmed that the frontdoor gateway accepts this token. This
// is where that gets confirmed — at unlock, or when the token itself is stored.
//
// Advisory: it logs and returns. The alternative is taking a serving daemon down
// because a credential the operator is in the middle of typing is not right yet,
// and a publish that needs the token will report its own failure anyway.
func revalidateExposer(w *wiring, changed string) {
	switch changed {
	case "", vault.KeyFrontdoorToken:
	default:
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := w.exposer.Validate(ctx); err != nil {
		w.log.Warn("the exposer still does not validate", "exposer", w.exposer.Kind(), "error", err)
		return
	}
	w.log.Info("exposer validated after unlock", "exposer", w.exposer.Kind())
}

// validate runs every component's startup check.
//
// A check that cannot run because the vault is locked is not a failure. The
// frontdoor exposer authenticates with a token from the vault, so validating it
// on a locked daemon asks a question that has no answer yet — and failing here
// is the same trap as building the GitHub client during wiring: it hides the page
// that unlocks the vault behind a daemon that will not start. serve revalidates
// after unlock; see revalidateExposer.
func validate(ctx context.Context, w *wiring) error {
	if err := w.exposer.Validate(ctx); err != nil {
		if errors.Is(err, vault.ErrLocked) {
			w.log.Warn("the exposer could not be validated because the vault is locked",
				"exposer", w.exposer.Kind(),
				"fix", "unlock the vault from the dashboard, or set vault.key_source")
		} else {
			return fmt.Errorf("exposer %s: %w", w.exposer.Kind(), err)
		}
	}
	if gh, ok := w.clients[model.PlatformGitHub].(*github.Client); ok {
		if err := gh.Validate(ctx); err != nil {
			return err
		}
	}
	if lc, ok := w.clients[model.PlatformLocal].(*local.Client); ok {
		if err := lc.Validate(ctx); err != nil {
			return err
		}
	}
	return nil
}

func cmdDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	configPath := fs.String("config", defaultConfigPath(), "path to the server config file")
	if err := fs.Parse(args); err != nil {
		return err
	}

	fmt.Printf("config:  %s\n", *configPath)

	w, err := setup(*configPath, "info")
	if err != nil {
		return err
	}
	defer w.Close()

	fmt.Printf("data:    %s\n", w.cfg.DataDir)
	// `w.cfg` already carries the stored overrides — setup applies them before anything reads
	// the exposer — so this is what the daemon will actually use. Where that came from is worth
	// saying: an operator comparing this line against config.yml and finding them different
	// should not have to discover the settings table to explain it.
	from := ""
	if stored, _, err := w.store.Setting(context.Background(), store.SettingExposerKind); err == nil {
		if stored = strings.TrimSpace(stored); stored != "" {
			from = " (selected on the dashboard, not from the config file)"
		}
	}
	fmt.Printf("exposer: %s%s\n", w.cfg.Exposer.Kind, from)
	fmt.Printf("driver:  %s\n", w.cfg.Build.Driver)

	// Only when it is off, and only because the symptom points nowhere near it: previews
	// accumulate, the exposer's name quota fills, and new previews stop getting URLs while
	// every existing one keeps working. `doctor` is what somebody runs at that point.
	if !w.cfg.Preview.TeardownOnClose {
		fmt.Printf("cleanup: OFF — merged pull requests keep their previews, and each holds " +
			"reserved names against the exposer's quota. Set preview.teardown_on_close: true\n")
	}

	for i, l := range w.cfg.Listeners {
		label := "listen: "
		if i > 0 {
			label = "        "
		}
		fmt.Printf("%s %s\n", label, l.Describe())
		if l.Ziti != nil && len(l.Ziti.AdminIdentities) > 0 {
			fmt.Printf("         admin_identities is set but grants nothing; remove it\n")
		}
	}

	// Report the vault only if something needed it. Opening it here purely to
	// count the keys would prompt for a passphrase during a health check that
	// otherwise requires no secrets.
	if v, err := w.Vault(); err == nil {
		fmt.Printf("vault:   %s (%d secrets)\n", w.cfg.VaultPath(), len(v.Keys()))
	}

	// Whether a restart needs a person is the thing an operator most wants to
	// know and cannot see from anywhere else.
	if src := w.cfg.KeySource(); src.IsZero() {
		fmt.Printf("key:     none — the daemon starts locked and is unlocked from the dashboard\n")
	} else {
		fmt.Printf("key:     %s\n", src.Describe())
	}

	// Which passwords open the dashboard. Every dashboard request needs one, so with none set
	// the dashboard is closed to everyone.
	ctx := context.Background()
	admin, adminErr := daemon.ConsolePasswordSet(ctx, w.store, daemon.RoleAdmin)
	viewer, viewerErr := daemon.ConsolePasswordSet(ctx, w.store, daemon.RoleViewer)
	if adminErr == nil && viewerErr == nil {
		switch {
		case viewer && admin:
			fmt.Printf("login:   required — either password reaches the dashboard\n")
		case viewer:
			fmt.Printf("login:   required — the viewer password reaches the dashboard; " +
				"no admin password, so nothing can be changed from it\n")
		case admin:
			fmt.Printf("login:   required — only the admin password reaches the dashboard\n")
		default:
			fmt.Printf("login:   no password set, so the dashboard is closed to everyone " +
				"(nfpreview console password -role admin)\n")
		}
	}

	// Read from the config rather than from w.clients. With app_id set and the
	// vault locked there is no client, and reporting "none — set github.app_id"
	// to somebody who has set github.app_id sends them to fix the wrong thing.
	switch {
	case !w.hasSCM():
		fmt.Printf("scm:     none — set local.enabled or github.app_id to receive webhooks\n")
	default:
		var names []string
		if w.cfg.GitHub.AppID != 0 {
			state := ""
			if _, ok := w.clients[model.PlatformGitHub]; !ok {
				state = ", not wired up: the vault is locked"
			}
			names = append(names, fmt.Sprintf("github (app %d%s)", w.cfg.GitHub.AppID, state))
		}
		if w.cfg.Bitbucket.Enabled {
			// The auth mode is reported either way, because which vault key holds the
			// credential depends on it and an operator debugging a 401 needs to know
			// which one the daemon is actually reading.
			state := ""
			if _, ok := w.clients[model.PlatformBitbucket]; !ok {
				state = ", not wired up: the vault is locked"
			}
			names = append(names, fmt.Sprintf("bitbucket (%s%s)", w.cfg.Bitbucket.Auth, state))
		}
		if w.cfg.Local.Enabled {
			names = append(names, fmt.Sprintf("local (%s)", w.cfg.Local.ReposDir))
		}
		fmt.Printf("scm:     %s\n", strings.Join(names, ", "))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	if err := validate(ctx, w); err != nil {
		return err
	}
	if err := checkZitiListeners(w); err != nil {
		return err
	}
	fmt.Println("\nall checks passed")
	return nil
}

// checkZitiListeners proves each overlay listener can be bound, then lets it go.
//
// Worth the round trip because the two ways it fails — an identity that will
// not authenticate, and a service with no Bind policy naming it — are both
// invisible from the config file and both present at runtime as a dashboard
// that simply cannot be reached.
//
// TCP listeners are deliberately not bound. A port already in use is the
// expected state when the daemon is running, and failing a health check for
// that would be actively misleading. The overlay bind has the opposite
// problem — it will succeed against a running daemon and briefly create a
// second terminator — so doctor closes it immediately.
func checkZitiListeners(w *wiring) error {
	for i, l := range w.cfg.Listeners {
		if l.Ziti == nil {
			continue
		}
		open, err := daemon.Open([]config.Listener{l}, w.log)
		if err != nil {
			return fmt.Errorf("listeners[%d]: %w", i, err)
		}
		open.Close()
		fmt.Printf("bind:    %s ok\n", l.Describe())
	}
	return nil
}

func cmdVault(args []string) error {
	if len(args) == 0 {
		usage()
		return errors.New("vault: no subcommand")
	}

	switch args[0] {
	case "keygen":
		return cmdVaultKeygen(args[1:])

	case "rekey":
		return cmdVaultRekey(args[1:])

	case "list":
		fs := flag.NewFlagSet("vault list", flag.ExitOnError)
		configPath := fs.String("config", defaultConfigPath(), "path to the server config file")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		v, err := openVault(*configPath)
		if err != nil {
			return err
		}
		keys := v.Keys()
		if len(keys) == 0 {
			fmt.Println("(vault is empty)")
			return nil
		}
		for _, k := range keys {
			fmt.Println(k)
		}
		return nil

	case "set":
		if len(args) < 2 {
			return errors.New("vault set: no key given")
		}
		key := args[1]
		fs := flag.NewFlagSet("vault set", flag.ExitOnError)
		configPath := fs.String("config", defaultConfigPath(), "path to the server config file")
		file := fs.String("file", "", "read the value from this file instead of stdin")
		if err := fs.Parse(hoistFlags(fs, args[2:])); err != nil {
			return err
		}

		var value []byte
		var err error
		if *file != "" {
			value, err = os.ReadFile(*file)
			if err != nil {
				return fmt.Errorf("reading %s: %w", *file, err)
			}
		} else {
			value, err = readStdin()
			if err != nil {
				return err
			}
		}
		// Trailing newlines are what a shell adds, not what the credential is.
		// A PEM key keeps its internal newlines; a token loses the one the
		// terminal appended.
		value = trimTrailingNewline(value)
		if len(value) == 0 {
			return fmt.Errorf("refusing to store an empty value for %s", key)
		}

		v, err := openVault(*configPath)
		if err != nil {
			return err
		}
		if err := v.Set(key, vault.NewSecret(value)); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "stored %s (%d bytes)\n", key, len(value))
		return nil

	case "delete":
		if len(args) < 2 {
			return errors.New("vault delete: no key given")
		}
		key := args[1]
		fs := flag.NewFlagSet("vault delete", flag.ExitOnError)
		configPath := fs.String("config", defaultConfigPath(), "path to the server config file")
		if err := fs.Parse(hoistFlags(fs, args[2:])); err != nil {
			return err
		}
		v, err := openVault(*configPath)
		if err != nil {
			return err
		}
		if err := v.Delete(key); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "deleted %s\n", key)
		return nil

	default:
		usage()
		return fmt.Errorf("unknown vault subcommand %q", args[0])
	}
}

// cmdVaultKeygen mints a vault master key.
//
// Three output shapes, because there are three things people do with a fresh
// key. All three keep it out of shell history.
//
// With -out, it is written to a file at 0600 and never printed. This is the
// shape that pairs with vault.key_source, and therefore the shape that lets the
// daemon come back from a reboot without a person.
//
// Bare, the key goes to stdout and the guidance to stderr, so it can be piped
// straight into a password manager without capturing the prose. Pair with
// key_source: "exec:..." to read it back out of that manager at startup.
//
// With -shell, stdout is a single assignment statement in the shell's own
// syntax, so it can be evaluated directly:
//
//	nfpreview vault keygen -shell | Invoke-Expression      # PowerShell
//	eval "$(nfpreview vault keygen -shell)"                # sh
//
// That form is not merely less typing. Copy-pasting an assignment puts the key
// itself into shell history; piping puts only the pipeline there. It sets
// $NFPREVIEW_MASTER_KEY, which still works and is the least preferred of the
// three — see vault.MasterKeyEnv.
func cmdVaultKeygen(args []string) error {
	fs := flag.NewFlagSet("vault keygen", flag.ExitOnError)
	shellFlag := fs.String("shell", "",
		"emit a shell assignment instead of a bare key: auto, powershell, sh, fish, or cmd")
	out := fs.String("out", "",
		"write the key to this file, for vault.key_source, instead of printing it")
	quiet := fs.Bool("quiet", false, "suppress the explanatory output on stderr")
	if err := fs.Parse(normalizeShellFlag(args)); err != nil {
		return err
	}
	if *out != "" && isFlagSet(fs, "shell") {
		return errors.New("vault keygen: -out and -shell do the same job two ways; pick one")
	}

	key, err := vault.GenerateIdentity()
	if err != nil {
		return err
	}

	if *out != "" {
		return writeKeyFile(*out, key, *quiet)
	}

	// The flag was not given at all: keep the pipe-to-a-password-manager shape.
	if !isFlagSet(fs, "shell") {
		if !*quiet {
			fmt.Fprintf(os.Stderr,
				"Store this somewhere safe. It is the only thing that can decrypt the vault,\n"+
					"and it is not saved anywhere by this command.\n\n"+
					"  PowerShell:  %s\n"+
					"  sh:          %s\n\n"+
					"Or skip the copy-paste entirely:\n\n"+
					"  PowerShell:  %s\n"+
					"  sh:          %s\n\n",
				exportStatement(shellPowerShell, vault.MasterKeyEnv, "<key>"),
				exportStatement(shellPosix, vault.MasterKeyEnv, "<key>"),
				evalHint(shellPowerShell, "nfpreview vault keygen -shell"),
				evalHint(shellPosix, "nfpreview vault keygen -shell"))
		}
		fmt.Println(key)
		return nil
	}

	kind, err := parseShell(*shellFlag)
	if err != nil {
		return err
	}

	// stdout carries the statement and nothing else, because everything on it
	// is about to be executed by a shell.
	fmt.Println(exportStatement(kind, vault.MasterKeyEnv, key))

	if !*quiet {
		fmt.Fprintf(os.Stderr,
			"Set %s for this session only (%s syntax).\n"+
				"Nothing was written to disk. Save the key in a password manager now —\n"+
				"it is the only thing that can decrypt the vault, and it is gone when this shell exits.\n\n"+
				"To see the key itself:  nfpreview vault keygen\n",
			vault.MasterKeyEnv, kind)
	}
	return nil
}

// writeKeyFile writes a freshly minted master key to path for vault.key_source.
//
// The key never appears on stdout, in a clipboard, or in a shell history — which
// is the point, and the reason this is a flag rather than `keygen > file`: a
// redirect leaves the key in the scrollback of any shell that echoes, and gives
// the file whatever umask happens to be in force.
//
// Refusing to overwrite is not politeness. The existing file may be the only
// copy of the key to a vault full of credentials, and clobbering it destroys
// every secret in that vault with no error and nothing to restore from.
func writeKeyFile(path, key string, quiet bool) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	// The mode, the atomicity and the refusal to clobber all live in internal/vault, beside the code
	// that reads a key file back and decides what it will accept. What belongs here is which of the
	// two writes this is: creating a key is a refusal to overwrite, and replacing one — after the
	// vault has been re-encrypted to it — is not.
	if err := vault.CreateKeyFile(abs, key); err != nil {
		return err
	}

	if !quiet {
		fmt.Fprintf(os.Stderr,
			"Wrote a new master key to %s (mode 0600).\n\n"+
				"Point the daemon at it:\n\n"+
				"  vault:\n"+
				"    key_source: \"file:%s\"\n\n"+
				"This file is now the only thing that can decrypt the vault. Back it up somewhere\n"+
				"that is not this machine, keep it outside data_dir, and prefer a secret manager\n"+
				"over a file where you have one:\n\n"+
				"  vault:\n"+
				"    key_source: \"exec:op read op://ops/nfpreview/master-key\"\n",
			abs, abs)
	}
	return nil
}

// cmdVaultRekey re-encrypts the vault under a new master key.
//
// The vault's own key is the one credential with nowhere inside the system to live, and until this
// existed it was also the one credential that could not be changed: rotating it meant re-storing
// every secret by hand, which needs each plaintext, which is what the vault exists to avoid keeping.
// So a key typed hastily during setup was permanent, and nobody admits a permanent key is too weak.
//
// # The order, and why it is this order
//
//  1. Open the vault under the **current** key. A rekey that cannot read the vault is a rekey that
//     would destroy it, so this failing is the good outcome.
//  2. Copy vault.age aside. The backup is what makes step 4 recoverable.
//  3. Re-encrypt in place, atomically. A crash here leaves the vault readable by the old key.
//  4. Install the new key at `vault.key_source`, last. Between 3 and 4 the two disagree and the
//     recovery is to put the old key back — which only works while the old key still exists.
//
// Reversed, step 4 first, the failure is total: a vault nothing can open and no way back. That is
// the whole reason this is a command rather than a documented sequence of two.
//
// # What it refuses to do
//
// It will not write a key file for an `exec:` source, because there is nothing to write to — the key
// lives in a secret manager and putting it there is a step this cannot take. It prints the new key
// once, on stdout, and stops. Nothing else here prints a key.
//
// It also cannot tell whether the daemon is running, and a running daemon holds the old recipient in
// memory: its next write re-encrypts under the old key and silently undoes this. Hence -yes, and
// hence the sentence above it.
func cmdVaultRekey(args []string) error {
	fs := flag.NewFlagSet("vault rekey", flag.ExitOnError)
	configPath := fs.String("config", defaultConfigPath(), "path to the server config file")
	generate := fs.Bool("generate", false, "mint the new key instead of reading one from stdin")
	yes := fs.Bool("yes", false, "required: re-encrypts the vault; the daemon must be stopped first")
	if err := fs.Parse(hoistFlags(fs, args)); err != nil {
		return err
	}

	if !*yes {
		return errors.New("vault rekey re-encrypts the vault and replaces its master key. " +
			"Stop the daemon first — a running one holds the old key in memory and its next write " +
			"would undo this — then re-run with -yes")
	}

	cfg, err := config.LoadServer(*configPath)
	if err != nil {
		return err
	}
	src := cfg.KeySource()

	// Step 1. Under the current key, and this failing is the good outcome: a rekey that cannot read
	// the vault would replace it with an empty one.
	v, err := vault.OpenFrom(cfg.VaultPath(), src)
	if err != nil {
		return fmt.Errorf("opening the vault under the current key: %w", err)
	}
	before := len(v.Keys())

	newKey := ""
	if *generate {
		newKey, err = vault.GenerateIdentity()
		if err != nil {
			return err
		}
	} else {
		newKey, err = readNewKey()
		if err != nil {
			return err
		}
	}

	// Step 2. Before anything is written, and named so it is obvious what it is and when it was
	// taken. Left behind deliberately: deleting the only copy of the vault that the old key opens is
	// this command's job to avoid, not to do.
	backup, err := backupVault(cfg.VaultPath())
	if err != nil {
		return err
	}

	// Step 3.
	if err := v.Rekey(newKey); err != nil {
		return fmt.Errorf("re-encrypting the vault: %w (the vault is unchanged and still opens "+
			"with the current key; %s is a copy of it)", err, backup)
	}

	// Step 4, last. Only a file source can be written; the other two are somewhere this process
	// cannot reach, so the key is printed once and installing it is the operator's step.
	if src.Kind() != vault.SourceKindFile {
		fmt.Println(newKey)
		fmt.Fprintf(os.Stderr, "\nThe vault now needs the key above. %s\n%s",
			installKeyHint(src), previousVaultNote(backup))
		return nil
	}

	if err := vault.WriteKeyFile(src.Path(), newKey); err != nil {
		return fmt.Errorf("the vault was re-encrypted but the new key could not be installed: %w\n"+
			"The vault at %s now needs the new key, which nothing has recorded. Copy %s back over "+
			"it to return to the previous key, then try again", err, cfg.VaultPath(), backup)
	}

	fmt.Fprintf(os.Stderr,
		"Re-encrypted %d secrets under a new master key.\n\n"+
			"  key    %s\n"+
			"  vault  %s\n"+
			"%s\n"+
			"Start the daemon and confirm it unlocks before deleting the backup. The secrets "+
			"themselves are unchanged:\nanybody who read them under the old key still knows them, "+
			"so rotate the credentials at their own platforms if that is the worry.\n",
		before, src.Path(), cfg.VaultPath(), backupLine(backup))
	return nil
}

// readNewKey reads the replacement key from stdin, hiding it when stdin is a terminal.
//
// Hidden for the same reason the unlock prompt in internal/vault hides its input: a master key typed
// in view of a screen recorder, a shared terminal or a tmux log is a master key that has leaked. A
// pipe is read as-is, which is the scripted path.
//
// Trimmed of all surrounding whitespace, not merely the trailing newline. A key is not a credential
// value — `vault set` keeps whitespace deliberately, because a PEM body contains it — and both
// OpenWithKey and Rekey trim, so a key with a stray space would otherwise be refused two steps later
// having already written a backup.
func readNewKey() (string, error) {
	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprint(os.Stderr, "New master key (not echoed): ")
		raw, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", fmt.Errorf("reading the new key: %w", err)
		}
		key := strings.TrimSpace(string(raw))
		vault.Zero(raw)
		if key == "" {
			return "", errors.New("vault rekey: no key entered. Type one, or pass -generate")
		}
		return key, nil
	}

	raw, err := readStdin()
	if err != nil {
		return "", err
	}
	key := strings.TrimSpace(string(raw))
	// The buffer outlives the string otherwise, holding the plaintext master key on the heap for as
	// long as the process runs.
	vault.Zero(raw)
	if key == "" {
		return "", errors.New("vault rekey: no key on stdin. Pipe one in, or pass -generate")
	}
	return key, nil
}

// installKeyHint says where a key that cannot be written has to go, in terms of the source that will
// read it back.
//
// Three sources reach this: `exec:`, which is a secret manager; the environment variable, which is
// not a source object at all and reports its kind as empty; and nothing configured, where the daemon
// starts locked and is unlocked from the dashboard. "Store it wherever that source reads from" is
// true only of the first, and reads as nonsense against `none`.
func installKeyHint(src vault.KeySource) string {
	switch src.Kind() {
	case vault.SourceKindExec:
		return fmt.Sprintf("Store it where %s reads from, then start the daemon.\n"+
			"Until then the daemon starts locked.", src.Describe())
	default:
		return "No vault.key_source is configured, so nothing on disk holds it.\n" +
			"Set $NFPREVIEW_MASTER_KEY to it, or unlock the daemon with it from the dashboard —\n" +
			"and to have a restart survive without a person, point vault.key_source at a file or a\n" +
			"secret manager:\n\n" +
			"  vault:\n" +
			"    key_source: \"file:/etc/nfpreview/master.key\"\n" +
			"    key_source: \"exec:op read op://ops/nfpreview/master-key\""
	}
}

// backupLine and previousVaultNote render the backup, or say plainly that there was none.
//
// A vault that did not exist yet has nothing to copy, and printing the sentinel as though it were a
// path told the operator "backup (no existing vault) (opens with the previous key)" — three claims,
// none of them true.
func backupLine(backup string) string {
	if backup == "" {
		return "\nNo backup was taken: there was no vault before this.\n"
	}
	return fmt.Sprintf("  backup %s (opens with the previous key)\n", backup)
}

func previousVaultNote(backup string) string {
	if backup == "" {
		return "There was no vault before this, so nothing was backed up.\n"
	}
	return fmt.Sprintf("The previous vault is at:\n  %s\n", backup)
}

// backupVault copies the vault beside itself, returning the new path or "" when there was no vault.
//
// A copy rather than a rename: the original has to keep working, because the rekey may fail and the
// daemon may be started again before anybody notices.
//
// The copy is the recovery path the command then names, so it is written the way every other vault
// write is — temp file, sync, rename — rather than with a plain WriteFile. A power loss between
// writing this and re-encrypting the vault would otherwise leave a durable new-key vault beside a
// truncated backup, which is the exact inversion of what these steps exist to guarantee.
//
// The name refuses to collide rather than overwriting. Two rekeys in the same second produce the same
// stamp, and `nfpreview vault keygen -out` already establishes the rule for this project: anything
// that writes a credential to disk does not clobber what is there.
func backupVault(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		// Nothing to back up and nothing to lose. A vault that does not exist yet is created by the
		// first write under the new key.
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading the vault: %w", err)
	}
	defer vault.Zero(raw)

	// UTC and sortable, matching every other timestamped name this project writes — a local stamp
	// sorts wrongly for an hour after a daylight-saving fall-back and cannot be lined up against the
	// daemon's own logs.
	stamp := time.Now().UTC().Format("20060102-150405")
	for attempt := 0; ; attempt++ {
		dst := fmt.Sprintf("%s.bak-%s", path, stamp)
		if attempt > 0 {
			dst = fmt.Sprintf("%s.bak-%s-%d", path, stamp, attempt)
		}
		err := writeNewFile(dst, raw)
		if os.IsExist(err) {
			if attempt > 100 {
				return "", fmt.Errorf("cannot find an unused backup name beside %s", path)
			}
			continue
		}
		if err != nil {
			return "", err
		}
		return dst, nil
	}
}

// writeNewFile writes data to a path that must not already exist, atomically and at 0600.
//
// os.IsExist on the returned error means the name was taken; the caller picks another.
func writeNewFile(path string, data []byte) error {
	// The exclusive create is what reserves the name. The content then goes to a temp file and is
	// renamed over that reservation, so the visible file is never partial.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	f.Close()

	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".vault-bak-*.tmp")
	if err != nil {
		return fmt.Errorf("creating a temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op once the rename succeeds

	if err := tmp.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
		tmp.Close()
		return fmt.Errorf("securing %s: %w", tmpName, err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("writing %s: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("syncing %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// isFlagSet reports whether a flag was given on the command line, as opposed to
// left at its zero value. This is how -shell with no value can mean "auto"
// while an absent -shell means "print a bare key".
func isFlagSet(fs *flag.FlagSet, name string) bool {
	found := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}

// openVault loads only the config and the vault, skipping the rest of the
// wiring so that credentials can be stored before anything else works.
func openVault(configPath string) (*vault.Vault, error) {
	cfg, err := config.LoadServer(configPath)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, fmt.Errorf("creating %s: %w", cfg.DataDir, err)
	}
	return vault.OpenFrom(cfg.VaultPath(), cfg.KeySource())
}

// buildSecrets resolves the environment every build gets.
//
// Two sources, and the second is the one somebody can reach from a browser:
//
//   - `build.secrets` in the config, mapping an environment variable name to a vault key
//     whose name is something else. Fails startup when the key is missing, because a
//     configured credential that is absent is a misconfiguration.
//   - **Every vault entry whose key is already shell-shaped**, injected under its own
//     name. This is what makes the credential page mean something: a token stored there
//     reaches every build without also editing a YAML file on the host.
//
// Failing loudly on a missing build.secrets key is deliberate: the alternative is a build
// that runs with the variable unset, produces a site missing whatever the credential was
// for, reports success, and leaves the redactor built from one fewer value than the
// operator believes.
//
// The vault is opened only when there is something to look up, so a server with no build
// secrets still starts without a passphrase.
//
// A project's own variables override these by name; see Daemon.SetProjectSecrets.
func buildSecrets(w *wiring) (map[string]string, error) {
	v, err := w.Vault()
	if err != nil {
		if len(w.cfg.Build.Secrets) == 0 {
			// No vault and nothing configured to need one. A daemon serving a directory
			// on loopback needs no credentials at all, and demanding one here would make
			// the simplest setup the one that does not start.
			return nil, nil
		}
		return nil, fmt.Errorf("build.secrets is set, so the vault must open: %w", err)
	}

	out := map[string]string{}

	// Shell-shaped keys first, so an explicit build.secrets mapping wins over a bare key
	// of the same name — the config file is the deliberate statement.
	for _, key := range v.Keys() {
		if !vault.IsBuildEnvKey(key) {
			continue
		}
		s, err := v.Get(key)
		if err != nil {
			continue
		}
		out[key] = s.RevealString()
	}

	for env, key := range w.cfg.Build.Secrets {
		s, err := v.Get(key)
		if err != nil {
			return nil, fmt.Errorf("build.secrets[%s]: %w\n\nstore it with:\n    nfpreview vault set %s",
				env, err, key)
		}
		out[env] = s.RevealString()
	}
	return out, nil
}

func readStdin() ([]byte, error) {
	// 1 MiB is far more than any credential and stops a mistyped redirect from
	// reading a whole disk image into memory.
	const limit = 1 << 20
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 4096)
	for len(buf) < limit {
		n, err := os.Stdin.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if err != nil {
			break
		}
	}
	if len(buf) >= limit {
		return nil, errors.New("input too large to be a credential")
	}
	return buf, nil
}

func trimTrailingNewline(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r') {
		b = b[:len(b)-1]
	}
	return b
}
