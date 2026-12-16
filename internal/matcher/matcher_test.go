package matcher

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMatcherCwdAndCursorSlug(t *testing.T) {
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "work", "my_bench.v1")
	sub := filepath.Join(repo, "tasks", "task1")
	sibling := filepath.Join(tmp, "work", "my_bench.v1-other")
	for _, d := range []string{sub, sibling} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	set, err := NewSet([]string{`"` + repo + `"`})
	if err != nil {
		t.Fatalf("NewSet failed: %v", err)
	}

	if !set.MatchesCwd(repo) {
		t.Fatalf("expected repo to match itself")
	}
	if !set.MatchesCwd(sub) {
		t.Fatalf("expected subdir to match repo")
	}
	if set.MatchesCwd(sibling) {
		t.Fatalf("did not expect sibling %s to match %s", sibling, repo)
	}

	slug := EncodeCursorSlug(repo)
	if !set.MatchesCursorSlug(slug) {
		t.Fatalf("expected cursor slug %q to match", slug)
	}
	if !set.MatchesCursorSlug(slug + "-tasks-task1") {
		t.Fatalf("expected child cursor slug to match")
	}
	if set.MatchesCursorSlug(slug + "2") {
		t.Fatalf("did not expect non-boundary slug %q to match", slug+"2")
	}
}
