package vault

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSharedOneLineContract(t *testing.T) {
	data, err := os.ReadFile("testdata/one-line.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		SchemaVersion int    `json:"schemaVersion"`
		DefaultFolder string `json:"defaultFolder"`
		Folders       []struct {
			Setting  json.RawMessage `json:"setting"`
			Expected *string         `json:"expected"`
		} `json:"folders"`
		Rename []struct {
			ID       string     `json:"id"`
			Folder   *string    `json:"folder"`
			Area     NoteFolder `json:"area"`
			From     string     `json:"from"`
			To       string     `json:"to"`
			Expected *string    `json:"expected"`
		} `json:"rename"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if fixture.SchemaVersion != 1 || len(fixture.Folders) == 0 || len(fixture.Rename) == 0 {
		t.Fatal("unsupported or empty one-line contract fixture")
	}
	if fixture.DefaultFolder != defaultOneLineFolder {
		t.Errorf("default folder %q, want %q", defaultOneLineFolder, fixture.DefaultFolder)
	}
	check := func(name string, got *OneLineSettings, want *string) {
		t.Helper()
		if (got == nil) != (want == nil) || (got != nil && got.Folder != *want) {
			t.Errorf("%s: got %+v, want %v", name, got, want)
		}
	}
	for _, tc := range fixture.Folders {
		var settings VaultSettings
		if err := json.Unmarshal([]byte(`{"oneLine":`+string(tc.Setting)+`}`), &settings); err != nil {
			t.Fatalf("%s failed the whole file: %v", tc.Setting, err)
		}
		check(string(tc.Setting), normalizeVaultSettings(settings, PrimaryNotesInbox).OneLine, tc.Expected)
	}
	for _, tc := range fixture.Rename {
		var current *OneLineSettings
		if tc.Folder != nil {
			current = &OneLineSettings{Folder: *tc.Folder}
		}
		check(tc.ID, rewriteOneLineForRename(current, tc.Area, tc.From, tc.To), tc.Expected)
	}
}

func TestRenameFolderCarriesOneLine(t *testing.T) {
	for _, tc := range []struct {
		name, settings, file, from, to, want string
		area                                 NoteFolder
	}{
		{"the default folder", `{}`, "inbox/One line a day/2026.md", "One line a day", "Diary", "Diary", FolderInbox},
		{"back to the default", `{"oneLine":{"folder":"Diary"}}`, "inbox/Diary/2026.md", "Diary", "One line a day", "", FolderInbox},
		{"a folder around it, spelled loosely", `{"oneLine":{"folder":"Me/Diary"}}`, "inbox/Me/Diary/2026.md", "/Me/", "Life//Me/", "Life/Me/Diary", FolderInbox},
		{"the vault root", `{"primaryNotesLocation":"root"}`, "One line a day/2026.md", "One line a day", "Diary", "Diary", FolderInbox},
		{"a remapped inbox", `{"primaryNotesLocation":"inbox","systemFolderPaths":{"inbox":"Notes"}}`, "Notes/One line a day/2026.md", "One line a day", "Diary", "Diary", FolderInbox},
		{"the same name in the archive", `{}`, "archive/One line a day/2026.md", "One line a day", "Diary", "", FolderArchive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newTemplateFolderVault(t, tc.settings, map[string]string{tc.file: "- 2026-01-01 A\n"})
			if _, err := v.RenameFolder(tc.area, tc.from, tc.to); err != nil {
				t.Fatal(err)
			}
			settings, err := v.GetSettings()
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			if settings.OneLine != nil {
				got = settings.OneLine.Folder
			}
			if got != tc.want {
				t.Errorf("journal folder = %q, want %q", got, tc.want)
			}
			raw, err := os.ReadFile(filepath.Join(v.root, ".zennotes", "vault.json"))
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" && strings.Contains(string(raw), "oneLine") {
				t.Errorf("the default folder is spelled out: %s", raw)
			}
		})
	}
}
