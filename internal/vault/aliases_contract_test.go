package vault

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// The shared alias table (testdata/aliases.cases.json, copied from
// ZenNotes/zennotes packages/bridge-contract/fixtures by
// tooling/scripts/sync-contract-fixtures.mjs). Its `read` section is which names
// a note's frontmatter gives, so a note answers to the same ones in every app.
func TestSharedAliasesContract(t *testing.T) {
	data, err := os.ReadFile("testdata/aliases.cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Read []struct {
			Name    string   `json:"name"`
			Body    string   `json:"body"`
			Aliases []string `json:"aliases"`
		} `json:"read"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Read) == 0 {
		t.Fatal("no cases")
	}
	for _, tc := range fixture.Read {
		t.Run(tc.Name, func(t *testing.T) {
			if got := frontmatterAliases(tc.Body); !reflect.DeepEqual(got, tc.Aliases) {
				t.Fatalf("got %q, want %q", got, tc.Aliases)
			}
		})
	}
}

// The desktop app writes the same cache file. What an older server (5, 7) or the
// app (6, 8) read from `aliases` is not taken over: the notes are read again.
func TestListNotesReadsAliasesAgainAfterAnotherCacheVersion(t *testing.T) {
	for _, version := range []int{5, 6, 7, 8} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			v, err := New(t.TempDir(), Options{})
			if err != nil {
				t.Fatal(err)
			}
			meta, err := v.WriteNote("inbox/Samwise Gamgee.md", "---\naliases: Sam, Samwise\n---\n")
			if err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(filepath.Join(v.Root(), filepath.FromSlash(meta.Path)))
			if err != nil {
				t.Fatal(err)
			}
			meta.Aliases = []string{"Sam, Samwise"}
			raw, err := json.Marshal(persistedNoteMetaCache{Version: version, Entries: []persistedNoteMetaEntry{{Path: meta.Path, MtimeMs: mtimeMs(info), Size: info.Size(), Meta: meta}}})
			if err != nil {
				t.Fatal(err)
			}
			cachePath := v.noteMetaCachePath()
			if err := os.MkdirAll(filepath.Dir(cachePath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cachePath, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			v.invalidateNoteMetaCache()
			notes, err := v.ListNotes()
			if err != nil {
				t.Fatal(err)
			}
			if got, ok := findNoteMeta(notes, meta.Path); !ok || !reflect.DeepEqual(got.Aliases, []string{"Sam", "Samwise"}) {
				t.Fatalf("aliases = %q", got.Aliases)
			}
		})
	}
}
