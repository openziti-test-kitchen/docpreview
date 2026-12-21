package daemon

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestReportServedThroughSignedSandboxedAddress(t *testing.T) {
	d, _, pr, _ := reportFixture(t)
	if err := d.handleRun(context.Background(), runEvent(pr, 100, "completed", "failure")); err != nil {
		t.Fatal(err)
	}
	i := NewIngress(d, nil, nil, d.log)
	h := i.Handler()
	get := func(p string) *http.Response {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		return rec.Result()
	}

	gated := "/reports/" + pr.PreviewID() + "/visual-regression-report/data/a.png"
	res := get(gated)
	if res.StatusCode != http.StatusFound {
		t.Fatalf("gated address: status %d", res.StatusCode)
	}
	signed := res.Header.Get("Location")
	if !strings.HasPrefix(signed, reportFilesRoute) || !strings.HasSuffix(signed, "/data/a.png") {
		t.Fatalf("redirect to %q", signed)
	}

	res = get(signed)
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK || string(body) != "png" {
		t.Fatalf("signed address: %d %q", res.StatusCode, body)
	}
	if csp := res.Header.Get("Content-Security-Policy"); !strings.HasPrefix(csp, "sandbox allow-scripts ") ||
		strings.Contains(csp, "allow-same-origin") {
		t.Fatalf("CSP = %q", csp)
	}

	// The token is bound to its preview and slug, and a forged one goes back through the login.
	forged := strings.Replace(signed, "/visual-regression-report/", "/other/", 1)
	if res := get(forged); res.StatusCode != http.StatusFound ||
		!strings.HasPrefix(res.Header.Get("Location"), reportsRoute) {
		t.Fatalf("forged token: %d to %q", res.StatusCode, res.Header.Get("Location"))
	}
	bare := "/reports/" + pr.PreviewID() + "/visual-regression-report"
	if res := get(bare); res.Header.Get("Location") != bare+"/" {
		t.Fatalf("address without its slash: %d to %q", res.StatusCode, res.Header.Get("Location"))
	}
	if res := get("/reports/" + pr.PreviewID() + "/missing/"); res.StatusCode != http.StatusNotFound {
		t.Fatalf("missing report: status %d", res.StatusCode)
	}
	if res := get("/reports/" + pr.PreviewID() + "/../../etc/"); res.StatusCode == http.StatusFound {
		t.Fatal("traversal was signed")
	}
}

func TestReportTokenExpires(t *testing.T) {
	s := newReportSigner()
	now := time.Now()
	tok := s.token("abc123", "vr", now)
	if !s.valid(tok, "abc123", "vr", now.Add(reportTokenTTL-time.Minute)) {
		t.Fatal("token rejected before it expired")
	}
	if s.valid(tok, "abc123", "vr", now.Add(reportTokenTTL+time.Minute)) {
		t.Fatal("token accepted after it expired")
	}
	if s.valid(tok, "abc123", "vr2", now) || newReportSigner().valid(tok, "abc123", "vr", now) {
		t.Fatal("token accepted for another report or another key")
	}
}

func TestOnlyReportFilesBypassTheLogin(t *testing.T) {
	if !openPath(reportFilesRoute + "t/p/s/") {
		t.Fatal("signed report files need no session")
	}
	if openPath(reportsRoute + "p/s/") {
		t.Fatal("the report's gated address must need a session")
	}
}
