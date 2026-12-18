package pipeline

import (
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/netfoundry/docpreview/internal/config"
	"github.com/netfoundry/docpreview/internal/model"
)

// argsFor is the docker create command line for a pull request, or a branch preview when
// number is 0.
func argsFor(t *testing.T, number int) []string {
	t.Helper()
	b := &Builder{
		defaults: config.BuildDefaults{Driver: "docker", Image: "node:24-bookworm"},
		log:      slog.New(slog.DiscardHandler),
	}
	cfg := config.RepoConfig{}
	cfg.Build.Output = "build"
	cfg.Build.Command = "npm run build"
	pr := model.PullRequest{Repo: model.Repo{Platform: model.PlatformGitHub, Owner: "acme", Name: "docs"},
		Number: number, Branch: "main"}
	args, err := b.createArgs(pr, cfg, "/mnt/d/ws", "/workspace", t.TempDir(), "node:24-bookworm", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	return args
}

func buildCacheMountOf(t *testing.T, args []string) []string {
	t.Helper()
	for _, m := range mountValues(args) {
		fields := mountFields(t, m)
		if slices.Contains(fields, "target="+buildCacheDir) {
			return fields
		}
	}
	t.Fatalf("no build cache mount in %q", args)
	return nil
}

// A pull request reads the build cache and cannot write it. Nothing checks the cache against a
// hash, so a pull request that could write it could change every later preview of the repository.
func TestAPullRequestMountsTheBuildCacheReadOnly(t *testing.T) {
	fields := buildCacheMountOf(t, argsFor(t, 7))
	if !slices.Contains(fields, "readonly") {
		t.Errorf("a pull request's build cache mount is writable: %q", fields)
	}
	script := argsFor(t, 7)
	if strings.Contains(script[len(script)-1], "saving the build cache") {
		t.Error("a pull request's build saves the build cache")
	}
}

// A branch preview is a push to the repository itself, so it is the one build that saves.
func TestABranchPreviewSavesTheBuildCache(t *testing.T) {
	args := argsFor(t, 0)
	if fields := buildCacheMountOf(t, args); slices.Contains(fields, "readonly") {
		t.Errorf("a branch preview's build cache mount is read-only: %q", fields)
	}
	if !strings.Contains(args[len(args)-1], "saving the build cache") {
		t.Error("a branch preview's build does not save the build cache")
	}
}

// One volume per repository, the same one for its pull requests and its branch preview, and
// the clear-cache control removes it with the package caches.
func TestTheBuildCacheIsOneVolumePerRepository(t *testing.T) {
	pr := buildCacheMountOf(t, argsFor(t, 7))
	branch := buildCacheMountOf(t, argsFor(t, 0))
	pick := func(fields []string) string {
		for _, f := range fields {
			if strings.HasPrefix(f, "source=") {
				return strings.TrimPrefix(f, "source=")
			}
		}
		return ""
	}
	if pick(pr) == "" || pick(pr) != pick(branch) {
		t.Errorf("pull request uses %q, branch preview uses %q", pick(pr), pick(branch))
	}
	scope := CacheScope(model.PullRequest{Repo: model.Repo{Platform: model.PlatformGitHub, Owner: "acme", Name: "docs"}})
	if !slices.Contains(CacheVolumesFor(scope), pick(pr)) {
		t.Errorf("clearing the cache does not remove %s", pick(pr))
	}
}

// The restore runs after the install, because npm ci deletes node_modules and its .cache, and
// before the build, which is what reads it.
func TestTheBuildCacheIsRestoredBetweenInstallAndBuild(t *testing.T) {
	args := argsFor(t, 0)
	script := args[len(args)-1]
	install := strings.Index(script, "npm install")
	restore := strings.Index(script, "restoring the build cache")
	build := strings.Index(script, "npm run build")
	save := strings.Index(script, "saving the build cache")
	if install < 0 || !(install < restore && restore < build && build < save) {
		t.Errorf("want install < restore < build < save, got %d %d %d %d", install, restore, build, save)
	}
}

// sh runs a script the way the container does and returns its output and exit status.
func sh(t *testing.T, script string) (string, int) {
	t.Helper()
	out, err := exec.Command("sh", "-c", script).CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), code
}

// The two scripts, run for real: a branch preview saves, a pull request restores what it saved,
// a second save replaces the first, and neither script ever fails the build.
func TestTheBuildCacheScriptsRoundTrip(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs a Linux shell with real symlinks")
	}
	root := t.TempDir()
	cache := filepath.Join(root, "volume")
	main := filepath.Join(root, "main")
	pr := filepath.Join(root, "pr")
	for _, d := range []string{cache, filepath.Join(main, "node_modules/.cache/webpack"), filepath.Join(pr, "node_modules")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Nothing saved yet: the restore is a no-op that still succeeds.
	if out, code := sh(t, buildCacheRestoreFrom(cache, pr)); code != 0 || strings.Contains(out, "restoring") {
		t.Fatalf("restore with no cache: exit %d, %q", code, out)
	}

	write := func(v string) {
		if err := os.WriteFile(filepath.Join(main, "node_modules/.cache/webpack/0.pack"), []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("first")
	if out, code := sh(t, buildCacheSaveTo(cache, main)); code != 0 || !strings.Contains(out, "saving") {
		t.Fatalf("first save: exit %d, %q", code, out)
	}
	write("second")
	if out, code := sh(t, buildCacheSaveTo(cache, main)); code != 0 {
		t.Fatalf("second save: exit %d, %q", code, out)
	}

	snaps, _ := filepath.Glob(filepath.Join(cache, "snap-*"))
	if len(snaps) != 1 {
		t.Errorf("want one snapshot after two saves, got %q", snaps)
	}

	if out, code := sh(t, buildCacheRestoreFrom(cache, pr)); code != 0 || !strings.Contains(out, "restoring") {
		t.Fatalf("restore: exit %d, %q", code, out)
	}
	got, err := os.ReadFile(filepath.Join(pr, "node_modules/.cache/webpack/0.pack"))
	if err != nil || string(got) != "second" {
		t.Errorf("restored %q, %v; want the second save", got, err)
	}

	// A read-only cache, which is what a pull request has: the save does nothing and succeeds.
	if err := os.Chmod(cache, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(cache, 0o755)
	if os.Getuid() != 0 {
		if out, code := sh(t, buildCacheSaveTo(cache, main)); code != 0 || strings.Contains(out, "saving") {
			t.Errorf("save into a read-only cache: exit %d, %q", code, out)
		}
	}
}

// A failed build saves nothing: the save is chained after the build with &&.
func TestAFailedBuildDoesNotSaveTheBuildCache(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs a Linux shell with real symlinks")
	}
	root := t.TempDir()
	cache := filepath.Join(root, "volume")
	main := filepath.Join(root, "main")
	if err := os.MkdirAll(filepath.Join(main, "node_modules/.cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	_, code := sh(t, "false && "+buildCacheSaveTo(cache, main))
	if code == 0 {
		t.Error("a failed build exited 0")
	}
	if snaps, _ := filepath.Glob(filepath.Join(cache, "snap-*")); len(snaps) != 0 {
		t.Errorf("a failed build saved %q", snaps)
	}
}
