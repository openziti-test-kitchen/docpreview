package expose

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestTheLedgerRecordsAndForgetsNames(t *testing.T) {
	l := &nameLedger{dir: t.TempDir()}
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	if err := l.record("a-docs-main", "inst1", now); err != nil {
		t.Fatal(err)
	}
	if err := l.record("a-docs-pr", "inst1", now); err != nil {
		t.Fatal(err)
	}
	if err := l.forget("a-docs-pr"); err != nil {
		t.Fatal(err)
	}

	got, err := l.read()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]ledgerEntry{"a-docs-main": {Instance: "inst1", Touched: now}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ledger = %v, want %v", got, want)
	}
	if _, err := os.Stat(filepath.Join(l.dir, nameLedgerFile+".lock")); !os.IsNotExist(err) {
		t.Fatalf("the lock file was left behind: %v", err)
	}
}

func TestAMissingLedgerIsEmpty(t *testing.T) {
	got, err := (&nameLedger{dir: t.TempDir()}).read()
	if err != nil || len(got) != 0 {
		t.Fatalf("read = %v, %v; want an empty ledger", got, err)
	}
}

func TestAnUnreadableLedgerIsRefusedNotReset(t *testing.T) {
	l := &nameLedger{dir: t.TempDir()}
	if err := os.WriteFile(l.path(), []byte("{torn"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := l.read(); err == nil {
		t.Fatal("read accepted a torn ledger")
	}
	if err := l.record("a-x", "inst1", time.Now()); err == nil {
		t.Fatal("record overwrote a torn ledger")
	}
	b, _ := os.ReadFile(l.path())
	if string(b) != "{torn" {
		t.Fatalf("the torn ledger was rewritten to %q", b)
	}
}

func TestTheNameSweepReleasesOnlyWhatIsSafe(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	old := now.Add(-2 * nameSweepGrace)
	fresh := now.Add(-nameSweepGrace / 2)

	ledger := map[string]ledgerEntry{
		"a-leaked":       {Instance: "mine", Touched: old},
		"a-claimed":      {Instance: "mine", Touched: old},
		"a-bound":        {Instance: "mine", Touched: old},
		"a-fresh":        {Instance: "mine", Touched: fresh},
		"a-vanished":     {Instance: "mine", Touched: old},
		"b-other-daemon": {Instance: "theirs", Touched: old},
	}
	listed := map[string]listedName{
		"a-leaked":       {},
		"a-claimed":      {},
		"a-bound":        {bound: true},
		"a-fresh":        {},
		"b-other-daemon": {},
		"a-old-claimed":  {bound: true},
		"atrium-board":   {},
	}
	claimed := map[string]bool{"a-claimed": true, "a-old-claimed": true, "a-not-listed": true}

	got := planNameSweep(ledger, listed, claimed, "mine", now)
	want := sweepPlan{
		release: []string{"a-leaked"},
		forget:  []string{"a-vanished"},
		adopt:   []string{"a-old-claimed"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("plan = %+v, want %+v", got, want)
	}
}

func TestTheNameSweepDoesNothingWithoutAnInstance(t *testing.T) {
	ledger := map[string]ledgerEntry{"a-leaked": {Instance: "", Touched: time.Time{}}}
	listed := map[string]listedName{"a-leaked": {}}
	got := planNameSweep(ledger, listed, map[string]bool{"x": true}, "", time.Now())
	if !reflect.DeepEqual(got, sweepPlan{}) {
		t.Fatalf("plan = %+v, want nothing", got)
	}
}

// "Already exists" does not make a name this installation's: another installation or tool on the
// account may hold it. Only a name this installation registered is recorded; an existing entry
// of ours is refreshed, and nobody else's is touched.
func TestTheLedgerRecordsOnlyNamesThisInstallationCreated(t *testing.T) {
	l := &nameLedger{dir: t.TempDir()}
	then := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	now := then.Add(2 * time.Hour)

	if err := l.note("strangers", "mine", false, now); err != nil {
		t.Fatal(err)
	}
	if err := l.record("ours", "mine", then); err != nil {
		t.Fatal(err)
	}
	if err := l.record("theirs", "other", then); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"ours", "theirs"} {
		if err := l.note(n, "mine", false, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.note("new", "mine", true, now); err != nil {
		t.Fatal(err)
	}

	got, err := l.read()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["strangers"]; ok {
		t.Error("recorded a name that already existed and was not ours")
	}
	if !got["ours"].Touched.Equal(now) {
		t.Errorf("our entry Touched = %v, want refreshed to %v", got["ours"].Touched, now)
	}
	if e := got["theirs"]; e.Instance != "other" || !e.Touched.Equal(then) {
		t.Errorf("another installation's entry changed: %+v", e)
	}
	if e := got["new"]; e.Instance != "mine" {
		t.Errorf("a name this installation created was not recorded: %+v", e)
	}
}

// The sweep looks again just before each release: a name in use in this process, or one a
// publish refreshed after the plan was made, is left alone.
func TestTheSweepRechecksANameBeforeReleasingIt(t *testing.T) {
	l := &nameLedger{dir: t.TempDir()}
	old := time.Now().Add(-2 * nameSweepGrace)
	for _, n := range []string{"idle", "live", "publishing", "refreshed"} {
		if err := l.record(n, "mine", old); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.note("refreshed", "mine", false, time.Now()); err != nil {
		t.Fatal(err)
	}
	z := &Zrok{instance: "mine", live: map[string]*zrokShare{"aaa": {name: "live"}}}
	_, release, err := z.claimName(Spec{PreviewID: "bbb", Name: "publishing"})
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	want := map[string]bool{"idle": true, "live": false, "publishing": false, "refreshed": false, "absent": false}
	for name, ok := range want {
		if got := z.stillReleasable(l, name); got != ok {
			t.Errorf("stillReleasable(%q) = %v, want %v", name, got, ok)
		}
	}
}

// A name registration answered "already exists" after a failed attempt is recorded only when that
// failure could have hidden a create. A timeout could; a rate limit is refused before the
// controller acts, and a burst of publishes makes it the likelier failure.
func TestOnlyAFailureThatCouldHaveCreatedTheNameCounts(t *testing.T) {
	limited := errors.New("[POST /share/name] createShareName (status 429): {}")
	timedOut := errors.New(`Post "https://api.zrok.io/api/v2/share/name": context deadline exceeded ` +
		`(Client.Timeout exceeded while awaiting headers)`)

	if mayHideACreate(nil) {
		t.Error("no failure counted as one that may hide a create")
	}
	if mayHideACreate(limited) {
		t.Error("a rate limit counted as one that may hide a create")
	}
	if !mayHideACreate(timedOut) {
		t.Error("a timeout not counted as one that may hide a create")
	}
}
