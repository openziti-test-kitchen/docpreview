package pipeline

import (
	"strings"
	"testing"
)

// TestBuildDirNameSeparatesBuildsOfOneCommit. Two builds of one commit overlap when a
// rebuild replaces a running build. Sharing a directory let the cancelled build's cleanup
// delete the replacement's checkout, which then failed with "no package.json".
func TestBuildDirNameSeparatesBuildsOfOneCommit(t *testing.T) {
	const sha = "6ded1ad9b83324c71d1c1bfa1a5f2434f17f8a8d"
	a, err := buildDirName(sha)
	if err != nil {
		t.Fatal(err)
	}
	b, err := buildDirName(sha)
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatalf("two builds of one commit share the directory %q", a)
	}
	for _, name := range []string{a, b} {
		if !strings.HasPrefix(name, "6ded1ad9b833-") || len(name) != len("6ded1ad9b833-")+8 {
			t.Errorf("directory name %q, want the twelve-character commit, a dash and eight hex", name)
		}
	}
}
