package expose

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	goaway "github.com/TwiN/go-away"

	"github.com/netfoundry/docpreview/internal/model"
)

// ZrokAcceptableName returns name, or a stable replacement when a zrok controller would refuse it.
//
// The zrok controller runs every namespace name through a profanity filter
// (util.IsValidNameInNamespace, using github.com/TwiN/go-away) and answers 409 "is not a valid share
// name; failed profanity or DNS check" when it matches. The filter matches substrings, so ordinary
// branch names fail: "assets" contains "ass". The build then succeeds and the publish fails, and
// nothing about the branch tells its author why.
//
// So the name is checked here, with the same filter, before it is used. The check has to happen
// where the name is chosen and not where zrok refuses it: the name is stored on the preview and
// build rows, released at teardown, and kept in the name ledger, and all of those must see the
// name that was actually registered.
//
// The replacement drops hyphen-separated words from the end until what is left passes, then adds a
// six-character hash of the original name: "a-docs-fix-assets" becomes "a-docs-fix-<hash>". It is
// deterministic, so every build of a branch gets the same name and the URL stays stable. The hash
// window slides until the result passes too, because the filter reads hex digits as leetspeak
// ("a55" is "ass").
//
// A controller run with Names.DisableNamespaceNameProfanityCheck would accept the original. This
// renames it anyway, which costs a less readable URL and nothing else.
func ZrokAcceptableName(name string) string {
	if !goaway.IsProfane(name) {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	hash := hex.EncodeToString(sum[:])

	words := strings.Split(name, "-")
	for keep := len(words) - 1; keep >= 0; keep-- {
		head := strings.Join(words[:keep], "-")
		if head != "" && goaway.IsProfane(head) {
			continue
		}
		for i := 0; i+6 <= len(hash); i++ {
			candidate := hash[i : i+6]
			if head != "" {
				candidate = head + "-" + candidate
			}
			if len(candidate) > model.MaxLabelLen {
				break
			}
			if !goaway.IsProfane(candidate) {
				return candidate
			}
		}
	}
	// Unreachable in practice: some six-character window of a sha256 is clean. Returned rather
	// than panicking, so the controller's 409 reports it.
	return name
}
