package vault

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf16"
)

// Where a note in the trash came from, so Restore puts it back there.
//
// Moving a note to the trash keeps the subfolder it sat in and drops the top
// folder: `archive/Work/Plan.md` becomes `trash/Work/Plan.md`, exactly as
// `inbox/Work/Plan.md` does. Restore had nothing else to go on and always sent
// the note to the notes area, so a note trashed from the Archive or the Quick
// Notes came back somewhere it never was.
//
// So the vault keeps one small record, `.zennotes/trash-origins.json`:
//
//	{ "version": 1, "origins": { "trash/Work/Plan.md": "archive" } }
//
// keyed by the note's vault-relative path in the trash, valued by the folder it
// was trashed from. Only `archive` and `quick` are written: a note with no
// entry came from the notes area, which is also what every note trashed before
// this record existed gets.
//
// Five programs move notes in and out of the trash and all five read and write
// this record the same way. The source of truth is
// packages/shared-domain/src/trash-origins.ts in ZenNotes/zennotes, and
// testdata/trash-origins.cases.json is the table each one runs. Change one,
// change all.
//
// The record stays on this machine: shouldSyncPath only carries the
// `.zennotes/` files it knows by name, the watcher ignores dot files, and
// listings skip `.zennotes/`.

const trashOriginsFile = "trash-origins.json"

const trashOriginsVersion = 1

// TrashOrigins maps a trash path to the folder ("archive" or "quick") the note
// was trashed from.
type TrashOrigins map[string]NoteFolder

func isTrashOrigin(folder NoteFolder) bool {
	return folder == FolderArchive || folder == FolderQuick
}

// parseTrashOrigins is the record in data. Anything this version cannot read
// is an empty record, never an error: the worst it can cost is a note restored
// to the notes area, which is what Restore did before.
func parseTrashOrigins(data []byte) TrashOrigins {
	out := TrashOrigins{}
	if len(data) == 0 {
		return out
	}
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return out
	}
	record, ok := raw.(map[string]any)
	if !ok {
		return out
	}
	if version, ok := record["version"].(float64); !ok || version != trashOriginsVersion {
		return out
	}
	origins, ok := record["origins"].(map[string]any)
	if !ok {
		return out
	}
	for path, value := range origins {
		origin, ok := value.(string)
		if path != "" && ok && isTrashOrigin(NoteFolder(origin)) {
			out[path] = NoteFolder(origin)
		}
	}
	return out
}

// serializeTrashOrigins is the record as written: sorted keys, two-space
// indent, a final newline. Byte for byte what JSON.stringify(record, null, 2)
// writes, so keys sort by UTF-16 code unit (JavaScript's order) and strings are
// escaped the way JSON.stringify escapes them, not the way encoding/json does.
func serializeTrashOrigins(origins TrashOrigins) []byte {
	paths := make([]string, 0, len(origins))
	for path := range origins {
		paths = append(paths, path)
	}
	sort.Slice(paths, func(i, j int) bool { return lessUTF16(paths[i], paths[j]) })
	var b bytes.Buffer
	fmt.Fprintf(&b, "{\n  \"version\": %d,\n  \"origins\": ", trashOriginsVersion)
	if len(paths) == 0 {
		b.WriteString("{}")
	} else {
		b.WriteString("{\n")
		for i, path := range paths {
			b.WriteString("    ")
			writeJSStringLiteral(&b, path)
			b.WriteString(": ")
			writeJSStringLiteral(&b, string(origins[path]))
			if i < len(paths)-1 {
				b.WriteByte(',')
			}
			b.WriteByte('\n')
		}
		b.WriteString("  }")
	}
	b.WriteString("\n}\n")
	return b.Bytes()
}

func lessUTF16(a, b string) bool {
	ua, ub := utf16.Encode([]rune(a)), utf16.Encode([]rune(b))
	for i := 0; i < len(ua) && i < len(ub); i++ {
		if ua[i] != ub[i] {
			return ua[i] < ub[i]
		}
	}
	return len(ua) < len(ub)
}

func writeJSStringLiteral(b *bytes.Buffer, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}

// recordTrashed is the record after a note was moved to trashPath from the
// folder from. A note from the notes area clears any entry left at that path,
// so a stale entry (one an older program left when it restored a note without
// reading the record) cannot send a later note to the Archive.
func recordTrashed(origins TrashOrigins, trashPath string, from NoteFolder) TrashOrigins {
	next := cloneTrashOrigins(origins)
	if isTrashOrigin(from) {
		next[trashPath] = from
	} else {
		delete(next, trashPath)
	}
	return next
}

// restoreTarget is where the note at trashPath goes back to: its origin, or
// the notes area.
func restoreTarget(origins TrashOrigins, trashPath string) NoteFolder {
	if origin, ok := origins[trashPath]; ok {
		return origin
	}
	return FolderInbox
}

// forgetTrashed is the record without the entry for trashPath (restored or
// deleted for good).
func forgetTrashed(origins TrashOrigins, trashPath string) TrashOrigins {
	if _, ok := origins[trashPath]; !ok {
		return origins
	}
	next := cloneTrashOrigins(origins)
	delete(next, trashPath)
	return next
}

// forgetTrashedUnder is the record without anything at or under dir (the trash
// emptied, or a folder in it deleted). dir is a vault-relative folder, no
// trailing slash.
func forgetTrashedUnder(origins TrashOrigins, dir string) TrashOrigins {
	prefix := ""
	if dir != "" {
		prefix = dir + "/"
	}
	next := TrashOrigins{}
	changed := false
	for path, origin := range origins {
		if path == dir || strings.HasPrefix(path, prefix) {
			changed = true
		} else {
			next[path] = origin
		}
	}
	if !changed {
		return origins
	}
	return next
}

// followMove is the record after a note or folder moved from `from` (in
// fromFolder) to `to` (in toFolder), whatever moved it: a rename, a Move, an
// Archive, a folder rename, or a sync move from an offline copy.
//
//   - Both in the trash: entries at and under `from` move to `to`, and
//     whatever the record said at or under `to` goes (it was stale).
//   - Into the trash: recorded like a trash from fromFolder.
//   - Out of the trash: entries at and under `from` go, as a restore's does.
//   - Neither: the same record back.
func followMove(origins TrashOrigins, from string, fromFolder NoteFolder, to string, toFolder NoteFolder) TrashOrigins {
	switch {
	case fromFolder == FolderTrash && toFolder == FolderTrash:
		return moveTrashed(origins, from, to)
	case toFolder == FolderTrash:
		return recordTrashed(origins, to, fromFolder)
	case fromFolder == FolderTrash:
		return forgetTrashedUnder(origins, from)
	}
	return origins
}

func moveTrashed(origins TrashOrigins, from, to string) TrashOrigins {
	if from == to {
		return origins
	}
	under := func(path, dir string) bool { return path == dir || strings.HasPrefix(path, dir+"/") }
	next := TrashOrigins{}
	changed := false
	for path, origin := range origins {
		switch {
		case under(path, from):
			next[to+strings.TrimPrefix(path, from)] = origin
			changed = true
		case under(path, to):
			changed = true
		default:
			next[path] = origin
		}
	}
	if !changed {
		return origins
	}
	return next
}

func cloneTrashOrigins(origins TrashOrigins) TrashOrigins {
	next := make(TrashOrigins, len(origins)+1)
	for path, origin := range origins {
		next[path] = origin
	}
	return next
}

func sameTrashOrigins(a, b TrashOrigins) bool {
	if len(a) != len(b) {
		return false
	}
	for path, origin := range a {
		if other, ok := b[path]; !ok || other != origin {
			return false
		}
	}
	return true
}

// --- The record on disk ---

func (v *Vault) trashOriginsPath() string {
	return filepath.Join(v.root, internalVaultDir, trashOriginsFile)
}

// vaultRelKey is the record's spelling of an absolute path: vault-relative,
// forward slashes, case as on disk.
func (v *Vault) vaultRelKey(abs string) string {
	rel, err := filepath.Rel(v.root, abs)
	if err != nil {
		return ""
	}
	return filepath.ToSlash(rel)
}

// readTrashOriginsLocked reads the record. A missing or unreadable file is an
// empty record: the trash and restore never fail over it.
func (v *Vault) readTrashOriginsLocked() TrashOrigins {
	data, err := os.ReadFile(v.trashOriginsPath())
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("trash origins: read failed, restoring to the notes area: %v", err)
		}
		return TrashOrigins{}
	}
	return parseTrashOrigins(data)
}

// updateTrashOriginsLocked applies change to the record and writes it back,
// atomically and only when it changed. A failure to write is logged, never
// returned: the note has already moved, and the cost of a lost entry is a
// note restored to the notes area.
func (v *Vault) updateTrashOriginsLocked(change func(TrashOrigins) TrashOrigins) {
	before := v.readTrashOriginsLocked()
	after := change(before)
	if sameTrashOrigins(before, after) {
		return
	}
	if err := writeFileAtomic(v.trashOriginsPath(), serializeTrashOrigins(after), v.fileMode, v.dirMode); err != nil {
		log.Printf("trash origins: write failed: %v", err)
	}
}

// trashOriginsMovedLocked keeps the record right after a note or folder
// moved from oldAbs (in folder from) to newAbs (in folder to), whatever moved
// it: trash, restore, archive, a move, a rename, a folder rename, or a sync
// move from an offline copy. followMove decides; a move that never touches
// the trash never reads the record.
func (v *Vault) trashOriginsMovedLocked(oldAbs string, from NoteFolder, newAbs string, to NoteFolder) {
	if from != FolderTrash && to != FolderTrash {
		return
	}
	oldKey, newKey := v.vaultRelKey(oldAbs), v.vaultRelKey(newAbs)
	if newKey == "" || newKey == "." || (from == FolderTrash && (oldKey == "" || oldKey == ".")) {
		return
	}
	v.updateTrashOriginsLocked(func(origins TrashOrigins) TrashOrigins {
		return followMove(origins, oldKey, from, newKey, to)
	})
}

// trashOriginsNoteRemovedLocked forgets a note deleted for good.
func (v *Vault) trashOriginsNoteRemovedLocked(abs string, folder NoteFolder) {
	if folder != FolderTrash {
		return
	}
	key := v.vaultRelKey(abs)
	v.updateTrashOriginsLocked(func(origins TrashOrigins) TrashOrigins {
		return forgetTrashed(origins, key)
	})
}

// trashOriginsFolderRemovedLocked forgets everything at or under a deleted
// folder (the trash emptied, or a folder in it deleted).
func (v *Vault) trashOriginsFolderRemovedLocked(abs string) {
	dir := v.vaultRelKey(abs)
	if dir == "" || dir == "." || strings.HasPrefix(dir, "../") {
		return
	}
	v.updateTrashOriginsLocked(func(origins TrashOrigins) TrashOrigins {
		return forgetTrashedUnder(origins, dir)
	})
}
