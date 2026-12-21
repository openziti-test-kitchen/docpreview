package config

import (
	"strings"
	"testing"
)

func TestParseRepoConfigReports(t *testing.T) {
	cfg, err := ParseRepoConfig([]byte(`
reports:
  - workflow: visual-regression.yml
    artifact: Visual-Regression-Report
    dir: playwright-report
    title: Visual diff
  - workflow: lighthouse.yml
    artifact: lighthouse
`))
	if err != nil {
		t.Fatal(err)
	}
	r, ok := cfg.ReportFor(".github/workflows/visual-regression.yml")
	if !ok || r.Slug() != "visual-regression-report" || r.TitleOrDefault() != "Visual diff" || r.Dir != "playwright-report" {
		t.Fatalf("report = %+v, %v", r, ok)
	}
	r, ok = cfg.ReportFor(".github/workflows/lighthouse.yml")
	if !ok || r.TitleOrDefault() != "lighthouse" {
		t.Fatalf("report = %+v, %v", r, ok)
	}
	if _, ok := cfg.ReportFor(".github/workflows/other.yml"); ok {
		t.Fatal("matched an unconfigured workflow")
	}
	if cfg.Build.Dir != "." {
		t.Fatalf("defaults lost: build.dir = %q", cfg.Build.Dir)
	}
}

func TestParseRepoConfigRejectsBadReports(t *testing.T) {
	for name, tc := range map[string]struct{ yaml, want string }{
		"workflow path": {"reports:\n  - {workflow: ../x.yml, artifact: a}\n", "reports[0].workflow"},
		"artifact":      {"reports:\n  - {workflow: x.yml, artifact: 'a b'}\n", "reports[0].artifact"},
		"dir escape":    {"reports:\n  - {workflow: x.yml, artifact: a, dir: ../up}\n", "reports[0].dir"},
		"duplicate":     {"reports:\n  - {workflow: x.yml, artifact: a}\n  - {workflow: y.yml, artifact: A}\n", "listed twice"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseRepoConfig([]byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}
