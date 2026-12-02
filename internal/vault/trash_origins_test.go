package vault

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Integration tests for the trash-origins record on a real vault on disk: the
// trash, restore, permanent delete, empty trash and folder paths keep
// .zennotes/trash-origins.json right, and the record never shows up as a note,
// a folder, an attachment or a synced file.

func newTrashVault(t *testing.T) *Vault {
	t.Helper()
	v, err := New(t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func readOriginsFile(t *testing.T, v *Vault) (string, bool) {
	t.Helper()
	data, err := os.ReadFile(v.trashOriginsPath())
	if errors.Is(err, os.ErrNotExist) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data), true
}

func wantOrigins(t *testing.T, v *Vault, want map[string]string) {
	t.Helper()
	text, _ := readOriginsFile(t, v)
	got := fromTrashOrigins(parseTrashOrigins([]byte(text)))
	if len(got) != len(want) {
		t.Fatalf("record = %v, want %v", got, want)
	}
	for path, origin := range want {
		if got[path] != origin {
			t.Fatalf("record = %v, want %v", got, want)
		}
	}
}

func writeOriginsFile(t *testing.T, v *Vault, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(v.trashOriginsPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v.trashOriginsPath(), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustCreate(t *testing.T, v *Vault, folder NoteFolder, title, subpath string) NoteMeta {
	t.Helper()
	meta, err := v.CreateNote(folder, title, subpath)
	if err != nil {
		t.Fatal(err)
	}
	return meta
}

func mustTrash(t *testing.T, v *Vault, rel, want string) NoteMeta {
	t.Helper()
	meta, err := v.MoveToTrash(rel)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Path != want || meta.Folder != FolderTrash {
		t.Fatalf("trashed to %s (%s), want %s", meta.Path, meta.Folder, want)
	}
	return meta
}

func mustRestore(t *testing.T, v *Vault, rel, want string, folder NoteFolder) {
	t.Helper()
	meta, err := v.RestoreFromTrash(rel)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Path != want || meta.Folder != folder {
		t.Fatalf("restored to %s (%s), want %s (%s)", meta.Path, meta.Folder, want, folder)
	}
	if _, err := os.Stat(filepath.Join(v.Root(), filepath.FromSlash(want))); err != nil {
		t.Fatalf("restored note is not on disk: %v", err)
	}
}

func TestTrashFromArchiveRestoresToArchiveWithItsSubfolder(t *testing.T) {
	v := newTrashVault(t)
	note := mustCreate(t, v, FolderArchive, "Plan", "Work")
	if note.Path != "archive/Work/Plan.md" {
		t.Fatalf("created %s", note.Path)
	}
	mustTrash(t, v, note.Path, "trash/Work/Plan.md")
	text, ok := readOriginsFile(t, v)
	if !ok {
		t.Fatal("no record written")
	}
	want := "{\n  \"version\": 1,\n  \"origins\": {\n    \"trash/Work/Plan.md\": \"archive\"\n  }\n}\n"
	if text != want {
		t.Fatalf("record = %q, want %q", text, want)
	}
	mustRestore(t, v, "trash/Work/Plan.md", "archive/Work/Plan.md", FolderArchive)
	wantOrigins(t, v, map[string]string{})
}

func TestTrashFromQuickNotesRestoresToQuickNotes(t *testing.T) {
	v := newTrashVault(t)
	note := mustCreate(t, v, FolderQuick, "Idea", "")
	mustTrash(t, v, note.Path, "trash/Idea.md")
	wantOrigins(t, v, map[string]string{"trash/Idea.md": "quick"})
	mustRestore(t, v, "trash/Idea.md", "quick/Idea.md", FolderQuick)
	wantOrigins(t, v, map[string]string{})
}

func TestTrashFromNotesAreaRestoresToNotesAreaAndWritesNothing(t *testing.T) {
	v := newTrashVault(t)
	note := mustCreate(t, v, FolderInbox, "Plan", "Work")
	mustTrash(t, v, note.Path, "trash/Work/Plan.md")
	if _, ok := readOriginsFile(t, v); ok {
		t.Fatal("a trash from the notes area wrote the record (it is written only when it changes)")
	}
	mustRestore(t, v, "trash/Work/Plan.md", "inbox/Work/Plan.md", FolderInbox)
}

func TestStaleEntryIsClearedByALaterTrashFromNotesArea(t *testing.T) {
	v := newTrashVault(t)
	// An older program restored trash/Plan.md without reading the record.
	writeOriginsFile(t, v, `{"version":1,"origins":{"trash/Plan.md":"archive","trash/Other.md":"quick"}}`)
	note := mustCreate(t, v, FolderInbox, "Plan", "")
	mustTrash(t, v, note.Path, "trash/Plan.md")
	wantOrigins(t, v, map[string]string{"trash/Other.md": "quick"})
	mustRestore(t, v, "trash/Plan.md", "inbox/Plan.md", FolderInbox)
}

func TestPermanentDeleteForgetsTheEntry(t *testing.T) {
	v := newTrashVault(t)
	a := mustCreate(t, v, FolderArchive, "A", "")
	b := mustCreate(t, v, FolderQuick, "B", "")
	mustTrash(t, v, a.Path, "trash/A.md")
	mustTrash(t, v, b.Path, "trash/B.md")
	if err := v.DeleteNote("trash/A.md"); err != nil {
		t.Fatal(err)
	}
	wantOrigins(t, v, map[string]string{"trash/B.md": "quick"})
}

func TestEmptyTrashForgetsEveryEntry(t *testing.T) {
	v := newTrashVault(t)
	a := mustCreate(t, v, FolderArchive, "A", "Work")
	b := mustCreate(t, v, FolderQuick, "B", "")
	mustTrash(t, v, a.Path, "trash/Work/A.md")
	mustTrash(t, v, b.Path, "trash/B.md")
	if err := v.EmptyTrash(); err != nil {
		t.Fatal(err)
	}
	wantOrigins(t, v, map[string]string{})
}

func TestDeletingAFolderInTheTrashForgetsOnlyThatFolder(t *testing.T) {
	v := newTrashVault(t)
	a := mustCreate(t, v, FolderArchive, "A", "Work")
	b := mustCreate(t, v, FolderQuick, "B", "Workshop")
	c := mustCreate(t, v, FolderArchive, "C", "")
	mustTrash(t, v, a.Path, "trash/Work/A.md")
	mustTrash(t, v, b.Path, "trash/Workshop/B.md")
	mustTrash(t, v, c.Path, "trash/C.md")
	if err := v.DeleteFolder(FolderTrash, "Work"); err != nil {
		t.Fatal(err)
	}
	wantOrigins(t, v, map[string]string{"trash/Workshop/B.md": "quick", "trash/C.md": "archive"})
}

func TestRemappedTrashFolder(t *testing.T) {
	v := remapVault(t, map[string]string{"trash": "Bin", "archive": "Old"})
	note := mustCreate(t, v, FolderArchive, "Plan", "Work")
	if note.Path != "Old/Work/Plan.md" {
		t.Fatalf("created %s", note.Path)
	}
	mustTrash(t, v, note.Path, "Bin/Work/Plan.md")
	wantOrigins(t, v, map[string]string{"Bin/Work/Plan.md": "archive"})
	mustRestore(t, v, "Bin/Work/Plan.md", "Old/Work/Plan.md", FolderArchive)
	wantOrigins(t, v, map[string]string{})

	// Emptying the remapped trash clears its entries and nothing else.
	quick := mustCreate(t, v, FolderQuick, "Idea", "")
	mustTrash(t, v, quick.Path, "Bin/Idea.md")
	writeOriginsFile(t, v, `{"version":1,"origins":{"Bin/Idea.md":"quick","trash/x.md":"archive"}}`)
	if err := v.EmptyTrash(); err != nil {
		t.Fatal(err)
	}
	wantOrigins(t, v, map[string]string{"trash/x.md": "archive"})
}

func TestCorruptRecordStillRestoresToNotesArea(t *testing.T) {
	for name, text := range map[string]string{
		"not JSON":      "{not json",
		"later version": `{"version":2,"origins":{"trash/Plan.md":"archive"}}`,
		"an array":      "[]",
	} {
		t.Run(name, func(t *testing.T) {
			v := newTrashVault(t)
			note := mustCreate(t, v, FolderArchive, "Plan", "")
			mustTrash(t, v, note.Path, "trash/Plan.md")
			writeOriginsFile(t, v, text)
			mustRestore(t, v, "trash/Plan.md", "inbox/Plan.md", FolderInbox)
			// The next trash from the Archive starts a clean record over it.
			other := mustCreate(t, v, FolderArchive, "Other", "")
			mustTrash(t, v, other.Path, "trash/Other.md")
			wantOrigins(t, v, map[string]string{"trash/Other.md": "archive"})
		})
	}
}

func TestRecordThatCannotBeWrittenNeverFailsTheTrashOrRestore(t *testing.T) {
	v := newTrashVault(t)
	// A directory where the record goes: reading and writing it both fail.
	if err := os.MkdirAll(v.trashOriginsPath(), 0o700); err != nil {
		t.Fatal(err)
	}
	note := mustCreate(t, v, FolderArchive, "Plan", "")
	mustTrash(t, v, note.Path, "trash/Plan.md")
	mustRestore(t, v, "trash/Plan.md", "inbox/Plan.md", FolderInbox)
	if err := v.DeleteNote("inbox/Plan.md"); err != nil {
		t.Fatal(err)
	}
	if err := v.EmptyTrash(); err != nil {
		t.Fatal(err)
	}
}

func TestEntryFollowsTheNoteInsideTheTrashAndGoesWhenItLeaves(t *testing.T) {
	v := newTrashVault(t)
	note := mustCreate(t, v, FolderArchive, "Plan", "Work")
	mustTrash(t, v, note.Path, "trash/Work/Plan.md")

	// Renamed in the trash: the entry follows.
	renamed, err := v.RenameNote("trash/Work/Plan.md", "Plan v2")
	if err != nil {
		t.Fatal(err)
	}
	if renamed.Path != "trash/Work/Plan v2.md" {
		t.Fatalf("renamed to %s", renamed.Path)
	}
	wantOrigins(t, v, map[string]string{"trash/Work/Plan v2.md": "archive"})

	// Its folder renamed in the trash: the entry follows.
	if _, err := v.RenameFolder(FolderTrash, "Work", "Projects"); err != nil {
		t.Fatal(err)
	}
	wantOrigins(t, v, map[string]string{"trash/Projects/Plan v2.md": "archive"})
	mustRestore(t, v, "trash/Projects/Plan v2.md", "archive/Projects/Plan v2.md", FolderArchive)

	// Moved out of the trash some other way (a move, an archive): the entry goes.
	quick := mustCreate(t, v, FolderQuick, "Idea", "")
	mustTrash(t, v, quick.Path, "trash/Idea.md")
	if _, err := v.MoveNote("trash/Idea.md", FolderInbox, ""); err != nil {
		t.Fatal(err)
	}
	wantOrigins(t, v, map[string]string{})
	quick2 := mustCreate(t, v, FolderQuick, "Idea 2", "")
	mustTrash(t, v, quick2.Path, "trash/Idea 2.md")
	if _, err := v.ArchiveNote("trash/Idea 2.md"); err != nil {
		t.Fatal(err)
	}
	wantOrigins(t, v, map[string]string{})

	// Moved into the trash with Move: recorded like a trash.
	moved := mustCreate(t, v, FolderQuick, "Moved", "")
	if _, err := v.MoveNote(moved.Path, FolderTrash, ""); err != nil {
		t.Fatal(err)
	}
	wantOrigins(t, v, map[string]string{"trash/Moved.md": "quick"})
}

func TestSyncMovesKeepTheRecordAndNeverCarryIt(t *testing.T) {
	v := newSyncVault(t)
	note := mustCreate(t, v, FolderArchive, "Plan", "Work")
	if err := v.SyncReconcile(); err != nil {
		t.Fatal(err)
	}
	// An offline copy trashes the note: a sync move from the Archive.
	item := syncItemAt(t, v, note.Path)
	result, err := v.SyncMutate([]SyncMutation{{
		OperationID: "trash-1", ItemID: item.ItemID, BaseRevision: rev(item.Revision),
		Type: "move", Path: "trash/Work/Plan.md",
	}})
	if err != nil || len(result.Acknowledged) != 1 {
		t.Fatalf("move = %+v, %v", result, err)
	}
	wantOrigins(t, v, map[string]string{"trash/Work/Plan.md": "archive"})

	// The record is neither listed nor synced.
	if shouldSyncPath(internalVaultDir + "/" + trashOriginsFile) {
		t.Fatal("shouldSyncPath accepts the record")
	}
	assertRecordHidden(t, v)

	// The copy deletes it for good: the entry goes.
	item = syncItemAt(t, v, "trash/Work/Plan.md")
	result, err = v.SyncMutate([]SyncMutation{{
		OperationID: "delete-1", ItemID: item.ItemID, BaseRevision: rev(item.Revision), Type: "delete",
	}})
	if err != nil || len(result.Acknowledged) != 1 {
		t.Fatalf("delete = %+v, %v", result, err)
	}
	wantOrigins(t, v, map[string]string{})

	// A new note the copy writes straight into the trash clears a stale entry.
	writeOriginsFile(t, v, `{"version":1,"origins":{"trash/New.md":"archive"}}`)
	result, err = v.SyncMutate([]SyncMutation{{
		OperationID: "new-1", ItemID: "new-item", Type: "upsert", Path: "trash/New.md", Kind: "text", Content: syncText("x"),
	}})
	if err != nil || len(result.Acknowledged) != 1 {
		t.Fatalf("upsert = %+v, %v", result, err)
	}
	wantOrigins(t, v, map[string]string{})
}

func assertRecordHidden(t *testing.T, v *Vault) {
	t.Helper()
	record := internalVaultDir + "/" + trashOriginsFile
	notes, err := v.ListNotes()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range notes {
		if strings.Contains(n.Path, trashOriginsFile) || strings.HasPrefix(n.Path, internalVaultDir+"/") {
			t.Fatalf("ListNotes lists %s", n.Path)
		}
	}
	folders, err := v.ListFolders()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range folders {
		if strings.Contains(f.Subpath, internalVaultDir) {
			t.Fatalf("ListFolders lists %s/%s", f.Folder, f.Subpath)
		}
	}
	assets, err := v.ListAssets()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range assets {
		if strings.Contains(a.Path, trashOriginsFile) {
			t.Fatalf("ListAssets lists %s", a.Path)
		}
	}
	page, err := v.SyncManifest(1, 1000, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range page.Data {
		if strings.EqualFold(item.Path, record) {
			t.Fatal("the offline-copy manifest carries the record")
		}
	}
	changes := allChanges(t, v, 0)
	for _, change := range changes {
		if strings.EqualFold(change.Path, record) {
			t.Fatal("the offline-copy change feed carries the record")
		}
	}
}

func TestMoveInsideTheTrashOntoAStaleEntryClearsIt(t *testing.T) {
	v := newTrashVault(t)
	note := mustCreate(t, v, FolderInbox, "b", "Work")
	mustTrash(t, v, note.Path, "trash/Work/b.md")
	// An older program left an entry where the note is about to land.
	writeOriginsFile(t, v, `{"version":1,"origins":{"trash/b.md":"quick"}}`)
	moved, err := v.MoveNote("trash/Work/b.md", FolderTrash, "")
	if err != nil {
		t.Fatal(err)
	}
	if moved.Path != "trash/b.md" {
		t.Fatalf("moved to %s", moved.Path)
	}
	wantOrigins(t, v, map[string]string{})
	mustRestore(t, v, "trash/b.md", "inbox/b.md", FolderInbox)

	// A folder renamed in the trash onto stale entries drops them too.
	a := mustCreate(t, v, FolderArchive, "a", "Work")
	mustTrash(t, v, a.Path, "trash/Work/a.md")
	writeOriginsFile(t, v, `{"version":1,"origins":{"trash/Work/a.md":"archive","trash/Jobs/old.md":"quick"}}`)
	if _, err := v.RenameFolder(FolderTrash, "Work", "Jobs"); err != nil {
		t.Fatal(err)
	}
	wantOrigins(t, v, map[string]string{"trash/Jobs/a.md": "archive"})
}
