package expose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/openziti/zrok/v2/rest_client_zrok/share"
)

// nameLedgerFile records every zrok name this installation reserved, with its installation id.
// zrok names carry no owner and an account is often shared with other tools, so the controller's
// listing cannot tell this installation's names from theirs. The file lives in the zrok
// environment directory because a name belongs to the account that environment is enrolled in.
const nameLedgerFile = "nfpreview-names.json"

// nameSweepGrace leaves a recently reserved name alone. A publish reserves its name before it
// creates the share and before the row that claims it exists.
const nameSweepGrace = time.Hour

type ledgerEntry struct {
	Instance string `json:"instance"`

	// Touched is the last time a publish reserved it. Every publish reserves its name again.
	Touched time.Time `json:"touched"`
}

type nameLedger struct {
	dir string
	log *slog.Logger
}

func (l *nameLedger) path() string { return filepath.Join(l.dir, nameLedgerFile) }

// read returns the ledger, empty when the file is missing.
func (l *nameLedger) read() (map[string]ledgerEntry, error) {
	unlock, err := lockFile(l.path()+".lock", "the zrok name ledger")
	if err != nil {
		return nil, err
	}
	defer unlock()
	return l.load()
}

func (l *nameLedger) load() (map[string]ledgerEntry, error) {
	out := map[string]ledgerEntry{}
	b, err := os.ReadFile(l.path())
	switch {
	case errors.Is(err, os.ErrNotExist):
		return out, nil
	case err != nil:
		return nil, err
	}
	if jerr := json.Unmarshal(b, &out); jerr != nil {
		// a reset would forget every name in it, so a torn file is refused until someone repairs it
		return nil, fmt.Errorf("the zrok name ledger %s is unreadable: %w", l.path(), jerr)
	}
	return out, nil
}

func (l *nameLedger) update(fn func(map[string]ledgerEntry)) error {
	unlock, err := lockFile(l.path()+".lock", "the zrok name ledger")
	if err != nil {
		return err
	}
	defer unlock()

	entries, err := l.load()
	if err != nil {
		return err
	}
	fn(entries)
	out, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	tmp := l.path() + ".tmp"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, l.path())
}

func (l *nameLedger) record(name, instance string, now time.Time) error {
	return l.update(func(e map[string]ledgerEntry) {
		e[name] = ledgerEntry{Instance: instance, Touched: now}
	})
}

// note records name for instance when created says this installation registered it. Otherwise
// it only refreshes an entry this installation already holds, and adds none.
//
// "Already exists" from the controller means somebody holds the name: this installation, another
// one, or another tool on the account. Recording it would let the sweep release a name that was
// never this installation's, the first hour it is unbound. A name of ours from before the ledger
// is recorded by the sweep's adopt rule once a preview claims it.
func (l *nameLedger) note(name, instance string, created bool, now time.Time) error {
	if created {
		return l.record(name, instance, now)
	}
	return l.update(func(e map[string]ledgerEntry) {
		if cur, ok := e[name]; ok && cur.Instance == instance {
			cur.Touched = now
			e[name] = cur
		}
	})
}

func (l *nameLedger) forget(names ...string) error {
	if len(names) == 0 {
		return nil
	}
	return l.update(func(e map[string]ledgerEntry) {
		for _, n := range names {
			delete(e, n)
		}
	})
}

type listedName struct {
	bound bool
}

type sweepPlan struct {
	release []string

	// forget are ledger entries for names the controller no longer lists.
	forget []string

	// adopt are claimed names missing from the ledger, recorded so a later sweep can release them.
	adopt []string
}

// planNameSweep decides what a sweep releases, forgets and adopts. A bound, unclaimed name is
// left alone: Reap deletes its orphan share first, and a later sweep releases the name.
func planNameSweep(ledger map[string]ledgerEntry, listed map[string]listedName,
	claimed map[string]bool, mine string, now time.Time,
) sweepPlan {
	var p sweepPlan
	if mine == "" {
		return p
	}
	for name, e := range ledger {
		if e.Instance != mine {
			continue
		}
		l, ok := listed[name]
		if !ok {
			p.forget = append(p.forget, name)
			continue
		}
		if claimed[name] || l.bound || now.Sub(e.Touched) < nameSweepGrace {
			continue
		}
		p.release = append(p.release, name)
	}
	for name := range claimed {
		if _, inLedger := ledger[name]; inLedger {
			continue
		}
		if _, exists := listed[name]; exists {
			p.adopt = append(p.adopt, name)
		}
	}
	sort.Strings(p.release)
	sort.Strings(p.forget)
	sort.Strings(p.adopt)
	return p
}

// NameSweeper is implemented by exposers whose names can outlive every record of them.
type NameSweeper interface {
	// SweepNames releases every name this installation reserved that claimed does not hold,
	// and returns the names it released.
	SweepNames(ctx context.Context, claimed map[string]bool) ([]string, error)
}

func (z *Zrok) ledger() *nameLedger {
	dir, err := ZrokRootDir()
	if err != nil || dir == "" {
		return nil
	}
	return &nameLedger{dir: dir, log: z.log}
}

// noteName records name in the ledger, or refreshes it. See nameLedger.note.
func (z *Zrok) noteName(name string, created bool) {
	l := z.ledger()
	if l == nil || z.instance == "" {
		return
	}
	if err := l.note(name, z.instance, created, time.Now()); err != nil {
		z.log.Warn("could not record a reserved zrok name in the ledger; "+
			"if it leaks, the hourly sweep will not find it", "name", name, "error", err)
	}
}

func (z *Zrok) forgetName(name string) {
	l := z.ledger()
	if l == nil {
		return
	}
	if err := l.forget(name); err != nil {
		z.log.Warn("could not drop a released zrok name from the ledger", "name", name, "error", err)
	}
}

// SweepNames implements NameSweeper.
func (z *Zrok) SweepNames(ctx context.Context, claimed map[string]bool) ([]string, error) {
	l := z.ledger()
	if l == nil || z.instance == "" {
		return nil, nil
	}

	client, err := z.root.Client()
	if err != nil {
		return nil, fmt.Errorf("building zrok client: %w", err)
	}
	params := share.NewListNamesForNamespaceParamsWithContext(ctx)
	params.NamespaceToken = z.namespace
	resp, err := client.Share.ListNamesForNamespace(params, z.auth())
	if err != nil {
		return nil, fmt.Errorf("listing zrok names in namespace %q: %w", z.namespace, err)
	}
	listed := map[string]listedName{}
	for _, n := range resp.Payload {
		if n != nil {
			listed[n.Name] = listedName{bound: n.ShareToken != ""}
		}
	}

	// names this process serves count as claimed, since a share published a moment ago may have
	// no row yet. A name a publish holds only in reserving is not: it may be another tool's name
	// that this publish is about to fail on, and the adopt rule would record it as ours.
	// stillReleasable keeps the sweep from releasing it.
	all := make(map[string]bool, len(claimed))
	for n := range claimed {
		all[n] = true
	}
	z.mu.Lock()
	for _, e := range z.live {
		all[e.name] = true
	}
	z.mu.Unlock()
	delete(all, "")

	ledger, err := l.read()
	if err != nil {
		return nil, err
	}
	plan := planNameSweep(ledger, listed, all, z.instance, time.Now())

	if len(plan.adopt) > 0 {
		now := time.Now()
		if err := l.update(func(e map[string]ledgerEntry) {
			for _, n := range plan.adopt {
				if _, ok := e[n]; !ok {
					e[n] = ledgerEntry{Instance: z.instance, Touched: now}
				}
			}
		}); err != nil {
			z.log.Warn("could not add claimed zrok names to the ledger", "error", err)
		}
	}
	if err := l.forget(plan.forget...); err != nil {
		z.log.Warn("could not drop vanished zrok names from the ledger", "error", err)
	}

	var released []string
	var errs []error
	for _, name := range plan.release {
		// The plan is as old as the listing, and each release before this one took two controller
		// calls. Look again just before acting.
		if !z.stillReleasable(l, name) {
			continue
		}
		z.log.Info("releasing a zrok name nothing claims", "name", name, "namespace", z.namespace)
		if err := z.ReleaseName(ctx, name); err != nil {
			errs = append(errs, err)
			continue
		}
		released = append(released, name)
	}
	return released, errors.Join(errs...)
}

// stillReleasable re-checks one name of a sweep's plan just before it is released: no
// publication in this process serves it or is publishing it, and the ledger still holds it for
// this installation, untouched for the whole grace. A publish that reuses the name refreshes the
// entry in ensureName, so this catches a publish that began after the plan was made.
//
// It narrows the window and does not close it: a publish that claims the name after this check
// and before ReleaseName finishes can still lose it, and that publish fails once.
func (z *Zrok) stillReleasable(l *nameLedger, name string) bool {
	if z.nameBusy(name) {
		return false
	}
	ledger, err := l.read()
	if err != nil {
		return false
	}
	e, ok := ledger[name]
	return ok && e.Instance == z.instance && time.Since(e.Touched) >= nameSweepGrace
}
