package vault

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// visibleNames lists what a person sees in a folder: everything but dotfiles.
func visibleNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), ".") {
			names = append(names, entry.Name())
		}
	}
	return names
}

func wantVisible(t *testing.T, dir string, want ...string) {
	t.Helper()
	if got := visibleNames(t, dir); !slices.Equal(got, want) {
		t.Fatalf("%s holds %v, want %v", filepath.Base(dir), got, want)
	}
}

func putFile(t *testing.T, root, rel, body string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Opening a folder used to leave inbox, quick, archive and trash in it, empty.
// (zennotes#1204)
func TestOpeningAProjectCreatesNothingInIt(t *testing.T) {
	root := t.TempDir()
	putFile(t, root, "README.md", "# Readme\n")
	putFile(t, root, "Old.md", "# Old\n")
	putFile(t, root, "logo.png", "x")
	v, err := New(root, Options{})
	if err != nil {
		t.Fatal(err)
	}
	wantVisible(t, root, "Old.md", "README.md", "logo.png")

	// Every listing takes the missing folders as empty.
	if notes, err := v.ListNotes(); err != nil || len(notes) != 2 {
		t.Fatalf("notes = %v, %v", notes, err)
	}
	if folders, err := v.ListFolders(); err != nil || len(folders) != 0 {
		t.Fatalf("folders = %v, %v", folders, err)
	}
	if err := v.EmptyTrash(); err != nil {
		t.Fatal(err)
	}

	// The first note that goes into a folder makes it.
	if _, err := v.CreateNote(FolderQuick, "Scratch", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := v.MoveToTrash("Old.md"); err != nil {
		t.Fatal(err)
	}
	wantVisible(t, root, "README.md", "logo.png", "quick", "trash")
}

func TestWelcomeIsForABrandNewVault(t *testing.T) {
	t.Run("a folder with nothing in it", func(t *testing.T) {
		root := t.TempDir()
		if _, err := New(root, Options{}); err != nil {
			t.Fatal(err)
		}
		wantVisible(t, root, "inbox")
		wantVisible(t, filepath.Join(root, "inbox"), "Welcome.md")
	})
	for name, file := range map[string]string{
		"a git repository":                  ".git/HEAD",
		"a git worktree":                    ".git",
		"a vault used before, then emptied": ".zennotes/workspace.json",
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			putFile(t, root, file, "x")
			if _, err := New(root, Options{}); err != nil {
				t.Fatal(err)
			}
			wantVisible(t, root)
		})
	}
}
