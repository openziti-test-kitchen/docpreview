package daemon

import (
	"strings"
	"testing"

	goaway "github.com/TwiN/go-away"

	"github.com/netfoundry/docpreview/internal/model"
)

// ziti-console#1054: branch fix-missing-console-assets built, then zrok refused its name. The
// daemon must choose a name zrok accepts for the preview and for each build share, because the
// rows, teardown and the name ledger all use the name the daemon chose.
func TestZrokNamesAvoidTheProfanityFilter(t *testing.T) {
	_, d, _ := testIngress(t, &fakeClient{})
	d.cfg.Exposer.Kind = "zrok2"
	d.cfg.Exposer.Zrok.NameTemplate = "{{.Repo.Name}}-{{.Name}}"

	pr := model.PullRequest{
		Repo:    model.Repo{Platform: model.PlatformGitHub, Owner: "openziti", Name: "ziti-console"},
		Number:  1054,
		Branch:  "fix-missing-console-assets",
		HeadSHA: "057786e0000000000000000000000000000000",
	}
	name, err := d.previewName(pr)
	if err != nil {
		t.Fatal(err)
	}
	if goaway.IsProfane(name) {
		t.Errorf("preview name %q would be refused by zrok", name)
	}
	if !strings.Contains(name, "ziti-console-fix-missing-console-") {
		t.Errorf("preview name %q lost the words zrok accepts", name)
	}
	if again, _ := d.previewName(pr); again != name {
		t.Errorf("preview name changed between calls: %q then %q", name, again)
	}

	build := d.buildShareName(name, pr.HeadSHA)
	if goaway.IsProfane(build) {
		t.Errorf("build share name %q would be refused by zrok", build)
	}
	if want := name + "-" + model.ShortSHA(pr.HeadSHA); build != want {
		t.Errorf("a clean build share name was renamed: %q, want %q", build, want)
	}
}

// Only zrok filters names. Another exposer keeps the name its template renders.
func TestOtherExposersKeepTheirNames(t *testing.T) {
	_, d, _ := testIngress(t, &fakeClient{})
	d.cfg.Exposer.Kind = "local"
	if got := d.exposerName("docs-fix-assets"); got != "docs-fix-assets" {
		t.Errorf("the local exposer renamed docs-fix-assets to %q", got)
	}
}
