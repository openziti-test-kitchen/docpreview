package pipeline

import (
	"github.com/netfoundry/docpreview/internal/model"
)

// buildCacheDir is where a repository's build cache volume is mounted in the build container.
//
// Outside /cache on purpose. asUser chowns everything under /cache/* that the build's uid does
// not own, and a pull request mounts this volume read-only, where that chown fails and fills the
// log with errors.
const buildCacheDir = "/nfpreview/build-cache"

// buildCacheMount is the repository's build cache: what the framework keeps in
// node_modules/.cache between builds.
//
// # Why
//
// Docusaurus keeps its webpack or Rspack cache in node_modules/.cache, and node_modules is an
// anonymous volume deleted with the container (see createArgs). So every build compiled every
// page from nothing. On openziti/ziti-doc that is 8m44s on the build host, and the same build
// with a warm cache is a fraction of it: 241s cold against 64s for a pull request that starts
// from main's cache, measured at 2 CPUs.
//
// # Who writes it
//
// Only a branch preview, which is a push to the repository's own branch and so comes from
// someone with write access. A pull request reads it and never writes it: the mount is
// read-only. Unlike a package cache, nothing checks this one against a hash, so a pull request
// that could write it could put compiled code into every later preview of the repository.
//
// # How it is kept
//
// One snapshot directory per save, and a `current` symlink that is swapped with a rename. A build
// reading the cache resolves the link once and copies from that snapshot, so a save that lands
// mid-copy does not mix two snapshots. buildCacheRestore and buildCacheSave are the two halves.
func buildCacheMount(pr model.PullRequest) ([]string, error) {
	fields := []string{"type=volume", "source=" + CacheVolume(CacheScope(pr), "build"), "target=" + buildCacheDir}
	if !pr.IsBranch() {
		fields = append(fields, "readonly")
	}
	mount, err := mountSpec(fields...)
	if err != nil {
		return nil, err
	}
	return []string{"--mount", mount}, nil
}

// buildCacheRestore copies the repository's last saved build cache into node_modules/.cache.
//
// After the install, not before it: `npm ci` deletes node_modules, .cache included.
//
// It always exits 0. A missing or broken cache costs a cold build, never a failed one, so a copy
// that fails part way empties what it wrote rather than leave a half cache behind.
func buildCacheRestore(containerDir string) string {
	return buildCacheRestoreFrom(buildCacheDir, containerDir)
}

// buildCacheRestoreFrom is buildCacheRestore with the cache directory as an argument, for a test.
func buildCacheRestoreFrom(cacheDir, containerDir string) string {
	dst := shellQuote(containerDir + "/node_modules/.cache")
	src := shellQuote(cacheDir + "/current")
	return `{ if [ -L ` + src + ` ] && s=$(readlink -f ` + src + `) && [ -d "$s" ]; then ` +
		`echo "$ restoring the build cache saved by the branch preview"; ` +
		`mkdir -p ` + dst + ` && cp -a "$s/." ` + dst + `/ || ` +
		`{ echo "$ restoring the build cache failed; building without it"; rm -rf ` + dst + `; }; fi; true; }`
}

// buildCacheSave keeps this build's node_modules/.cache for the builds that come after it.
//
// Only in a branch preview's build (see buildCacheMount), and only after the build succeeded: it
// is chained after the build with &&. It always exits 0, so the build's status is what the
// container reports.
//
// The new snapshot is complete before `current` points at it, and the older snapshots are removed
// after. A pull request that resolved the old link just before the swap and is still copying from
// it loses its copy and builds cold; buildCacheRestore cleans that up.
func buildCacheSave(containerDir string) string {
	return buildCacheSaveTo(buildCacheDir, containerDir)
}

// buildCacheSaveTo is buildCacheSave with the cache directory as an argument, for a test.
func buildCacheSaveTo(cacheDir, containerDir string) string {
	src := shellQuote(containerDir + "/node_modules/.cache")
	d := shellQuote(cacheDir)
	return `{ if [ -d ` + src + ` ] && [ -w ` + d + ` ]; then ` +
		`echo "$ saving the build cache for pull requests"; ` +
		`n=snap-$(date +%s)-$$; ` +
		`if cp -a ` + src + ` ` + d + `/"$n" && ln -sfn "$n" ` + d + `/current.new && mv -Tf ` + d + `/current.new ` + d + `/current; then ` +
		`for o in ` + d + `/snap-*; do [ "$o" = ` + d + `/"$n" ] || rm -rf "$o"; done; ` +
		`else echo "$ saving the build cache failed"; rm -rf ` + d + `/"$n" ` + d + `/current.new; fi; fi; true; }`
}
