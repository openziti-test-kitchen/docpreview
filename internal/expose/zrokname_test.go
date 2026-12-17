package expose

import (
	"regexp"
	"testing"

	goaway "github.com/TwiN/go-away"
	"github.com/openziti/zrok/v2/rest_client_zrok/share"

	"github.com/netfoundry/docpreview/internal/model"
)

// zrokNamePattern is the controller's own check, from util.IsValidNameInNamespace.
var zrokNamePattern = regexp.MustCompile(`^[a-z0-9-]{3,63}$`)

// The name that failed ziti-console#1054 in production: the build passed, then zrok refused the
// name because "assets" contains "ass".
func TestZrokAcceptableNameReplacesARefusedName(t *testing.T) {
	const refused = "a-ziti-console-fix-missing-console-assets"
	if !goaway.IsProfane(refused) {
		t.Fatal("go-away no longer flags this name, so this test proves nothing; pick another")
	}

	got := ZrokAcceptableName(refused)
	if got == refused {
		t.Fatal("the refused name was returned unchanged")
	}
	if goaway.IsProfane(got) {
		t.Errorf("replacement %q still fails the filter", got)
	}
	if !zrokNamePattern.MatchString(got) || len(got) > model.MaxLabelLen {
		t.Errorf("replacement %q is not a name zrok accepts", got)
	}
	want := regexp.MustCompile(`^a-ziti-console-fix-missing-console-[0-9a-f]{6}$`)
	if !want.MatchString(got) {
		t.Errorf("replacement %q should keep every word before the refused one", got)
	}
	if again := ZrokAcceptableName(refused); again != got {
		t.Errorf("not deterministic: %q then %q; the URL would change on every build", got, again)
	}
}

func TestZrokAcceptableNameKeepsACleanName(t *testing.T) {
	for _, name := range []string{"a-ziti-console-main", "docs-fix-classes", "a-zrok-nfpreview-abc1234"} {
		if got := ZrokAcceptableName(name); got != name {
			t.Errorf("%q was renamed to %q; renaming a clean name moves a live URL", name, got)
		}
	}
}

// Two branches that differ only in the refused word must not share a replacement.
func TestZrokAcceptableNameKeepsNamesApart(t *testing.T) {
	a := ZrokAcceptableName("a-docs-fix-assets")
	b := ZrokAcceptableName("a-docs-fix-asses")
	if a == b {
		t.Errorf("both became %q", a)
	}
}

func TestZrokAcceptableNameWhenTheFirstWordIsRefused(t *testing.T) {
	got := ZrokAcceptableName("assets")
	if goaway.IsProfane(got) || !zrokNamePattern.MatchString(got) {
		t.Errorf("replacement %q is not a name zrok accepts", got)
	}
}

func TestNameRefusedIsRecognised(t *testing.T) {
	refused := &share.CreateShareNameConflict{
		Payload: "'a-x-assets' is not a valid share name; failed profanity or DNS check"}
	if !isNameRefused(refused) {
		t.Error("the profanity 409 was not recognised")
	}
	if isNameRefused(&share.CreateShareNameConflict{}) {
		t.Error("an existing name was read as refused")
	}
}
