package vault

import (
	"encoding/json"
	"strings"
)

// The one line a day journal keeps a note per year in a folder of the main
// notes area, and the folder's name is what the apps call the journal. That
// folder is vault.json's `oneLine.folder`; absent means defaultOneLineFolder.
// Mirrors normalizeOneLineSettings and rewriteOneLineForRename in
// packages/shared-domain/src/one-line.ts in the desktop repo, held to the
// shared one-line.json examples: change both together.
//
// The clients read and write the lines through the note routes, so this side
// only keeps the setting through a settings round trip and has it follow the
// folder when that is renamed.
const defaultOneLineFolder = "One line a day"

// normalizeOneLineFolder returns "" for the default folder and for a value no
// folder of notes can have: a hidden segment, `..`, or a backslash.
func normalizeOneLineFolder(value string) string {
	parts := []string{}
	for _, seg := range strings.Split(value, "/") {
		s := strings.TrimFunc(seg, isJSWhitespace)
		if s == "" {
			continue
		}
		if strings.HasPrefix(s, ".") || strings.Contains(s, `\`) {
			return ""
		}
		parts = append(parts, s)
	}
	if joined := strings.Join(parts, "/"); joined != defaultOneLineFolder {
		return joined
	}
	return ""
}

func oneLineSettings(folder string) *OneLineSettings {
	if folder = normalizeOneLineFolder(folder); folder == "" {
		return nil
	}
	return &OneLineSettings{Folder: folder}
}

func normalizeOneLineSettings(value *OneLineSettings) *OneLineSettings {
	if value == nil {
		return nil
	}
	return oneLineSettings(value.Folder)
}

// rewriteOneLineForRename follows a folder renamed or moved in the main notes
// area, the default one included. The subpaths are clean and slash-separated.
func rewriteOneLineForRename(oneLine *OneLineSettings, area NoteFolder, oldSub, newSub string) *OneLineSettings {
	folder := defaultOneLineFolder
	if current := normalizeOneLineSettings(oneLine); current != nil {
		folder = current.Folder
	}
	if area != FolderInbox || oldSub == "" || newSub == "" {
		return oneLine
	}
	// Without case, as the clients find the folder, and by code point: a letter
	// and its other case need not take as many bytes.
	runes, old := []rune(folder), []rune(oldSub)
	if len(runes) < len(old) || jsLower(string(runes[:len(old)])) != jsLower(oldSub) {
		return oneLine
	}
	rest := string(runes[len(old):])
	if rest != "" && rest[0] != '/' {
		return oneLine
	}
	return oneLineSettings(newSub + rest)
}

// jsLower is JavaScript's toLowerCase, which keeps the dot of a capital İ: a
// disk that ignores case tells İx from ix as well.
func jsLower(s string) string { return strings.ToLower(strings.ReplaceAll(s, "İ", "i\u0307")) }

// UnmarshalJSON reads `oneLine` leniently and with exact keys, for the reasons
// TemplateFolderSettings does.
func (s *OneLineSettings) UnmarshalJSON(data []byte) error {
	*s = OneLineSettings{}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil {
		return nil
	}
	var folder string
	if json.Unmarshal(fields["folder"], &folder) == nil {
		s.Folder = folder
	}
	return nil
}
