package daemon

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/netfoundry/docpreview/internal/model"
	"github.com/netfoundry/docpreview/internal/scm"
	"github.com/netfoundry/docpreview/internal/store"
)

type runClient struct {
	*fakeClient

	mu        sync.Mutex
	config    string
	artifacts map[string][]byte
	downloads int
	run       scm.WorkflowRun
	runPR     model.PullRequest
}

func (c *runClient) WorkflowRun(_ context.Context, _ model.Repo, _ int64) (model.PullRequest, scm.WorkflowRun, error) {
	return c.runPR, c.run, nil
}

func (c *runClient) RepoFile(_ context.Context, _ model.PullRequest, _, path string) ([]byte, error) {
	if path != ".nfpreview.yml" || c.config == "" {
		return nil, nil
	}
	return []byte(c.config), nil
}

func (c *runClient) DownloadArtifact(_ context.Context, _ model.PullRequest, _ int64, name string,
	w io.Writer, _ int64) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	raw, ok := c.artifacts[name]
	if !ok {
		return false, nil
	}
	c.downloads++
	_, err := w.Write(raw)
	return true, err
}

const reportConfig = `
reports:
  - workflow: visual-regression.yml
    artifact: visual-regression-report
    dir: playwright-report
    title: Visual diff
`

func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(w, body)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func reportFixture(t *testing.T) (*Daemon, *runClient, model.PullRequest, string) {
	t.Helper()
	base := &fakeClient{}
	_, d, st := testIngress(t, base)
	d.cfg.DashboardURL = "https://dash.example.test/"
	rc := &runClient{fakeClient: base, config: reportConfig, artifacts: map[string][]byte{
		"visual-regression-report": zipOf(t, map[string]string{
			"playwright-report/index.html":    "<h1>diff</h1>",
			"playwright-report/data/a.png":    "png",
			"test-results/ignored/actual.png": "png",
		}),
	}}
	d.SetClient(model.PlatformGitHub, rc)

	pr := model.PullRequest{
		Repo:   model.Repo{Platform: model.PlatformGitHub, Owner: "openziti", Name: "ziti-doc"},
		Number: 7, Branch: "feature", HeadSHA: "abc1234def",
	}
	url := "https://feature-ziti-doc.example.test/docs/"
	if err := st.SavePreview(context.Background(), store.Preview{
		PreviewID: pr.PreviewID(), PR: pr, Name: "feature-ziti-doc", URL: url, BaseURL: "/docs/",
		ArtifactDir: t.TempDir(), Commit: pr.HeadSHA, State: scm.StateReady, UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	return d, rc, pr, url
}

func runEvent(pr model.PullRequest, id int64, status, conclusion string) scm.Event {
	return scm.Event{Kind: scm.EventRun, PR: pr, Run: &scm.WorkflowRun{
		ID: id, Path: ".github/workflows/visual-regression.yml", Status: status, Conclusion: conclusion,
	}}
}

func waitForLinks(t *testing.T, c *fakeClient, want int) scm.Report {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		n := len(c.reports)
		var last scm.Report
		if n > 0 {
			last = c.reports[n-1]
		}
		c.mu.Unlock()
		if n > 0 && len(last.Links) == want {
			return last
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no published report with %d links", want)
	return scm.Report{}
}

func TestFailedRunServesReportAndLinksIt(t *testing.T) {
	d, rc, pr, _ := reportFixture(t)
	ctx := context.Background()

	if err := d.handleRun(ctx, runEvent(pr, 100, "completed", "failure")); err != nil {
		t.Fatal(err)
	}

	site := filepath.Join(d.reportsSiteDir(pr.PreviewID()), "visual-regression-report")
	if b, err := os.ReadFile(filepath.Join(site, "index.html")); err != nil || string(b) != "<h1>diff</h1>" {
		t.Fatalf("index.html = %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(site, "data", "a.png")); err != nil {
		t.Fatalf("data/a.png missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(site, "..", "test-results")); err == nil {
		t.Fatal("files outside dir were extracted")
	}

	r := waitForLinks(t, rc.fakeClient, 1)
	want := "/reports/" + pr.PreviewID() + "/visual-regression-report/"
	if r.Links[0].URL != "https://dash.example.test"+want || r.Links[0].Title != "Visual diff" {
		t.Fatalf("link = %+v, want the dashboard's %s", r.Links[0], want)
	}

	st, err := d.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Previews) != 1 || len(st.Previews[0].Reports) != 1 || st.Previews[0].Reports[0].URL != want {
		t.Fatalf("status reports = %+v", st.Previews)
	}
}

func TestPassingRunRemovesReportAndOlderRunIsIgnored(t *testing.T) {
	d, rc, pr, _ := reportFixture(t)
	ctx := context.Background()

	if err := d.handleRun(ctx, runEvent(pr, 100, "completed", "failure")); err != nil {
		t.Fatal(err)
	}
	waitForLinks(t, rc.fakeClient, 1)

	// An older run arriving late changes nothing.
	if err := d.handleRun(ctx, runEvent(pr, 99, "completed", "success")); err != nil {
		t.Fatal(err)
	}
	if len(d.reportMetas(pr.PreviewID())) != 1 {
		t.Fatal("an older passing run removed a newer report")
	}

	if err := d.handleRun(ctx, runEvent(pr, 101, "completed", "success")); err != nil {
		t.Fatal(err)
	}
	if len(d.reportMetas(pr.PreviewID())) != 0 {
		t.Fatal("a passing run left the report in place")
	}
	if _, err := os.Stat(filepath.Join(d.reportsSiteDir(pr.PreviewID()), "visual-regression-report")); err == nil {
		t.Fatal("report files left behind")
	}
	waitForLinks(t, rc.fakeClient, 0)
}

func TestRunIgnoredWithoutPreviewOrConfig(t *testing.T) {
	d, rc, pr, _ := reportFixture(t)
	ctx := context.Background()

	other := pr
	other.Number = 8
	if err := d.handleRun(ctx, runEvent(other, 100, "completed", "failure")); err != nil {
		t.Fatal(err)
	}

	rc.config = "build:\n  dir: www\n"
	if err := d.handleRun(ctx, runEvent(pr, 100, "completed", "failure")); err != nil {
		t.Fatal(err)
	}

	cancelled := runEvent(pr, 100, "completed", "cancelled")
	rc.config = reportConfig
	if err := d.handleRun(ctx, cancelled); err != nil {
		t.Fatal(err)
	}
	if rc.downloads != 0 {
		t.Fatalf("downloaded %d artifacts, want 0", rc.downloads)
	}
}

func TestReportLinkHiddenForAnotherCommit(t *testing.T) {
	d, _, pr, _ := reportFixture(t)
	if err := d.handleRun(context.Background(), runEvent(pr, 100, "completed", "failure")); err != nil {
		t.Fatal(err)
	}
	if got := d.reportLinks(pr.PreviewID(), "fffffff000", ""); len(got) != 0 {
		t.Fatalf("links for another commit = %+v", got)
	}
}

func TestTeardownRemovesReports(t *testing.T) {
	d, _, pr, _ := reportFixture(t)
	ctx := context.Background()
	if err := d.handleRun(ctx, runEvent(pr, 100, "completed", "failure")); err != nil {
		t.Fatal(err)
	}
	_ = d.teardown(ctx, pr, pr.PreviewID())
	if _, err := os.Stat(d.reportsRoot(pr.PreviewID())); !os.IsNotExist(err) {
		t.Fatalf("reports left after teardown: %v", err)
	}
}

func TestRunHookLooksTheRunUp(t *testing.T) {
	base := &fakeClient{}
	ingress, d, st := testIngress(t, base)
	_ = st
	rc := &runClient{fakeClient: base}
	d.SetClient(model.PlatformGitHub, rc)

	for _, body := range []string{`{}`, `{"repo":"x","run_id":1}`, `{"repo":"a/b","run_id":0}`, `nope`} {
		if rec := post(t, ingress.Handler(), "/webhook/github/run", []byte(body)); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", body, rec.Code)
		}
	}
	rec := post(t, ingress.Handler(), "/webhook/github/run", []byte(`{"repo":"openziti/ziti-doc","run_id":5}`))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d, want 202", rec.Code)
	}
}

func TestUnzipReportRefusesUnsafeEntries(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"parent":   {"r/../../evil.txt": "x"},
		"empty":    {"other/index.html": "x"},
		"absolute": {"r//abs.txt": "x"},
	} {
		t.Run(name, func(t *testing.T) {
			f := filepath.Join(t.TempDir(), "a.zip")
			if err := os.WriteFile(f, zipOf(t, files), 0o644); err != nil {
				t.Fatal(err)
			}
			zf, err := os.Open(f)
			if err != nil {
				t.Fatal(err)
			}
			defer zf.Close()
			dst := t.TempDir()
			if err := unzipReport(zf, dst, "r"); err == nil {
				t.Fatal("want an error")
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(dst), "evil.txt")); err == nil {
				t.Fatal("wrote outside the destination")
			}
		})
	}
}

func TestUnzipReportSkipsSymlinks(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	h := &zip.FileHeader{Name: "link"}
	h.SetMode(os.ModeSymlink | 0o777)
	w, _ := zw.CreateHeader(h)
	io.WriteString(w, "/etc/passwd")
	w, _ = zw.Create("index.html")
	io.WriteString(w, "ok")
	zw.Close()

	f := filepath.Join(t.TempDir(), "a.zip")
	os.WriteFile(f, buf.Bytes(), 0o644)
	zf, _ := os.Open(f)
	defer zf.Close()
	dst := t.TempDir()
	if err := unzipReport(zf, dst, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dst, "link")); err == nil {
		t.Fatal("symlink entry was written")
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "index.html")); !strings.Contains(string(b), "ok") {
		t.Fatal("index.html missing")
	}
}
