package vault

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
)

// Moving a whole folder between the notes area and the Archive
// (ZenNotes#1188). The folder keeps its path inside the area, as an archived
// note does. Archiving one note already creates `archive/Work`, so the folder
// is often there first: the two are merged file by file, a name both hold is
// kept twice, and nothing is replaced. The Go copy of the plan in
// packages/shared-domain/src/folder-area-move.ts.

// FolderMoveStep is one file or folder that moved whole, by vault path.
type FolderMoveStep struct {
	From      string `json:"from"`
	To        string `json:"to"`
	Directory bool   `json:"directory"`
}

// Finder and Explorer write these into any folder they show; a second copy
// says nothing, so it goes with the folder it described.
func isFolderJunk(name string) bool {
	return name == ".DS_Store" || name == "Thumbs.db" || name == "desktop.ini"
}

type folderMovePair struct {
	from, to  string
	directory bool
}

type folderMovePlan struct {
	pairs []folderMovePair
	// Source folders the pairs leave empty, deepest last.
	merged  []string
	claimed map[string]struct{}
}

func (p *folderMovePlan) taken(abs string) (bool, error) {
	// Case-folded, since the disk may be: two plans for one name would clash.
	if _, ok := p.claimed[strings.ToLower(abs)]; ok {
		return true, nil
	}
	_, err := os.Lstat(abs)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (p *folderMovePlan) visit(from, to string, directory bool) error {
	taken, err := p.taken(to)
	if err != nil {
		return err
	}
	destination := to
	if taken {
		info, err := os.Lstat(to)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		// A database is one thing made of several files: two of the same name
		// are kept side by side, never mixed.
		if directory && !isFormDirName(filepath.Base(from)) && info != nil && info.IsDir() {
			p.merged = append(p.merged, from)
			entries, err := os.ReadDir(from)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				target := filepath.Join(to, entry.Name())
				if isFolderJunk(entry.Name()) {
					if there, err := p.taken(target); err != nil {
						return err
					} else if there {
						continue
					}
				}
				if err := p.visit(filepath.Join(from, entry.Name()), target, entry.IsDir()); err != nil {
					return err
				}
			}
			return nil
		}
		leaf := filepath.Base(to)
		stem, ext := leaf, ""
		if dot := strings.LastIndex(leaf, "."); dot > 0 {
			stem, ext = leaf[:dot], leaf[dot:]
		}
		for n := 2; taken; n++ {
			destination = filepath.Join(filepath.Dir(to), fmt.Sprintf("%s %d%s", stem, n, ext))
			if taken, err = p.taken(destination); err != nil {
				return err
			}
		}
	}
	p.claimed[strings.ToLower(destination)] = struct{}{}
	p.pairs = append(p.pairs, folderMovePair{from, destination, directory})
	return nil
}

// firstFileUnder names a file at or under a path, or "" when it holds none.
func firstFileUnder(path string) (string, error) {
	found := ""
	err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.IsDir() {
			found = p
			return filepath.SkipAll
		}
		return nil
	})
	return found, err
}

// pruneEmptyDirs drops the empty folders under a path, and the path itself
// when nothing is left. os.Remove refuses a folder that holds anything.
func pruneEmptyDirs(path string) {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			pruneEmptyDirs(filepath.Join(path, entry.Name()))
		}
	}
	_ = os.Remove(path)
}

func rekeyFolderMapForAreaMove[T any](values map[string]T, folder, target NoteFolder, subpath string) map[string]T {
	oldKey := folderIconKey(folder, subpath)
	next := map[string]T{}
	moved := map[string]T{}
	for key, value := range values {
		if key == oldKey || strings.HasPrefix(key, oldKey+"/") {
			moved[string(target)+key[len(folder):]] = value
		} else {
			next[key] = value
		}
	}
	// A choice already made for the folder on the other side stays.
	for key, value := range moved {
		if _, ok := next[key]; !ok {
			next[key] = value
		}
	}
	return next
}

// MoveFolder moves a folder to the same path in another area.
func (v *Vault) MoveFolder(folder NoteFolder, subpath string, target NoteFolder) ([]FolderMoveStep, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	isArea := func(f NoteFolder) bool { return f == FolderInbox || f == FolderArchive }
	if folder == target || !isArea(folder) || !isArea(target) {
		return nil, errors.New("a folder can only move between the notes area and the Archive")
	}
	fromRoot, err := v.folderRoot(folder)
	if err != nil {
		return nil, err
	}
	toRoot, err := v.folderRoot(target)
	if err != nil {
		return nil, err
	}
	fromAbs, err := SafeJoin(fromRoot, subpath)
	if err != nil {
		return nil, err
	}
	if fromAbs == fromRoot {
		return nil, errors.New("refusing to move top-level folder")
	}
	inArea, err := filepath.Rel(fromRoot, fromAbs)
	if err != nil {
		return nil, err
	}
	toAbs, err := SafeDestination(toRoot, filepath.ToSlash(inArea))
	if err != nil {
		return nil, err
	}
	// With notes at the vault root, `quick` or `assets` is not a notes folder,
	// on either side of the move.
	for _, end := range []struct {
		abs  string
		area NoteFolder
	}{{fromAbs, folder}, {toAbs, target}} {
		if area, ok := v.folderOf(end.abs); !ok || area != end.area {
			return nil, fmt.Errorf("“%s” is a reserved name there. Rename the folder first.", strings.Split(filepath.ToSlash(inArea), "/")[0])
		}
	}
	info, err := os.Lstat(fromAbs)
	if err != nil {
		return nil, err
	}
	plan := folderMovePlan{claimed: map[string]struct{}{}}
	if err := plan.visit(fromAbs, toAbs, info.IsDir()); err != nil {
		return nil, err
	}

	rel := func(abs string) string {
		out, _ := filepath.Rel(v.root, abs)
		return filepath.ToSlash(out)
	}
	moves := make([][2]string, 0, len(plan.pairs)*2)
	steps := make([]FolderMoveStep, 0, len(plan.pairs))
	orphans := []string{}
	for _, pair := range plan.pairs {
		step := FolderMoveStep{From: rel(pair.from), To: rel(pair.to), Directory: pair.directory}
		steps = append(steps, step)
		moves = append(moves, [2]string{pair.from, pair.to})
		commentsAt := v.commentsPath
		if pair.directory {
			commentsAt = func(p string) (string, error) { return SafeJoin(v.commentsRoot(), p) }
		}
		oldComments, err := commentsAt(step.From)
		if err != nil {
			return nil, err
		}
		newComments, err := commentsAt(step.To)
		if err != nil {
			return nil, err
		}
		// Nothing is at step.To, so comments there belong to a note that has
		// gone: neither taken over nor thrown away.
		leftover, err := firstFileUnder(newComments)
		if err != nil {
			return nil, err
		}
		if leftover != "" {
			return nil, fmt.Errorf("Comments from an earlier note are still in %s. Move or delete that file, then try again.", rel(leftover))
		}
		orphans = append(orphans, newComments)
		moves = append(moves, [2]string{oldComments, newComments})
	}
	for _, orphan := range orphans {
		pruneEmptyDirs(orphan)
	}
	settings, err := v.GetSettings()
	if err != nil {
		return nil, err
	}
	err = v.relocateFolderTrees(moves, func() error {
		next := settings
		sub := filepath.ToSlash(inArea)
		next.FolderIcons = rekeyFolderMapForAreaMove(settings.FolderIcons, folder, target, sub)
		next.FolderColors = rekeyFolderMapForAreaMove(settings.FolderColors, folder, target, sub)
		next.Tasks = rewriteTasksFoldersForRename(settings.Tasks, rel(fromAbs), rel(toAbs))
		next.Templates = rewriteTemplateFolderForRename(settings.Templates, rel(fromAbs), rel(toAbs))
		_, err := v.setSettingsLocked(next)
		return err
	})
	if err != nil {
		return nil, err
	}
	v.invalidateTextSearchCache()
	// The move has landed. An empty folder left behind is untidy, not a failure.
	for i := len(plan.merged) - 1; i >= 0; i-- {
		entries, err := os.ReadDir(plan.merged[i])
		if err != nil {
			log.Printf("folder cleanup pending: %v", err)
			continue
		}
		for _, entry := range entries {
			if isFolderJunk(entry.Name()) {
				_ = os.Remove(filepath.Join(plan.merged[i], entry.Name()))
			}
		}
		_ = os.Remove(plan.merged[i])
	}
	if comments, err := SafeJoin(v.commentsRoot(), rel(fromAbs)); err == nil {
		pruneEmptyDirs(comments)
	}
	return steps, nil
}
