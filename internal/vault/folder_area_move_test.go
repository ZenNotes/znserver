package vault

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The cases of shared-domain's folder-area-move.test.ts, on a real disk.
func folderMoveVault(t *testing.T, files map[string]string) (*Vault, string) {
	t.Helper()
	root := t.TempDir()
	for rel, body := range files {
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
	return v, root
}

func fileAt(t *testing.T, root, rel string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if os.IsNotExist(err) {
		return "(none)"
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func expectFiles(t *testing.T, root string, want map[string]string) {
	t.Helper()
	for rel, body := range want {
		if got := fileAt(t, root, rel); got != body {
			t.Errorf("%s = %q, want %q", rel, got, body)
		}
	}
}

func TestMoveFolderThereAndBack(t *testing.T) {
	v, root := folderMoveVault(t, map[string]string{
		"inbox/Work/Plan.md":                                  "plan",
		"inbox/Work/Sub/pic.png":                              "png",
		".zennotes/comments/inbox/Work/Plan.md.comments.json": "c",
	})
	settings, err := v.GetSettings()
	if err != nil {
		t.Fatal(err)
	}
	settings.FolderIcons = map[string]FolderIconID{"inbox:Work": "star"}
	if _, err := v.SetSettings(settings); err != nil {
		t.Fatal(err)
	}
	steps, err := v.MoveFolder(FolderInbox, "Work", FolderArchive)
	if err != nil {
		t.Fatal(err)
	}
	if want := []FolderMoveStep{{"inbox/Work", "archive/Work", true}}; !reflect.DeepEqual(steps, want) {
		t.Errorf("steps = %v", steps)
	}
	expectFiles(t, root, map[string]string{
		"archive/Work/Plan.md":                                  "plan",
		"archive/Work/Sub/pic.png":                              "png",
		".zennotes/comments/archive/Work/Plan.md.comments.json": "c",
		"inbox/Work/Plan.md":                                    "(none)",
	})
	if after, _ := v.GetSettings(); after.FolderIcons["archive:Work"] != "star" || len(after.FolderIcons) != 1 {
		t.Errorf("icons = %v", after.FolderIcons)
	}
	if _, err := v.MoveFolder(FolderArchive, "Work", FolderInbox); err != nil {
		t.Fatal(err)
	}
	expectFiles(t, root, map[string]string{
		"inbox/Work/Plan.md": "plan",
		".zennotes/comments/inbox/Work/Plan.md.comments.json": "c",
	})
}

func TestMoveFolderMergesAndReplacesNothing(t *testing.T) {
	v, root := folderMoveVault(t, map[string]string{
		"inbox/Work/Plan.md":                                  "live",
		"inbox/Work/New.md":                                   "new",
		"inbox/Work/.DS_Store":                                "junk",
		"inbox/Work/Books.base/data.csv":                      "live csv",
		"archive/Work/Plan.md":                                "old",
		"archive/Work/.DS_Store":                              "junk",
		"archive/Work/Books.base/data.csv":                    "old csv",
		".zennotes/comments/inbox/Work/Plan.md.comments.json": "live",
	})
	if _, err := v.MoveFolder(FolderInbox, "Work", FolderArchive); err != nil {
		t.Fatal(err)
	}
	expectFiles(t, root, map[string]string{
		"archive/Work/Plan.md":                                    "old",
		"archive/Work/Plan 2.md":                                  "live",
		"archive/Work/New.md":                                     "new",
		"archive/Work/Books.base/data.csv":                        "old csv",
		"archive/Work/Books 2.base/data.csv":                      "live csv",
		".zennotes/comments/archive/Work/Plan 2.md.comments.json": "live",
	})
	for _, gone := range []string{"inbox/Work", ".zennotes/comments/inbox/Work"} {
		if _, err := os.Lstat(filepath.Join(root, gone)); !os.IsNotExist(err) {
			t.Errorf("%s is still there (%v)", gone, err)
		}
	}
}

func TestMoveFolderRefusals(t *testing.T) {
	files := map[string]string{
		"inbox/Work/Plan.md": "plan",
		".zennotes/comments/archive/Work/Gone.md.comments.json": "someone else",
	}
	v, root := folderMoveVault(t, files)
	for _, tc := range []struct {
		folder  NoteFolder
		subpath string
		target  NoteFolder
		want    string
	}{
		{FolderInbox, "Work", FolderArchive, "Gone.md.comments.json"},
		{FolderInbox, "", FolderArchive, "top-level"},
		{FolderInbox, "Work", FolderTrash, "only move between"},
		{FolderInbox, "../archive", FolderArchive, ""},
	} {
		if _, err := v.MoveFolder(tc.folder, tc.subpath, tc.target); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s %q to %s: %v, want %q", tc.folder, tc.subpath, tc.target, err, tc.want)
		}
	}
	expectFiles(t, root, files)
}

func TestMoveFolderKeepsReservedNamesOut(t *testing.T) {
	v, root := folderMoveVault(t, map[string]string{"archive/quick/A.md": "a"})
	settings, err := v.GetSettings()
	if err != nil {
		t.Fatal(err)
	}
	settings.PrimaryNotesLocation = "root"
	if _, err := v.SetSettings(settings); err != nil {
		t.Fatal(err)
	}
	if _, err := v.MoveFolder(FolderArchive, "quick", FolderInbox); err == nil || !strings.Contains(err.Error(), "reserved name") {
		t.Errorf("err = %v", err)
	}
	expectFiles(t, root, map[string]string{"archive/quick/A.md": "a"})
}
