package expose

import (
	"strings"
	"testing"
)

// Two previews that render to one name, publishing at once. The first claim holds the name
// until it is released, so the second is refused as if the first were already live, rather
// than racing it to the controller.
func TestClaimNameRefusesANameAnotherPreviewIsPublishing(t *testing.T) {
	z := &Zrok{live: map[string]*zrokShare{}}
	a := Spec{PreviewID: "aaa", Name: "docs"}
	b := Spec{PreviewID: "bbb", Name: "docs"}

	_, releaseA, err := z.claimName(a)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := z.claimName(b); err == nil || !strings.Contains(err.Error(), "aaa") {
		t.Fatalf("second preview's claim: err = %v, want a refusal naming aaa", err)
	}

	releaseA()
	_, releaseB, err := z.claimName(b)
	if err != nil {
		t.Fatalf("claim after release: %v", err)
	}
	releaseB()
	if len(z.reserving) != 0 {
		t.Errorf("reserving = %v after both releases, want empty", z.reserving)
	}
}

// A name live for a different preview is still refused, and a name live for this preview's
// earlier build is handed back to be withdrawn.
func TestClaimNameChecksLivePublications(t *testing.T) {
	z := &Zrok{live: map[string]*zrokShare{
		"aaa":     {name: "docs"},
		"bbb/old": {name: "guide"},
		"ccc":     {name: "other"},
	}}

	if _, _, err := z.claimName(Spec{PreviewID: "zzz", Name: "docs"}); err == nil {
		t.Error("claimed a name live for a different preview")
	}

	superseded, release, err := z.claimName(Spec{PreviewID: "bbb", BuildID: "new", Name: "guide"})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if len(superseded) != 1 || superseded[0] != "bbb/old" {
		t.Errorf("superseded = %v, want [bbb/old]", superseded)
	}
}

// A release only gives up a claim its own call made. A later claim by this same preview
// replaced it, and the earlier release must not free the name under the later one.
func TestClaimNameReleaseKeepsALaterClaim(t *testing.T) {
	z := &Zrok{live: map[string]*zrokShare{}}

	_, first, err := z.claimName(Spec{PreviewID: "aaa", BuildID: "1", Name: "docs"})
	if err != nil {
		t.Fatal(err)
	}
	_, second, err := z.claimName(Spec{PreviewID: "aaa", BuildID: "2", Name: "docs"})
	if err != nil {
		t.Fatal(err)
	}
	first()
	if _, _, err := z.claimName(Spec{PreviewID: "bbb", Name: "docs"}); err == nil {
		t.Error("another preview claimed the name while aaa/2 still held it")
	}
	second()
}

// reapName runs after a failed create. It must never delete a share this process is serving,
// even one bound to the very name it is looking for.
func TestReapNameSkipsALiveShare(t *testing.T) {
	const mine = "inst"
	endpoints := []string{"https://docs.shares.example"}
	target := stampTag(mine, "aaa")

	if reapNameTarget(mine, "docs", map[string]bool{"tok": true}, "tok", target, endpoints) {
		t.Error("reapName would delete a share this process is serving")
	}
	if !reapNameTarget(mine, "docs", map[string]bool{}, "tok", target, endpoints) {
		t.Error("reapName would leave an orphan of ours bound to the name")
	}
	if reapNameTarget(mine, "docs", map[string]bool{}, "tok", stampTag("someone-else", "aaa"), endpoints) {
		t.Error("reapName would delete another installation's share")
	}
	if reapNameTarget(mine, "guide", map[string]bool{}, "tok", target, endpoints) {
		t.Error("reapName would delete a share bound to a different name")
	}
}

// Two publishes of one preview hold one name at once: two builds of one commit share a name.
// When the later one finishes, the earlier one still holds the name against other previews.
func TestClaimNameReleaseKeepsAnEarlierClaim(t *testing.T) {
	z := &Zrok{live: map[string]*zrokShare{}}

	_, first, err := z.claimName(Spec{PreviewID: "aaa", BuildID: "1", Name: "docs"})
	if err != nil {
		t.Fatal(err)
	}
	_, second, err := z.claimName(Spec{PreviewID: "aaa", BuildID: "2", Name: "docs"})
	if err != nil {
		t.Fatal(err)
	}
	second()
	if _, _, err := z.claimName(Spec{PreviewID: "bbb", Name: "docs"}); err == nil {
		t.Error("bbb claimed the name while aaa/1 still held it")
	}
	first()
	if len(z.reserving) != 0 {
		t.Errorf("reserving = %v after both releases, want empty", z.reserving)
	}
}

// A failed publish reclaims its name with reapName only when no other publication of the
// preview holds it, because that one's share may be created and not yet live.
func TestSharedClaimSeesAnotherPublication(t *testing.T) {
	z := &Zrok{live: map[string]*zrokShare{}}

	_, first, _ := z.claimName(Spec{PreviewID: "aaa", BuildID: "1", Name: "docs"})
	if z.sharedClaim("docs") {
		t.Error("one claim reported as shared")
	}
	_, second, _ := z.claimName(Spec{PreviewID: "aaa", BuildID: "2", Name: "docs"})
	if !z.sharedClaim("docs") {
		t.Error("two claims of one name not reported as shared")
	}
	second()
	if z.sharedClaim("docs") {
		t.Error("claim still shared after one release")
	}
	first()
}
