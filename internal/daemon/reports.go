package daemon

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/netfoundry/docpreview/internal/config"
	"github.com/netfoundry/docpreview/internal/model"
	"github.com/netfoundry/docpreview/internal/scm"
	"github.com/netfoundry/docpreview/internal/store"
)

// Reports are static sites a pull request's CI produces, such as a failed visual regression run's
// HTML report, served behind the dashboard's login at /reports/<preview>/<slug>/.
//
// The repository opts in with a `reports:` list in .nfpreview.yml naming the workflow and the
// artifact. Two things can tell nfpreview a run happened:
//
//   - GitHub's workflow_run webhook, through the App webhook nfpreview already has.
//   - POST /webhook/github/run with {"repo": "owner/name", "run_id": N}, which a workflow step
//     sends itself, for instance over OpenZiti. The body names a run and nothing else. The run,
//     its pull request and its commit are looked up through the API, so a forged request can
//     only make nfpreview fetch a real report from a real run.
//
// On disk, per preview:
//
//	<data_dir>/reports/<preview>/site/<slug>/   the unzipped report, served
//	<data_dir>/reports/<preview>/meta/<slug>.json
//
// A failing run replaces the report. A passing run removes it. The comment and the dashboard link
// a report only while it is for the commit the preview shows.

const (
	maxReportZip = 512 << 20
	// maxReportBytes caps the unzipped size, so a small zip of zeros cannot fill the disk.
	maxReportBytes = 1 << 30
	maxReportFiles = 50000
)

type reportMeta struct {
	Slug      string    `json:"slug"`
	Title     string    `json:"title"`
	Workflow  string    `json:"workflow"`
	RunID     int64     `json:"run_id"`
	RunURL    string    `json:"run_url"`
	Commit    string    `json:"commit"`
	FetchedAt time.Time `json:"fetched_at"`
}

func (d *Daemon) reportsRoot(previewID string) string {
	return filepath.Join(d.cfg.ReportsDir(), previewID)
}

// reportsSiteDir holds one directory per report, served by serveReport.
func (d *Daemon) reportsSiteDir(previewID string) string {
	return filepath.Join(d.reportsRoot(previewID), "site")
}

func (d *Daemon) reportLock(previewID string) *sync.Mutex {
	mu, _ := d.reportLocks.LoadOrStore(previewID, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

// ReportRun handles a report request that did not come through a platform webhook: it looks the
// run up through the platform's API and continues as if GitHub had sent workflow_run.
func (d *Daemon) ReportRun(ctx context.Context, repo model.Repo, runID int64) error {
	client, ok := d.client(repo.Platform)
	if !ok {
		return fmt.Errorf("platform %s is not configured", repo.Platform)
	}
	runs, ok := client.(scm.RunReader)
	if !ok {
		return fmt.Errorf("platform %s cannot read CI runs", repo.Platform)
	}
	pr, run, err := runs.WorkflowRun(ctx, repo, runID)
	if err != nil {
		return err
	}
	return d.handleRun(ctx, scm.Event{Kind: scm.EventRun, PR: pr, Run: &run})
}

// handleRun fetches or drops the report a CI run carries.
func (d *Daemon) handleRun(ctx context.Context, ev scm.Event) error {
	if ev.Run == nil {
		return errors.New("run event without a run")
	}
	pr, run := ev.PR, *ev.Run
	previewID := pr.PreviewID()
	log := d.log.With("preview", previewID, "run", run.ID, "workflow", run.Path)

	client, ok := d.client(pr.Repo.Platform)
	if !ok {
		return nil
	}
	runs, ok := client.(scm.RunReader)
	if !ok {
		return nil
	}

	// Only a pull request nfpreview previews gets a report. Without this, any workflow on any
	// installed repository would leave files on this disk that no teardown ever removes.
	p, ok, err := d.findPreview(ctx, previewID)
	if err != nil {
		return err
	}
	if !ok {
		log.Debug("ignoring a run for a pull request with no preview")
		return nil
	}

	// The configuration at the run's own commit, read through the API: the run can finish before
	// nfpreview's build of the same commit has cloned anything.
	raw, err := runs.RepoFile(ctx, pr, pr.HeadSHA, config.RepoConfigName)
	if err != nil {
		return fmt.Errorf("reading %s at %s: %w", config.RepoConfigName, model.ShortSHA(pr.HeadSHA), err)
	}
	if raw == nil {
		return nil
	}
	repoCfg, err := config.ParseRepoConfig(raw)
	if err != nil {
		log.Info("ignoring a run: the repository's configuration does not parse", "error", err)
		return nil
	}
	rep, ok := repoCfg.ReportFor(run.Path)
	if !ok {
		return nil
	}

	mu := d.reportLock(previewID)
	mu.Lock()
	defer mu.Unlock()

	old, hadOld := d.readReportMeta(previewID, rep.Slug())
	// A run older than the report already served says nothing new. Re-runs keep their run ID, so an
	// equal ID is a re-run and is acted on.
	if hadOld && old.RunID > run.ID {
		log.Debug("ignoring a run older than the served report", "served_run", old.RunID)
		return nil
	}

	changed := false
	switch {
	case run.Status == "completed" && run.Conclusion == "success":
		if hadOld {
			if err := d.removeReport(previewID, rep.Slug()); err != nil {
				return err
			}
			log.Info("removed a report: a later run passed", "report", rep.Slug())
			changed = true
		}

	case run.Status != "completed" || run.Conclusion == "failure" || run.Conclusion == "timed_out":
		found, err := d.fetchReport(ctx, runs, pr, run, rep)
		if err != nil {
			return err
		}
		if !found {
			log.Info("the run has no report artifact", "artifact", rep.Artifact)
			return nil
		}
		log.Info("serving a report", "report", rep.Slug(), "commit", model.ShortSHA(pr.HeadSHA))
		changed = true

	default:
		// cancelled, skipped, neutral and the like say nothing about the change.
		return nil
	}

	// Edit the comment now if the preview already shows this commit. A preview still building
	// this commit picks the report up when it reports ready.
	if changed && p.State == scm.StateReady && p.Commit == pr.HeadSHA && p.URL != "" {
		d.announce(scm.Report{
			PR: p.PR, PreviewID: previewID, State: scm.StateReady, URL: p.URL, Name: p.Name,
			Commit: p.Commit, Duration: d.buildDuration(ctx, previewID, p.Commit), UpdatedAt: time.Now(),
		})
	}
	return nil
}

func (d *Daemon) findPreview(ctx context.Context, previewID string) (store.Preview, bool, error) {
	all, err := d.store.ListPreviews(ctx)
	if err != nil {
		return store.Preview{}, false, err
	}
	for _, p := range all {
		if p.PreviewID == previewID {
			return p, true, nil
		}
	}
	return store.Preview{}, false, nil
}

// buildDuration is how long the newest ready build of commit took, so a comment edited for a
// report keeps the duration the build put there.
func (d *Daemon) buildDuration(ctx context.Context, previewID, commit string) time.Duration {
	builds, err := d.store.BuildsFor(ctx, previewID)
	if err != nil {
		return 0
	}
	for _, b := range builds {
		if b.Commit == commit && b.State == string(scm.StateReady) && !b.FinishedAt.IsZero() {
			return b.FinishedAt.Sub(b.StartedAt)
		}
	}
	return 0
}

// fetchReport downloads the artifact, unzips the configured folder of it and swaps it in.
func (d *Daemon) fetchReport(ctx context.Context, runs scm.RunReader, pr model.PullRequest,
	run scm.WorkflowRun, rep config.RepoReport) (bool, error) {
	root := d.reportsRoot(pr.PreviewID())
	if err := os.MkdirAll(filepath.Join(root, "site"), 0o755); err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Join(root, "meta"), 0o755); err != nil {
		return false, err
	}

	zf, err := os.CreateTemp(root, ".download-*.zip")
	if err != nil {
		return false, err
	}
	defer os.Remove(zf.Name())
	defer zf.Close()

	found, err := runs.DownloadArtifact(ctx, pr, run.ID, rep.Artifact, zf, maxReportZip)
	if err != nil || !found {
		return found, err
	}

	staging, err := os.MkdirTemp(root, ".staging-")
	if err != nil {
		return true, err
	}
	defer os.RemoveAll(staging)

	if err := unzipReport(zf, staging, rep.Dir); err != nil {
		return true, fmt.Errorf("unpacking artifact %q: %w", rep.Artifact, err)
	}

	dst := filepath.Join(root, "site", rep.Slug())
	retired := staging + ".old"
	if err := os.Rename(dst, retired); err != nil && !os.IsNotExist(err) {
		return true, err
	}
	if err := os.Rename(staging, dst); err != nil {
		return true, err
	}
	os.RemoveAll(retired)

	meta := reportMeta{
		Slug: rep.Slug(), Title: rep.TitleOrDefault(), Workflow: run.Path, RunID: run.ID,
		RunURL: run.HTMLURL, Commit: pr.HeadSHA, FetchedAt: time.Now().UTC(),
	}
	return true, d.writeReportMeta(pr.PreviewID(), meta)
}

// unzipReport extracts the entries of the zip under dir (all of it when dir is empty) into dst,
// with dir stripped from their paths.
//
// The zip is the output of somebody's workflow, so it is treated as hostile: no entry may land
// outside dst, only regular files and directories are written (no symlinks), and both the total
// size and the file count are capped.
func unzipReport(f *os.File, dst, dir string) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	zr, err := zip.NewReader(f, info.Size())
	if err != nil {
		return err
	}

	prefix := ""
	if dir != "" {
		prefix = strings.Trim(path.Clean(dir), "/") + "/"
	}

	var total int64
	files := 0
	for _, e := range zr.File {
		name := strings.ReplaceAll(e.Name, `\`, "/")
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		rel := strings.TrimPrefix(name, prefix)
		if rel == "" {
			continue
		}
		clean := path.Clean("/" + rel)[1:]
		if clean == "" || clean != strings.TrimSuffix(rel, "/") {
			return fmt.Errorf("entry %q has an unsafe path", e.Name)
		}
		target := filepath.Join(dst, filepath.FromSlash(clean))

		mode := e.Mode()
		switch {
		case mode.IsDir():
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		case !mode.IsRegular():
			continue
		}

		files++
		if files > maxReportFiles {
			return fmt.Errorf("more than %d files", maxReportFiles)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		n, err := extractFile(e, target, maxReportBytes-total)
		if err != nil {
			return err
		}
		total += n
	}
	if files == 0 {
		if dir != "" {
			return fmt.Errorf("no files under %q", dir)
		}
		return errors.New("no files")
	}
	return nil
}

func extractFile(e *zip.File, target string, budget int64) (int64, error) {
	rc, err := e.Open()
	if err != nil {
		return 0, err
	}
	defer rc.Close()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(out, io.LimitReader(rc, budget+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return n, err
	}
	if n > budget {
		return n, fmt.Errorf("unpacks to more than %d bytes", int64(maxReportBytes))
	}
	return n, nil
}

func (d *Daemon) metaPath(previewID, slug string) string {
	return filepath.Join(d.reportsRoot(previewID), "meta", slug+".json")
}

func (d *Daemon) readReportMeta(previewID, slug string) (reportMeta, bool) {
	raw, err := os.ReadFile(d.metaPath(previewID, slug))
	if err != nil {
		return reportMeta{}, false
	}
	var m reportMeta
	if json.Unmarshal(raw, &m) != nil {
		return reportMeta{}, false
	}
	return m, true
}

func (d *Daemon) writeReportMeta(previewID string, m reportMeta) error {
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	p := d.metaPath(previewID, m.Slug)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// removeReport deletes the record first, so a crash in between leaves files nothing links.
func (d *Daemon) removeReport(previewID, slug string) error {
	if err := os.Remove(d.metaPath(previewID, slug)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.RemoveAll(filepath.Join(d.reportsSiteDir(previewID), slug))
}

// reportMetas lists the reports served for a preview, sorted by slug.
func (d *Daemon) reportMetas(previewID string) []reportMeta {
	entries, err := os.ReadDir(filepath.Join(d.reportsRoot(previewID), "meta"))
	if err != nil {
		return nil
	}
	var out []reportMeta
	for _, e := range entries {
		slug, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || e.IsDir() {
			continue
		}
		if m, ok := d.readReportMeta(previewID, slug); ok {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slug < out[j].Slug })
	return out
}

// reportLinks are the links to the reports for commit, under the dashboard at base. Empty base
// gives paths, which serve the dashboard's own page.
func (d *Daemon) reportLinks(previewID, commit, base string) []scm.Link {
	if commit == "" {
		return nil
	}
	var links []scm.Link
	for _, m := range d.reportMetas(previewID) {
		if m.Commit != commit {
			continue
		}
		links = append(links, scm.Link{Title: m.Title, URL: reportURL(base, previewID, m.Slug)})
	}
	return links
}
