package pipeline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/netfoundry/docpreview/internal/config"
	"github.com/netfoundry/docpreview/internal/model"
	"github.com/netfoundry/docpreview/internal/redact"
)

// stderrOf returns a command's captured stderr, newline-prefixed and ready to append to a message,
// or empty when there is none.
//
// Only exec.Cmd.Output() captures it. CombinedOutput and Run do not, so a caller using either has
// nothing for this to find — which is why the callers that need a reason use Output().
func stderrOf(err error) string {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return ""
	}
	text := strings.TrimSpace(string(exit.Stderr))
	if text == "" {
		return ""
	}
	return "\n" + text
}

// Result is a finished build.
type Result struct {
	// OutputDir is the directory of static files to serve.
	OutputDir string

	// Log is the combined build output.
	Log string

	// Duration is how long the build took.
	Duration time.Duration
}

// Builder turns a checked-out workspace into a directory of static files.
type Builder struct {
	defaults config.BuildDefaults
	log      *slog.Logger

	// secrets are environment variables injected into every build, from the
	// server config rather than from the repository.
	secrets map[string]string

	// redactor scrubs those values out of everything this package emits — the
	// build log, and the text of every error it returns. Both end up in a pull
	// request comment, which is the most public place a leaked credential
	// could land.
	redactor *redact.Redactor
}

// WithDriver returns a copy of the builder using a different driver and image.
//
// The driver decides whether repository code runs on the host or in a container,
// so it must come from the operator — never from RepoConfig, which arrives in the
// pull request. A project row is the operator's, which is why this takes plain
// arguments the daemon resolves rather than reading anything out of cfg.
//
// A copy, so two projects building at once cannot see each other's driver. The
// secrets map and the redactor are shared by reference here because this call
// changes neither; WithSecrets is the one that has to replace both.
//
// Empty arguments keep the server default, which is what a project that expresses
// no preference gets.
func (b *Builder) WithDriver(driver, image string) *Builder {
	if driver == "" && image == "" {
		return b
	}
	copied := *b
	if driver != "" {
		copied.defaults.Driver = driver
	}
	if image != "" {
		copied.defaults.Image = image
	}
	return &copied
}

// WithSecrets returns a copy of the builder with extra environment variables
// injected, and a redactor rebuilt to cover their values.
//
// This is how a project gets credentials that are its own. A documentation build
// that assembles several repositories needs a token per private source — see
// authUrl-style dispatch in a build script — and those tokens must not be visible to
// every other project on the daemon. So they are scoped to the project, resolved at
// the start of a build, and applied here.
//
// # The redactor must be rebuilt, not reused
//
// It is compiled from the *values*, which is what makes a build that prints its own
// environment produce asterisks. Copying the builder with the base redactor and a
// larger secrets map would inject a credential the scrubber had never been told
// about, and the first `set -x` or npm failure would put it in a pull request
// comment. That is the single worst outcome available in this program, so the
// recompile — a few patterns, against a build measured in minutes — is not a cost
// worth optimizing.
//
// extra wins on a name collision. A project naming the same variable as the server
// config means the project's answer, which is the same precedence every other field
// on a project row follows.
func (b *Builder) WithSecrets(extra map[string]string) *Builder {
	if len(extra) == 0 {
		return b
	}

	merged := make(map[string]string, len(b.secrets)+len(extra))
	for k, v := range b.secrets {
		merged[k] = v
	}
	for k, v := range extra {
		merged[k] = v
	}

	values := make([]string, 0, len(merged))
	for _, v := range merged {
		values = append(values, v)
	}
	r, tooShort := redact.New(values)
	if len(tooShort) > 0 {
		// The count, never the name: a name is the lookup key into the vault.
		b.log.Warn("some build secrets are too short to redact and will appear in logs verbatim",
			"count", len(tooShort))
	}

	copied := *b
	copied.secrets = merged
	copied.redactor = r
	return &copied
}

// NewBuilder returns a Builder with no injected secrets.
func NewBuilder(defaults config.BuildDefaults, log *slog.Logger) *Builder {
	r, _ := redact.New(nil)
	return &Builder{defaults: defaults, log: log.With("component", "build"), redactor: r}
}

// NewBuilderWithSecrets returns a Builder that injects secrets into each build
// and redacts their values from all of its output.
//
// The redactor is built from the values, not the names. A build that prints its
// own environment — which npm does on failure, and any script run under `set -x`
// does always — therefore produces asterisks rather than a credential.
func NewBuilderWithSecrets(defaults config.BuildDefaults, secrets map[string]string, log *slog.Logger) *Builder {
	log = log.With("component", "build")

	values := make([]string, 0, len(secrets))
	for _, v := range secrets {
		values = append(values, v)
	}

	r, tooShort := redact.New(values)
	if len(tooShort) > 0 {
		// Naming the variable would be useful and is exactly the wrong thing to
		// print, since the name is the lookup key into the vault. The count is
		// enough to prompt a look at the config.
		log.Warn("some build secrets are too short to redact and will appear in logs verbatim",
			"count", len(tooShort))
	}
	if r.Active() {
		log.Info("build log redaction armed", "patterns", r.Count())
	}

	return &Builder{defaults: defaults, log: log, secrets: secrets, redactor: r}
}

// Redactor exposes the scrubber so callers can apply it to text that passes
// through them — a report's log excerpt, an error on its way to a comment.
func (b *Builder) Redactor() *redact.Redactor { return b.redactor }

// Build runs the site build and verifies the result is servable at the
// configured base URL.
//
// Every value this returns is scrubbed of injected secrets — the log on the
// success path and the error text on all five failure paths. That is done once,
// here, in a deferred wrapper rather than at each return: a redaction that has
// to be remembered at every `return` is a redaction that will be missed the
// next time somebody adds one.
// sink, when non-nil, receives build output as it is produced. That is what a
// live tail reads from; it is separate from the returned log because the return
// value is what goes into a comment and has to be complete, whereas the sink
// only has to be timely.
func (b *Builder) Build(ctx context.Context, ws *Workspace, cfg config.RepoConfig, sink io.Writer) (result *Result, err error) {
	defer func() {
		if !b.redactor.Active() {
			return
		}
		if result != nil {
			result.Log = b.redactor.Scrub(result.Log)
		}
		err = b.redactor.ScrubError(err)
	}()

	started := time.Now()

	// Checked here as well as where the values are loaded and saved. This is the last point
	// every source passes through: .nfpreview.yml, a framework preset, and a project row,
	// including a row written before rows were validated at all.
	for _, f := range []struct{ name, value string }{
		{"build.dir", cfg.Build.Dir},
		{"build.output", cfg.Build.Output},
	} {
		if err := config.CheckRepoPath(f.value); err != nil {
			return nil, fmt.Errorf("%s %w", f.name, err)
		}
	}

	buildDir := filepath.Join(ws.Dir, filepath.FromSlash(cfg.Build.Dir))
	if _, err := os.Stat(filepath.Join(buildDir, "package.json")); err != nil {
		return nil, fmt.Errorf("no package.json in %q; set build.dir in %s: %w",
			cfg.Build.Dir, config.RepoConfigName, err)
	}
	// A build directory that is, or sits below, a symlink committed by the branch would run
	// the build somewhere other than the checkout.
	if _, err := resolveInside(ws.Dir, buildDir, "build.dir"); err != nil {
		return nil, err
	}

	// The project's own cap wins over the server's. It is set only by applyProject
	// from the operator's project row — never by the repository, see RepoBuild.Timeout
	// — so this is the operator saying "this one takes longer" rather than a branch
	// deciding how long it may hold a worker.
	timeout := cfg.Build.Timeout
	if timeout <= 0 {
		timeout = b.defaults.Timeout
	}
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var out string
	switch b.defaults.Driver {
	case "docker":
		out, err = b.buildDocker(ctx, ws, buildDir, cfg, sink)
	default:
		out, err = b.buildLocal(ctx, ws, buildDir, cfg, sink)
	}

	// The elapsed time, in the log, on both paths.
	//
	// The comment carries a duration and the dashboard shows a relative age, and neither
	// answers "how long did this take" while you are reading the output — which is the
	// question anybody has after watching a package install for four minutes. Written to the
	// sink as well as the buffer, so a live tail gets it too.
	//
	// Before the error is wrapped: a failed build's duration is the more interesting one,
	// since the whole point is finding out what took the time.
	if sink != nil {
		verb := "finished"
		if err != nil {
			verb = "failed after"
		}
		fmt.Fprintf(sink, "\n$ build %s %s\n", verb, time.Since(started).Round(time.Second))
	}

	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("build timed out after %s:\n%s", timeout, out)
		}
		return nil, fmt.Errorf("%w\n%s", err, out)
	}

	// refuse records why a *successful* build is not publishable, in the log as well as in the
	// returned error.
	//
	// Every check below runs after the build exited zero, so the log already ends with
	// "$ build finished" and reads as a success. Without this the dashboard shows a completed
	// build, no error, and no preview, and the only copy of the reason is in a pull request
	// comment that quotes a truncated excerpt.
	//
	// The reason only, never `out`: the errors here wrap the whole build log, and writing that
	// to the sink would append the log to itself.
	refuse := func(reason string) {
		if sink != nil {
			fmt.Fprintf(sink, "\n$ refusing to publish this build\n%s\n", reason)
		}
	}

	outputDir := filepath.Join(buildDir, filepath.FromSlash(cfg.Build.Output))
	if stat, statErr := os.Stat(outputDir); statErr != nil || !stat.IsDir() {
		reason := fmt.Sprintf("build produced no output at %q; set build.output in %s",
			cfg.Build.Output, config.RepoConfigName)
		refuse(reason)
		return nil, fmt.Errorf("%s\n%s", reason, out)
	}

	// The whole path, resolved, has to be inside the workspace. The walk below only sees
	// what is under the output directory; this is what sees a symlink above it, whether the
	// branch committed it or the build created it. From here on outputDir is the resolved
	// path, so the directory that is published is the one that was checked.
	resolvedOutput, err := resolveInside(ws.Dir, outputDir, "build.output")
	if err != nil {
		refuse(err.Error())
		return nil, fmt.Errorf("%w\n%s", err, out)
	}
	outputDir = resolvedOutput

	// Checked here rather than inside buildDocker, since the hazard applies to both
	// drivers and has nothing to do with containers: this directory is served by an
	// http.FileServer, and http.Dir follows a symlink straight out of its own root. A
	// build that writes `dist/secrets -> /home/daemon/.nfpreview` publishes the vault
	// at a preview URL.
	if err := rejectSymlinks(outputDir); err != nil {
		refuse(err.Error())
		return nil, fmt.Errorf("%w\n%s", err, out)
	}

	if err := verifyBaseURL(outputDir, cfg.Build.BaseURL); err != nil {
		// A typed error, so the diagnosis can be printed without the build output.
		//
		// Every failure here is wrapped with the whole build log, because a pull request
		// comment quotes it — which means whatever writes this to the build log has to
		// truncate, or the log ends up containing itself twice. Truncating to the mismatch's
		// first line — "the site was built for a different base URL than the preview will
		// serve" — would drop both base URLs, and the four lines that state them are the
		// entire value of the check.
		refuse(err.Error())
		return nil, &BaseURLError{Diagnosis: err.Error(), Output: out, err: err}
	}

	return &Result{
		OutputDir: outputDir,
		Log:       out,
		Duration:  time.Since(started),
	}, nil
}

// buildEnv is the environment handed to a site build.
//
// DOCUSAURUS_BASE_URL and DOCUSAURUS_URL are the conventional names a
// Docusaurus config reads to make baseUrl configurable; NFPREVIEW_BASE_URL is
// ours, for configs that would rather not pretend to be generic. All three are
// set because we cannot know which one a given repository honors, and setting
// an unread variable costs nothing.
//
// Repository-supplied Env entries are applied last but cannot override the
// base URL variables: letting a pull request set DOCUSAURUS_BASE_URL would let
// it break its own preview in a way that looks like our bug.
func (b *Builder) buildEnv(pr model.PullRequest, cfg config.RepoConfig, base []string) []string {
	reserved := map[string]bool{
		"DOCUSAURUS_BASE_URL": true,
		"NFPREVIEW_BASE_URL":  true,
		"NFPREVIEW":           true,
		"NFPREVIEW_COMMIT":    true,
		"NFPREVIEW_BRANCH":    true,
		"NFPREVIEW_PR":        true,
		"NFPREVIEW_REPO":      true,
	}

	// Operator-supplied secrets are reserved too. A repository must not be able
	// to shadow ALGOLIA_WRITE_KEY with a value of its own and watch what the
	// build does differently — and more importantly, must not be able to set it
	// to a value the redactor does not know about.
	for name := range b.secrets {
		reserved[strings.ToUpper(name)] = true
	}

	env := append([]string{}, base...)
	keys := make([]string, 0, len(cfg.Build.Env))
	for k := range cfg.Build.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys) // deterministic, so a build is reproducible
	for _, k := range keys {
		if reserved[strings.ToUpper(k)] {
			continue
		}
		env = append(env, k+"="+cfg.Build.Env[k])
	}

	// Operator secrets last, so nothing above can have overridden them.
	names := make([]string, 0, len(b.secrets))
	for name := range b.secrets {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		env = append(env, name+"="+b.secrets[name])
	}

	return append(env,
		"NFPREVIEW=1",
		"NFPREVIEW_BASE_URL="+cfg.Build.BaseURL,
		"DOCUSAURUS_BASE_URL="+cfg.Build.BaseURL,

		// What is being built. A generated site otherwise has no way to know
		// its own commit, so a preview cannot say which push produced it — and
		// "is this the old one or the new one?" is the question a reviewer
		// staring at a preview during a rebuild actually has. Vercel exposes
		// the same three under VERCEL_GIT_*.
		"NFPREVIEW_COMMIT="+pr.HeadSHA,
		"NFPREVIEW_BRANCH="+pr.Branch,
		"NFPREVIEW_REPO="+pr.Repo.String(),
		"NFPREVIEW_PR="+strconv.Itoa(pr.Number),

		// CI makes npm and Docusaurus quieter and non-interactive.
		"CI=true",
	)
}

// buildLocal runs the build directly on this host.
//
// This executes package.json scripts written by whoever opened the pull
// request, with this process's privileges. That is fine for a repository whose
// contributors you already trust — the case nfpreview is built for — and
// unacceptable for a public one. For public repositories use the docker driver,
// which is why fork pull requests are refused outright at the webhook layer.
func (b *Builder) buildLocal(ctx context.Context, ws *Workspace, buildDir string, cfg config.RepoConfig, sink io.Writer) (string, error) {
	env := b.buildEnv(ws.PR, cfg, os.Environ())

	install := installCommand(buildDir)

	var log bytes.Buffer
	out := tee(&log, sink)
	b.writeInjectedNames(out)

	for _, step := range []struct {
		name string
		cmd  string
	}{
		{"install", install},
		{"build", cfg.Build.Command},
	} {
		fmt.Fprintf(out, "$ %s\n", step.cmd)
		if err := runShell(ctx, buildDir, env, step.cmd, out); err != nil {
			return log.String(), fmt.Errorf("%s step failed: %w", step.name, err)
		}
		fmt.Fprintln(out)
	}

	return log.String(), nil
}

// installCommand picks the dependency install command from the lockfile the
// repository committed.
//
// Running the wrong package manager is not merely slower: `npm ci` against a
// tree with only a yarn.lock fails outright, and `npm install` there resolves a
// different dependency graph than the one the author tested. The lockfile is
// the author's statement of which manager owns this tree, so it decides.
//
// Each branch keeps a fallback because the strict flag differs by major
// version and is rejected outright by the other: --frozen-lockfile is yarn 1,
// --immutable is yarn 2+. Falling back to a plain install is worse than failing
// on a drifted lockfile, but better than refusing to build at all.
//
// # The yarn 1 mutex, and why it is not optional
//
// The dependency cache is one docker volume per repository — see CacheScope — so every
// preview of one repository installs into the same cache directory. Yarn 1 does no locking
// there by default, and two installs filling a cold cache at once shred each other's
// half-extracted entries. Each process then fails on a file the other was mid-write on,
// reported as `Extracting tar content of undefined failed, the file appears to be corrupt`
// or a bare ENOENT — neither of which names contention, so it reads as a broken lockfile.
//
// Live on 2026-09-24: saving the `netfoundry/zlan` project queued its branch preview and its
// open pull request in the same second, both started, and both failed three times over.
// Reproduced on the build host with two concurrent installs against one cold volume, and
// fixed by this flag with both completing.
//
// The mutex file lives *inside the cache folder*, so its scope is exactly the set of
// processes that can corrupt each other: same volume, same lock. `${YARN_CACHE_FOLDER}` is
// what the docker driver sets when it mounts that volume, and the fallback keeps the command
// valid under the local driver, where there is no shared cache and so nothing to serialize.
//
// Yarn 2+ rejects `--mutex` and needs no equivalent: its cache is content-addressed zips
// and it locks its own installs. So the flag goes on the yarn 1 command only, and a Berry
// repository still falls through to `--immutable` exactly as before.
func installCommand(dir string) string {
	switch {
	case exists(filepath.Join(dir, "yarn.lock")):
		return "yarn install --frozen-lockfile --non-interactive " +
			"--mutex file:${YARN_CACHE_FOLDER:-/tmp}/.yarn-mutex" +
			" || yarn install --immutable || yarn install"
	case exists(filepath.Join(dir, "pnpm-lock.yaml")):
		return "pnpm install --frozen-lockfile || pnpm install"
	case exists(filepath.Join(dir, "package-lock.json")):
		return "npm ci --no-audit --no-fund"
	default:
		// npm ci requires a lockfile and fails flatly without one.
		return "npm install --no-audit --no-fund"
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// buildDocker runs the build inside a throwaway container.
//
// The container gets one directory and nothing else: the workspace, bind-mounted
// at /workspace, plus the environment variables named in the config and capped
// memory and CPU. Nothing else on the host is reachable. A read-only root would be
// nice but npm needs to write, so the containment is the mount rather than the
// filesystem. This is the driver to use for repositories whose contributors are not
// fully trusted.
//
// Mounting, rather than copying the tree in and the built site back out, means the
// build's output is on the host the moment it is written and the exposer can serve
// it from where it landed. What makes it work on Windows is spelling the host path
// the way the daemon sees it — see hostMountPath.
func (b *Builder) buildDocker(ctx context.Context, ws *Workspace, buildDir string, cfg config.RepoConfig, sink io.Writer) (string, error) {
	image := b.defaults.Image
	if image == "" {
		// The same default as config.DefaultImage, and it has to stay that way: this
		// branch is reached by a Builder constructed without defaults, which is every
		// test and any future caller that forgets. A -slim image reaching here has no git
		// and fails on the first clone.
		image = config.DefaultImage
	}

	source, err := hostMountPath(ws.Dir)
	if err != nil {
		return "", err
	}

	// The workspace-relative path of the build directory, as the container will
	// see it.
	rel, err := filepath.Rel(ws.Dir, buildDir)
	if err != nil {
		return "", fmt.Errorf("locating build dir inside workspace: %w", err)
	}
	containerDir := "/workspace/" + filepath.ToSlash(rel)
	containerDir = strings.TrimSuffix(containerDir, "/.")

	var log bytes.Buffer
	out := tee(&log, sink)

	// The environment goes in a file, not in the command line. See writeEnvFile: an
	// injected token in argv is readable by any local process for as long as
	// `docker create` runs.
	envFile, envArgs, cleanupEnv, err := b.writeEnvFile(ws.PR, cfg)
	if err != nil {
		return "", err
	}
	defer cleanupEnv()

	args, err := b.createArgs(ws.PR, cfg, source, containerDir, buildDir, image, envFile, envArgs)
	if err != nil {
		return "", err
	}

	created, err := exec.CommandContext(ctx, "docker", args...).Output()
	if err != nil {
		// docker's own stderr, which is the only thing that says why.
		//
		// Output() puts it on ExitError.Stderr and ExitError.Error() reports the exit status
		// alone, so without this a failed create is "docker create failed: exit status 1" in
		// the build log, in the pull request comment and in the daemon's log — three copies of
		// a message that names no cause. Every reason docker refuses is in that stderr: an
		// unreachable socket, a mount it will not accept, a volume name already in use.
		fmt.Fprintf(out, "docker create failed: %v%s\n", err, stderrOf(err))
		return log.String(), fmt.Errorf("docker create failed: %w%s", err, stderrOf(err))
	}
	container := strings.TrimSpace(string(created))
	if container == "" {
		return log.String(), fmt.Errorf("docker create returned no container id")
	}

	// Removed on every path out, including a cancelled build. Its own context,
	// because the build's is already cancelled in exactly the case where a
	// container is most likely to be left running.
	//
	// -v, not just -f: the node_modules volume is anonymous, and without it every
	// build leaves a few hundred megabytes behind that nothing ever looks at again.
	defer func() {
		rmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := exec.CommandContext(rmCtx, "docker", "rm", "-fv", container).Run(); err != nil {
			b.log.Warn("removing the build container", "container", container, "error", err)
		}
	}()

	fmt.Fprintf(out, "$ docker create %s → %s\n", image, container[:min(12, len(container))])
	fmt.Fprintf(out, "$ mount %s → /workspace\n", source)
	b.writeInjectedNames(out)
	fmt.Fprintf(out, "$ %s\n$ %s\n", installCommand(buildDir), cfg.Build.Command)

	if err := b.runContainer(ctx, container, out); err != nil {
		return log.String(), err
	}

	// The mount means the site is already on the host. What is worth checking is
	// that it is where the caller is about to look — a build that exits 0 having
	// written nothing is otherwise reported as a success and published as a 404.
	outputDir := filepath.Join(buildDir, filepath.FromSlash(cfg.Build.Output))
	if !exists(outputDir) {
		err := fmt.Errorf("the build exited cleanly but produced no %s directory", cfg.Build.Output)
		fmt.Fprintf(out, "%v\n", err)
		return log.String(), err
	}

	return log.String(), nil
}

// createArgs is the whole `docker create` command line.
//
// Extracted from buildDocker so it can be asserted on without starting a container.
// Two of these arguments are worth five minutes a build each and neither is visible
// in any log, which makes this the part of the driver most worth pinning.
func (b *Builder) createArgs(
	pr model.PullRequest, cfg config.RepoConfig,
	source, containerDir, buildDir, image, envFile string, envArgs []string,
) ([]string, error) {
	caches, err := b.cacheMounts(pr)
	if err != nil {
		return nil, err
	}

	// The build directory arrives from .nfpreview.yml, which the pull request wrote. It is
	// validated where it is loaded and again in Build, and it is checked once more here because
	// this is the function that turns it into docker's own syntax: nothing below is safe for a
	// directory outside the allowlist, so nothing below runs for one.
	if rel := strings.TrimPrefix(strings.TrimPrefix(containerDir, "/workspace"), "/"); rel != "" {
		if err := config.CheckRepoPath(rel); err != nil {
			return nil, fmt.Errorf("build.dir %w", err)
		}
	}
	workspaceMount, err := mountSpec("type=bind", "source="+source, "target=/workspace")
	if err != nil {
		return nil, err
	}
	modulesMount, err := mountSpec("type=volume", "target="+containerDir+"/node_modules")
	if err != nil {
		return nil, err
	}

	args := []string{
		"create",
		// --mount, not --volume: --volume's fields are colon-separated, so a
		// Windows source path collides with its own separator.
		"--mount", workspaceMount,
		// node_modules gets a volume so npm writes to the container's filesystem rather
		// than through the bind mount: 14s versus 5m46s for 1325 packages, with an
		// identical warm cache, since every file in a bind mount crosses WSL into NTFS.
		//
		// Under the build directory, not the workspace root: npm resolves
		// node_modules from the directory it runs in, so a volume anywhere else is
		// mounted where npm never looks and the install goes through the mount
		// anyway — five minutes lost with nothing to show it.
		//
		// Anonymous, so it is created per build and removed with the container by
		// `docker rm -fv`. A named volume would let node_modules persist, but
		// `npm ci` deletes its contents before installing anyway, so there is
		// almost nothing left to win above 14s — and it would add volumes to reap.
		//
		// Nested inside the bind mount above, which docker handles: mounts are
		// applied shallowest first, so the volume lands on top.
		//
		// Written by mountSpec, never concatenated: see mountSpec for why.
		"--mount", modulesMount,
		"--workdir", containerDir,
	}

	// Configurable rather than fixed; see config.BuildDefaults.
	//
	// A Docusaurus build prerenders every route and parallelises across cores, so the cap is
	// the ceiling on the longest phase of the build: capping a twenty-core machine at two
	// cores leaves that phase running fifty seconds longer than it needs to.
	//
	// Still capped, because a build is somebody else's code: a container able to take every
	// core can stall the daemon that is supposed to be reporting on it. Zero means no flag
	// at all, for an operator who wants the container to have the machine.
	if b.defaults.CPUs > 0 {
		args = append(args, "--cpus", strconv.FormatFloat(b.defaults.CPUs, 'f', -1, 64))
	}
	if b.defaults.Memory != "" {
		args = append(args, "--memory", b.defaults.Memory)
	}
	args = append(args, caches...)
	buildCache, err := buildCacheMount(pr)
	if err != nil {
		return nil, err
	}
	args = append(args, buildCache...)
	// After the caches, so a repository that names one of these variables in its
	// own config wins — which is the general rule for build env here, and the
	// escape hatch if a manager needs a cache somewhere else.
	if envFile != "" {
		args = append(args, "--env-file", envFile)
	}
	// Whatever could not go in the file. See writeEnvFile: docker's env-file format has
	// no way to express a value containing a newline.
	args = append(args, envArgs...)
	uid, gid := os.Getuid(), os.Getgid()
	cmd := installCommand(buildDir) + " && " + buildCacheRestore(containerDir) + " && " + cfg.Build.Command
	if pr.IsBranch() {
		cmd += " && " + buildCacheSave(containerDir)
	}
	run := asUser(cmd, containerDir, uid, gid)
	return append(args, image, "sh", "-lc", buildScript(run, reownCommand(containerDir, uid, gid))), nil
}

// asUser wraps the build so it runs as the user the daemon runs as, with passwordless sudo.
//
// # Why
//
// Files a build writes as root are root-owned on the host. reownCommand hands them back when
// the build ends, but a build killed by the timeout, a cancel or a newer commit never gets
// there. The daemon then cannot remove that workspace, and every later build of the commit
// fails with "clearing workspace: permission denied" until someone chowns it by hand. A build
// that runs as the daemon's uid writes files the daemon owns, so a killed build leaves nothing
// it cannot delete.
//
// # Why the container starts as root
//
// A uid with no entry in the image's /etc/passwd has no HOME, which npm needs, and docker
// creates the anonymous node_modules volume root-owned. So the container starts as root, and
// this script fixes both for any image before it drops to the uid:
//
//   - a passwd and group entry for the uid when the image has none, and a writable HOME
//   - the node_modules volume, and any package-manager cache an earlier root build left
//     root-owned, handed to the uid
//
// # Passwordless root
//
// A build command that needs root (`apt-get install`, `npm install -g`) gets it with
// `sudo`, without a password. Real sudo is configured when the image has it. Debian-based
// images have no sudo but a setuid su, so root's password is cleared inside the container
// and a small `sudo` wrapper calls su. Alpine's su is not setuid, so sudo is installed from
// apk. The container is thrown away after the build, so none of this outlives it.
//
// Files written under sudo are root-owned. reownCommand hands those back, but a killed build
// that used sudo can leave some behind.
//
// # Dropping to the uid
//
// setpriv where it can switch users (util-linux, in every Debian image), else `su -p`,
// which keeps the environment the build's secrets and cache settings are in. An image with
// neither cannot switch users, and the build runs as root.
//
// Nothing changes where the ids mean nothing (-1, Windows) or the daemon is itself root.
func asUser(cmd, containerDir string, uid, gid int) string {
	if uid <= 0 || gid < 0 {
		return cmd
	}
	u, g := strconv.Itoa(uid), strconv.Itoa(gid)
	inner := shellQuote(cmd)
	modules := shellQuote(containerDir + "/node_modules")
	return strings.Join([]string{
		"U=" + u + "; G=" + g + "; HM=/tmp/nfpreview-home",
		`grep -q "^[^:]*:[^:]*:$G:" /etc/group || echo "nfpreview:x:$G:" >> /etc/group`,
		`NAME=$(awk -F: -v u="$U" '$3==u{print $1; exit}' /etc/passwd)`,
		`[ -n "$NAME" ] || { NAME=nfpreview; echo "nfpreview:x:$U:$G:nfpreview:$HM:/bin/sh" >> /etc/passwd; }`,
		`mkdir -p "$HM" && chown "$U:$G" "$HM"`,
		"chown \"$U:$G\" " + modules + " 2>/dev/null",
		// Only where it is writable: a pull request mounts the build cache read-only.
		`[ -w ` + buildCacheDir + ` ] && [ -n "$(find ` + buildCacheDir + ` -maxdepth 2 ! -user "$U" -print -quit 2>/dev/null)" ] && chown -R "$U:$G" ` + buildCacheDir,
		`for d in /cache/*; do [ -d "$d" ] && [ -n "$(find "$d" -maxdepth 2 ! -user "$U" -print -quit 2>/dev/null)" ] && chown -R "$U:$G" "$d"; done`,
		`if ! command -v sudo >/dev/null 2>&1 && ! [ -u "$(command -v su)" ] && command -v apk >/dev/null 2>&1; then apk add -q --no-cache sudo >/dev/null 2>&1; fi`,
		`if command -v sudo >/dev/null 2>&1; then mkdir -p /etc/sudoers.d && echo "$NAME ALL=(ALL) NOPASSWD: ALL" > /etc/sudoers.d/nfpreview && chmod 0440 /etc/sudoers.d/nfpreview; ` +
			`elif [ -u "$(command -v su)" ]; then sed -i 's/^root:[^:]*:/root::/' /etc/shadow 2>/dev/null; printf '%s\n' ` + shellQuote(sudoShim) + ` > /usr/local/bin/sudo && chmod 0755 /usr/local/bin/sudo; fi`,
		`export HOME="$HM" USER="$NAME" LOGNAME="$NAME"`,
		`if setpriv --reuid="$U" --regid="$G" --clear-groups -- true 2>/dev/null; then echo "$ building as $NAME (uid $U)"; setpriv --reuid="$U" --regid="$G" --clear-groups -- sh -lc ` + inner + `; ` +
			`elif command -v su >/dev/null 2>&1; then echo "$ building as $NAME (uid $U)"; su -p -s /bin/sh "$NAME" -c ` + inner + `; ` +
			`else echo '$ this image cannot switch users; building as root'; sh -lc ` + inner + `; fi`,
	}, "\n")
}

// sudoShim is the `sudo` an image without one gets, when its su is setuid.
//
// It drops the flags builds commonly pass to sudo and runs the rest through su, quoting each
// argument so one with spaces or quotes reaches the command intact.
const sudoShim = `#!/bin/sh
while :; do case "$1" in -E|-H|-n|-S|--preserve-env) shift ;; --) shift; break ;; *) break ;; esac; done
c=""
for a in "$@"; do c="$c '$(printf '%s' "$a" | sed "s/'/'\\\\''/g")'"; done
exec su root -s /bin/sh -c "$c"`

// buildScript is what the container runs: install, build, and hand the output back.
//
// The build's own exit status is what the container exits with, whatever the chown does. Written
// as `…; rc=$?; chown…; exit $rc` rather than `… && chown` for two reasons, and both have teeth:
//
//   - `&&` skips the chown when the build fails, leaving root-owned files in the workspace. The
//     daemon cannot then remove that workspace, which breaks the *next* build of that preview
//     rather than this one.
//   - `;` on its own makes the shell's status the chown's, so **every failed build reports
//     success** — a green comment on a pull request whose site did not build.
//
// Separated from the argument assembly so the ordering can be tested without constructing a
// Builder, a workspace and a config. `TestTheBuildsExitStatusSurvivesTheChown` is that test, and
// the second bullet is why it exists.
// The chown is passed in rather than looked up, so the ordering can be tested on a platform where
// there is no chown to append — otherwise the test that matters most would skip on the machine
// this is developed on and run only in CI.
// The chown announces itself, because it is silent and it is not fast. It walks the whole
// workspace, which on a Docusaurus site is tens of thousands of files, and it runs after the
// package manager has printed its own "Done in …" line — so the log sits with nothing after that
// for as long as the walk takes. Unannounced, the last thing a reader sees is a build that
// finished, followed by seconds of nothing.
//
// The echo is placed after `rc=$?` so it cannot become the status the container exits with.
func buildScript(run, reown string) string {
	script := run
	if reown != "" {
		script += "; rc=$?; echo '$ handing the output back to the daemon'; " + reown + "; exit $rc"
	}
	return script
}

// reownCommand gives the build's output back to the user the daemon runs as.
//
// # The problem it solves
//
// The build runs as the daemon's uid (see asUser), but two kinds of file are still root-owned on
// the host: files a build command wrote under sudo, and every file of an image that cannot switch
// users and so built as root. On Linux the
// daemon, an unprivileged service account, cannot read them, copy them into `artifacts/`, or
// remove the workspace afterwards. Every one of those fails with `permission denied` at a point
// where the build log says the build succeeded.
//
// Only files not already the uid's are changed, so a build that wrote nothing as root costs one
// walk and no chown calls.
//
// Invisible on Docker Desktop, which maps ownership on the way through, so this must be
// exercised on Linux to catch a regression — see TestDockerMountRoundTrip.
//
// # Why the node_modules volume is pruned
//
// It holds tens of thousands of files, it is anonymous, and it is discarded with the container —
// so chowning it is seconds of work to change permissions on something about to be deleted.
//
// # Why failure is tolerated
//
// `|| true`. On Windows and macOS the ids do not mean anything and the chown is pointless but
// harmless; if it fails there, the build must not be reported as broken. On Linux a failure would
// surface immediately as the daemon being unable to read its own output, which is a better place
// to find out than a build marked failed after a successful compile.
func reownCommand(containerDir string, uid, gid int) string {
	// -1 on Windows, where this is meaningless. Taken as arguments rather than read here so a
	// test can ask what the command looks like on a host that is not this one.
	if uid < 0 || gid < 0 {
		return ""
	}
	// Quoted, because this string is handed to `sh -lc` and the directory comes from the
	// pull request. The allowlist already keeps shell syntax out of it; the quoting is what
	// holds if that ever loosens.
	return fmt.Sprintf(
		"find /workspace -path %s -prune -o ! -user %d -exec chown %d:%d {} + || true",
		shellQuote(containerDir+"/node_modules"), uid, uid, gid)
}

// writeEnvFile puts the build's environment in a private file and returns its path.
//
// # Why not --env
//
// `docker create --env NAME=value` puts every value in the command line, and a command
// line is world-readable: `ps` on Linux, Process Explorer or `Get-CimInstance
// Win32_Process` on Windows, for as long as the process runs. Any local account could read
// every injected token at the moment a build started. Redaction does not help — it scrubs
// what this program *writes*, and this was the operating system publishing it.
//
// The file is created with 0600 in the system temp directory and deleted as soon as
// `docker create` returns, which is the only moment docker reads it. Not inside the
// workspace: that directory is bind-mounted into the container and is a git tree somebody
// could commit, and a credential in a build output is worse than one in a process list.
//
// # The one thing the format cannot carry
//
// docker's env-file takes a value literally to the end of the line, so there is no way to
// express a newline. A multi-line value — someone injecting a PEM as a build secret —
// therefore still goes through --env, and is logged as the exposure it is rather than
// silently mangled into one broken line.
func (b *Builder) writeEnvFile(pr model.PullRequest, cfg config.RepoConfig) (
	path string, args []string, cleanup func(), err error,
) {
	cleanup = func() {}

	env := b.buildEnv(pr, cfg, nil)
	var lines []string
	for _, kv := range env {
		if strings.ContainsAny(kv, "\n\r") {
			name, _, _ := strings.Cut(kv, "=")
			// Named, not valued. The name is the operator's own; the value is the thing
			// this whole function exists to keep out of a process list.
			b.log.Warn("a multi-line build variable goes on the docker command line, "+
				"where any local process can read it while the build starts",
				"variable", name)
			args = append(args, "--env", kv)
			continue
		}
		lines = append(lines, kv)
	}
	if len(lines) == 0 {
		return "", args, cleanup, nil
	}

	f, err := os.CreateTemp("", "nfpreview-env-*")
	if err != nil {
		return "", nil, cleanup, fmt.Errorf("creating the build environment file: %w", err)
	}
	path = f.Name()
	cleanup = func() {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			b.log.Warn("removing the build environment file", "path", path, "error", err)
		}
	}

	// Before writing, not after: a file that is briefly world-readable is a file that was
	// world-readable. CreateTemp is already 0600 on Unix; on Windows the mode is
	// advisory and the temp directory's ACL is what protects it, which is the same
	// carve-out the vault documents for its own permission check.
	if err := f.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
		f.Close()
		cleanup()
		return "", nil, func() {}, fmt.Errorf("securing the build environment file: %w", err)
	}

	if _, err := f.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		f.Close()
		cleanup()
		return "", nil, func() {}, fmt.Errorf("writing the build environment file: %w", err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", nil, func() {}, fmt.Errorf("closing the build environment file: %w", err)
	}
	return path, args, cleanup, nil
}

// injectedNames is the sorted list of variables this build gets, for the log.
//
// # Why the names are printed
//
// A build script that expects `GH_ZITI_CI_REPO_ACCESS_PAT` and gets nothing because the
// operator stored `GH_ZITI_CI_REPO_ACCESS_PAT_NF` instead fails several steps removed from
// the cause: the script falls back to SSH, the container has no key, and the log says "Host
// key verification failed" — naming neither the missing variable nor the fallback.
//
// A build cannot tell anyone which variables it *expected*, but nfpreview knows exactly
// which ones it supplied, and printing them turns that hunt into a glance.
//
// Names only. The values are what the redactor exists for, and a name is not a secret —
// it is a lookup key an operator chose and has to be able to check.
func (b *Builder) injectedNames() []string {
	names := make([]string, 0, len(b.secrets))
	for name := range b.secrets {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// writeInjectedNames prints the injected variable names, or says there are none.
//
// "none" is stated rather than omitted, because an absent line is indistinguishable from a
// build whose variables were fine — and no-variables-at-all is the state a misconfigured
// daemon produces.
func (b *Builder) writeInjectedNames(out io.Writer) {
	names := b.injectedNames()
	if len(names) == 0 {
		fmt.Fprintf(out, "$ injected variables: none\n")
		return
	}
	fmt.Fprintf(out, "$ injected variables (values redacted): %s\n", strings.Join(names, " "))
}

// tee returns a writer feeding both the in-memory log and the live sink.
//
// The buffer is what the caller returns and what ends up in a comment; the sink
// is what a browser is tailing. Both need every byte, and the sink may be nil
// when nobody is capturing.
func tee(buf *bytes.Buffer, sink io.Writer) io.Writer {
	if sink == nil {
		return buf
	}
	return io.MultiWriter(buf, sink)
}

// runShell executes a command line through the platform's shell, streaming its
// output.
//
// Streaming rather than CombinedOutput because a live tail is the point: a
// build that buffers until it exits gives a browser nothing to show for the two
// minutes it is running, which is exactly the two minutes somebody is watching.
//
// stdout and stderr both go to the same writer, so interleaving matches what a
// terminal would show. That makes the writer's own concurrency safety a
// requirement rather than a nicety — os/exec gives each stream its own
// goroutine when the destination is not an *os.File.
func runShell(ctx context.Context, dir string, env []string, line string, out io.Writer) error {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd", "/c", line)
	} else {
		cmd = exec.CommandContext(ctx, "sh", "-c", line)
	}
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdout = out
	cmd.Stderr = out

	return cmd.Run()
}

// absoluteRef matches href and src attributes holding a root-relative path.
//
// All three quoting forms are handled, and the unquoted one is not a
// curiosity — it is what Docusaurus actually emits. Its production build
// minifies the HTML and drops quotes wherever the value has no spaces, so real
// output looks like:
//
//	<link href=/zrok/assets/css/styles.160a45a5.css rel=stylesheet>
//
// A pattern that only matched href="..." would find zero references in output like this,
// and the base URL check would silently pass on exactly the sites it exists to protect.
var absoluteRef = regexp.MustCompile(`(?:href|src)=(?:"(/[^"]*)"|'(/[^']*)'|(/[^\s>]*))`)

// refsFrom extracts the root-relative href and src values from HTML.
func refsFrom(html string) []string {
	var out []string
	for _, m := range absoluteRef.FindAllStringSubmatch(html, -1) {
		// Exactly one of the three alternatives captured.
		for _, group := range m[1:] {
			if group == "" {
				continue
			}
			// Protocol-relative URLs point at another host entirely.
			if strings.HasPrefix(group, "//") {
				break
			}
			out = append(out, group)
			break
		}
	}
	return out
}

// assetRefs keeps the references that name a file, dropping navigation links.
//
// The test is a dot in the last path segment. Every emitted asset has an
// extension — styles.160a45a5.css, main.079e6aeb.js, favicon.ico — and a
// Docusaurus route does not: /docs/intro, /docs/reference/cli. That one property
// separates "this 404s if the prefix is wrong" from "this is a link".
//
// Query and fragment are stripped first, so /assets/app.js?v=2 still counts.
func assetRefs(refs []string) []string {
	var out []string
	for _, ref := range refs {
		path := ref
		if i := strings.IndexAny(path, "?#"); i >= 0 {
			path = path[:i]
		}
		last := path
		if i := strings.LastIndex(path, "/"); i >= 0 {
			last = path[i+1:]
		}
		if strings.Contains(last, ".") {
			out = append(out, ref)
		}
	}
	return out
}

// verifyBaseURL checks that the built site's asset URLs agree with the base URL
// the preview will be served at.
//
// This is the single most common way a self-hosted documentation preview goes
// wrong, and it fails in the most misleading way possible. Docusaurus bakes
// baseUrl into every emitted href and src at build time. If the repository's
// docusaurus.config.js hardcodes "/my-project/" — which it does, because that
// is what deploying to GitHub Pages requires — and we serve the output at "/",
// then index.html loads, every stylesheet and script 404s, and the reviewer
// sees an unstyled wall of text and reports that "the preview is broken".
// Nothing in the build log hints at the cause.
//
// So we check, and refuse to publish a preview we know is broken. The error
// says which value the site was built with and how to fix it, which turns a
// half-hour of confusion into a one-line config change.
//
// Exported as VerifyBaseURL because the check is needed twice. A build knows the
// value it just used; a **republish** at startup does not — it takes the base URL
// from a stored row, and that row can disagree with the artifacts beside it. It
// does so whenever the exposer changes, since a path-mounting exposer folds its
// prefix into the base URL and a host-per-preview one does not. Republishing
// without checking serves a site built for one prefix at another, which is
// precisely the unstyled-wall-of-text this function exists to prevent.
func VerifyBaseURL(outputDir, baseURL string) error { return verifyBaseURL(outputDir, baseURL) }

func verifyBaseURL(outputDir, baseURL string) error {
	index := filepath.Join(outputDir, "index.html")
	raw, err := os.ReadFile(index)
	if err != nil {
		// Not every static site generator emits a root index.html, and a site
		// that does not is not necessarily broken — it just cannot be checked
		// this way.
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("reading %s: %w", index, err)
	}

	refs := refsFrom(string(raw))
	if len(refs) < minRefsToInfer {
		// A site built with relative URLs, or with too few absolute ones to
		// draw a conclusion from, works at any prefix.
		return nil
	}

	// Two questions, and only one of them can be asked at a time.
	//
	// When a prefix is expected, the direct question is answerable: do the
	// references actually start with it? Inference cannot answer this, because
	// it only ever reports the first path segment — so a site correctly built
	// for "/preview/handbook-new-install-guide/" would infer as "/preview/" and
	// get rejected for a mismatch that does not exist.
	//
	// When "/" is expected there is nothing to prefix-match — every absolute
	// path starts with "/" — so the check has to run the other way round and
	// infer whether the site really wanted a prefix nobody configured. Prefix
	// matching for both cases would make the "/" case vacuously true, letting
	// through exactly the mismatch the check exists to catch.
	if baseURL != "" && baseURL != "/" {
		// A majority, not all of them. A hand-written href="/" in a footer is
		// legal and common, and failing a correct build over one of them would
		// make the check the problem. The same threshold as inference, for the
		// same reason: the two distributions this separates are nowhere near
		// each other, so the exact number does not matter.
		var matched int
		var bad string
		for _, ref := range refs {
			if strings.HasPrefix(ref, baseURL) {
				matched++
			} else if bad == "" {
				bad = ref
			}
		}
		if float64(matched)/float64(len(refs)) >= dominantShare {
			return nil
		}
		return baseURLMismatch(baseURL, inferBaseURL(refs), bad)
	}

	built := inferBaseURL(refs)
	if built == baseURL || built == "/" {
		return nil
	}

	// Corroborate against the assets before believing it.
	//
	// Dominance alone is not enough. It works because a site served at "/" scatters
	// its references across many first segments — /assets/, /img/, /docs/, /blog/ —
	// so none of them dominates. A landing page that links into /docs/ a dozen times
	// breaks that assumption: "docs" would dominate, and a site correctly built for
	// "/" would be reported as built for "/docs/" and refused — quoting an asset like
	// /img/favicon.ico that is not under /docs/ at all as the proof.
	//
	// A real base prefix contains the assets — at "/zrok/" the stylesheet is at
	// /zrok/assets/…. A dominant segment the assets do not share is a route
	// directory, not a base path.
	//
	// And it contains a route as well, which is the other half of the same argument.
	// Without that half the corroboration reads the same evidence as the dominance: a site
	// built at "/" whose index.html is mostly /assets/css/… infers "/assets/", and asking
	// whether the assets are under "/assets/" cannot say no. A plain Docusaurus site built
	// at the root would then be refused with a built-in base URL of "/assets/" — see
	// routeUnder, and TestVerifyBaseURLAcceptsARootSiteWhoseRefsAreMostlyAssets.
	if !assetsUnder(refs, built) || !routeUnder(refs, built) {
		return nil
	}
	return baseURLMismatch(baseURL, built, refs[0])
}

// assetsUnder reports whether the site's assets sit under prefix.
//
// Assets rather than every reference, because this is the question dominance
// cannot answer: routes and assets share a base prefix, so if the assets are
// somewhere else then the thing dominating is not a base.
//
// With no assets to check it answers false, which lets the build through. That is
// the same choice made for a site with too few references to draw a conclusion
// from: refusing to publish needs positive evidence, and there is none here.
func assetsUnder(refs []string, prefix string) bool {
	assets := assetRefs(refs)
	if len(assets) == 0 {
		return false
	}
	var matched int
	for _, ref := range assets {
		if strings.HasPrefix(ref, prefix) {
			matched++
		}
	}
	return float64(matched)/float64(len(assets)) >= dominantShare
}

// BaseURLError is a built site whose asset paths do not match the URL it would be served
// at, carrying the diagnosis and the build output separately.
//
// Separately because they have different audiences and different lengths: the diagnosis is
// four lines naming both base URLs and the asset that proves the mismatch, and the output is
// the whole build log, which the caller already has. Error() joins them for anything that
// wants one string; Diagnosis is what belongs in the build log.
type BaseURLError struct {
	Diagnosis string
	Output    string

	// err is the underlying mismatch, kept so errors.Is against it still works.
	err error
}

func (e *BaseURLError) Error() string { return e.Diagnosis + "\n" + e.Output }
func (e *BaseURLError) Unwrap() error { return e.err }

func baseURLMismatch(baseURL, built, sample string) error {

	return fmt.Errorf(
		"the site was built for a different base URL than the preview will serve.\n"+
			"  preview base URL:    %s\n"+
			"  built-in base URL:   %s\n"+
			"  asset in index.html: %s\n"+
			"\nServing it anyway would load index.html and 404 every stylesheet and script,\n"+
			"which looks like a broken preview rather than a configuration mismatch.\n"+
			"\nFix it either way round:\n"+
			"  - set build.base_url to %q in %s, or\n"+
			"  - make docusaurus.config read the environment:\n"+
			"        baseUrl: process.env.DOCUSAURUS_BASE_URL ?? '%s',\n",
		baseURL, built, sample, built, config.RepoConfigName, built)
}

// minRefsToInfer is how many absolute references index.html must contain before
// the base URL can be inferred from them. Below this the sample is too small to
// tell a base path from an ordinary directory.
const minRefsToInfer = 3

// dominantShare is the fraction of references that must share a first path
// segment for that segment to be read as the base URL.
//
// A root-mounted Docusaurus site scatters its references across /assets, /img,
// /docs, and /blog, so no single segment comes close. A site built for
// /my-project/ puts every single reference under that one segment. The gap
// between those two distributions is enormous, so the exact threshold barely
// matters; 0.6 sits comfortably in the middle and tolerates a stray
// hand-written link or two.
const dominantShare = 0.6

// inferBaseURL works out what base URL a built site actually used, by looking
// at the first path segment of its absolute references.
//
// The obvious implementation — longest common prefix — is wrong in both
// directions. A single hand-written href="/" in a footer collapses the prefix
// to "/" and hides a real mismatch, while a site whose every asset happens to
// live under /assets/ reports its base URL as "/assets/". Counting segments
// instead is robust to both.
func inferBaseURL(refs []string) string {
	counts := map[string]int{}
	for _, ref := range refs {
		trimmed := strings.Trim(ref, "/")
		if trimmed == "" {
			// A bare "/" is a link to the site root; it says nothing about the
			// base path, but it does count towards the total.
			continue
		}
		first, _, _ := strings.Cut(trimmed, "/")
		counts[first]++
	}

	top, topCount := "", 0
	for seg, n := range counts {
		if n > topCount {
			top, topCount = seg, n
		}
	}

	if topCount < 2 || float64(topCount)/float64(len(refs)) < dominantShare {
		return "/"
	}
	return "/" + top + "/"
}

// routeUnder reports whether any reference that is *not* an asset lies under prefix.
//
// The second half of the corroboration. `assetsUnder` alone asks whether the assets share
// the inferred prefix, which cannot fail when the inferred prefix *is* the asset directory:
// a site built at "/" whose index.html is mostly /assets/css/styles.css infers "/assets/",
// and then "are the assets under /assets/" is trivially yes. Checking only that would read
// the same evidence twice and refuse a plain Docusaurus site built at the root with a
// built-in base URL of "/assets/" — a value no site has ever been built for.
//
// A real base prefix contains the routes as well: at "/zrok/" the stylesheet is at
// /zrok/assets/… *and* a page is at /zrok/docs/intro. Requiring one non-asset reference
// under the prefix is what makes the two signals independent.
func routeUnder(refs []string, prefix string) bool {
	assets := map[string]bool{}
	for _, ref := range assetRefs(refs) {
		assets[ref] = true
	}
	for _, ref := range refs {
		if assets[ref] {
			continue
		}
		if strings.HasPrefix(ref, prefix) {
			return true
		}
	}
	return false
}
