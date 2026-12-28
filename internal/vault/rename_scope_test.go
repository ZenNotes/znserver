package vault

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func renameScopeVault(t *testing.T) (*Vault, func(string) string) {
	t.Helper()
	root := t.TempDir()
	for rel, body := range map[string]string{
		"inbox/Projects/Plan.md":  "# Plan\n",
		"inbox/Projects/Run.md":   "see [[Plan|the plan]]\n",
		"inbox/Projects/Taken.md": "taken\n",
		"inbox/Journal/Diary.md":  "private [[Plan]]\n",
	} {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	v, err := New(root, Options{})
	if err != nil {
		t.Fatal(err)
	}
	return v, func(rel string) string {
		body, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
}

func TestRenameNoteWithinRewritesOnlyTheNotesItNames(t *testing.T) {
	v, read := renameScopeVault(t)
	before, err := v.ReadNote("inbox/Projects/Plan.md")
	if err != nil {
		t.Fatal(err)
	}
	meta, err := v.RenameNoteWithin("inbox/Projects/Plan.md", "Plan B", &RenameScope{
		Path:           "inbox/Projects/Plan B.md",
		RewriteLinksIn: []string{"inbox/Projects/Run.md"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if meta.Path != "inbox/Projects/Plan B.md" || meta.CreatedAt != before.CreatedAt {
		t.Errorf("renamed to %s, created %d, was %d", meta.Path, meta.CreatedAt, before.CreatedAt)
	}
	if got := read("inbox/Projects/Run.md"); got != "see [[Plan B|the plan]]\n" {
		t.Errorf("named note: %q", got)
	}
	if got := read("inbox/Journal/Diary.md"); got != "private [[Plan]]\n" {
		t.Errorf("a note outside the scope was written: %q", got)
	}
}

// Naming no notes must never mean every note.
func TestRenameNoteWithinNamingNoNotesWritesToNone(t *testing.T) {
	v, read := renameScopeVault(t)
	if _, err := v.RenameNoteWithin("inbox/Projects/Plan.md", "Plan B", &RenameScope{Path: "inbox/Projects/Plan B.md"}); err != nil {
		t.Fatal(err)
	}
	if read("inbox/Projects/Run.md") != "see [[Plan|the plan]]\n" || read("inbox/Journal/Diary.md") != "private [[Plan]]\n" {
		t.Error("a note was written")
	}
}

func TestRenameNoteWithinRefusesAnyOtherPath(t *testing.T) {
	for name, c := range map[string]struct{ title, path string }{
		"a taken name":                      {"Taken", "inbox/Projects/Taken.md"},
		"a name this server spells its way": {"a/b", "inbox/Projects/a-b.md"},
		"no path":                           {"Plan B", ""},
	} {
		v, read := renameScopeVault(t)
		_, err := v.RenameNoteWithin("inbox/Projects/Plan.md", c.title, &RenameScope{Path: c.path, RewriteLinksIn: []string{"inbox/Projects/Run.md"}})
		if !errors.Is(err, ErrNoteNameTaken) {
			t.Errorf("%s: %v", name, err)
		}
		if read("inbox/Projects/Plan.md") != "# Plan\n" || read("inbox/Projects/Taken.md") != "taken\n" || read("inbox/Projects/Run.md") != "see [[Plan|the plan]]\n" {
			t.Errorf("%s: a refused rename changed something", name)
		}
	}
}
