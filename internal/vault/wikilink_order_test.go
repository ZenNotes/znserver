package vault

import (
	"encoding/json"
	"os"
	"testing"
)

// The desktop's shared-domain answers to the same file, from
// packages/bridge-contract/fixtures/wikilink-order.json.
func TestSharedWikilinkOrderContract(t *testing.T) {
	data, err := os.ReadFile("testdata/wikilink-order.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		SchemaVersion int    `json:"schemaVersion"`
		DefaultOrder  string `json:"defaultOrder"`
		Settings      []struct {
			Setting  json.RawMessage `json:"setting"`
			Expected *LinkSettings   `json:"expected"`
		} `json:"settings"`
		Spans []struct {
			Content  string `json:"content"`
			Order    string `json:"order"`
			Embed    bool   `json:"embed"`
			Expected [2]int `json:"expected"`
		} `json:"spans"`
		Rename []struct {
			ID       string `json:"id"`
			Order    string `json:"order"`
			OldPath  string `json:"oldPath"`
			NewTitle string `json:"newTitle"`
			Body     string `json:"body"`
			Expected string `json:"expected"`
			Changed  int    `json:"changed"`
		} `json:"rename"`
		RenameNotes []NoteMeta `json:"renameNotes"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if fixture.SchemaVersion != 1 || len(fixture.Settings) == 0 || len(fixture.Spans) == 0 || len(fixture.Rename) == 0 {
		t.Fatal("unsupported or empty wikilink-order contract fixture")
	}
	if fixture.DefaultOrder != wikilinkOrderTargetAlias {
		t.Errorf("default order %q, want %q", wikilinkOrderTargetAlias, fixture.DefaultOrder)
	}
	for _, tc := range fixture.Settings {
		var settings VaultSettings
		if err := json.Unmarshal([]byte(`{"links":`+string(tc.Setting)+`}`), &settings); err != nil {
			t.Fatalf("%s failed the whole file: %v", tc.Setting, err)
		}
		got := normalizeVaultSettings(settings, PrimaryNotesInbox).Links
		if (got == nil) != (tc.Expected == nil) || (got != nil && *got != *tc.Expected) {
			t.Errorf("links %s: got %+v, want %+v", tc.Setting, got, tc.Expected)
		}
	}
	for _, tc := range fixture.Spans {
		from, to := wikilinkTargetSpan(tc.Content, tc.Order, tc.Embed)
		if [2]int{from, to} != tc.Expected {
			t.Errorf("span of %q (%s, embed %v): got [%d %d], want %v", tc.Content, tc.Order, tc.Embed, from, to, tc.Expected)
		}
	}
	for _, tc := range fixture.Rename {
		got, changed := rewriteWikilinksForRename(tc.Body, fixture.RenameNotes, tc.OldPath, tc.NewTitle, tc.Order)
		if got != tc.Expected || changed != tc.Changed {
			t.Errorf("%s: got %q (%d), want %q (%d)", tc.ID, got, changed, tc.Expected, tc.Changed)
		}
	}
}

func setWikilinkOrder(t *testing.T, v *Vault, order string) {
	t.Helper()
	settings, err := v.GetSettings()
	if err != nil {
		t.Fatal(err)
	}
	settings.Links = &LinkSettings{WikilinkOrder: order}
	if _, err := v.SetSettings(settings); err != nil {
		t.Fatal(err)
	}
}

// The order is kept through a save and a read, and the default leaves no key.
func TestWikilinkOrderSurvivesTheSettingsRoundTrip(t *testing.T) {
	root := t.TempDir()
	v, err := New(root, Options{})
	if err != nil {
		t.Fatal(err)
	}
	setWikilinkOrder(t, v, wikilinkOrderAliasTarget)
	v.invalidateSettingsCache()
	settings, err := v.GetSettings()
	if err != nil {
		t.Fatal(err)
	}
	if wikilinkOrderOf(settings) != wikilinkOrderAliasTarget {
		t.Errorf("read back %+v", settings.Links)
	}
	setWikilinkOrder(t, v, wikilinkOrderTargetAlias)
	var onDisk map[string]json.RawMessage
	if err := json.Unmarshal([]byte(readTestFile(t, root, ".zennotes/vault.json")), &onDisk); err != nil {
		t.Fatal(err)
	}
	if _, ok := onDisk["links"]; ok {
		t.Errorf("the default order left links in vault.json: %s", onDisk["links"])
	}
}

// In a GitLab-order vault a note rename rewrites the side after the pipe, and
// a note found only by its label in the index is still rewritten.
func TestRenameNoteInAGitLabOrderVault(t *testing.T) {
	root := t.TempDir()
	v, err := New(root, Options{})
	if err != nil {
		t.Fatal(err)
	}
	setWikilinkOrder(t, v, wikilinkOrderAliasTarget)
	for path, body := range map[string]string{
		"inbox/Plan.md":  "A plan.\n",
		"inbox/x.md":     "The note.\n",
		"inbox/Links.md": "See [[Plan|x]] and [[Intro|x#Heading]].\n",
	} {
		if _, err := v.WriteNote(path, body); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := v.RenameNote("inbox/Plan.md", "Roadmap"); err != nil {
		t.Fatal(err)
	}
	if got := readTestFile(t, root, "inbox/Links.md"); got != "See [[Plan|x]] and [[Intro|x#Heading]].\n" {
		t.Errorf("renaming the note named like the label changed the link: %q", got)
	}
	if _, err := v.RenameNote("inbox/x.md", "y"); err != nil {
		t.Fatal(err)
	}
	if got := readTestFile(t, root, "inbox/Links.md"); got != "See [[Plan|y]] and [[Intro|y#Heading]].\n" {
		t.Errorf("renaming the linked note: %q", got)
	}
}

// The same for a file: [[label|file]] follows the file, and an embed keeps its
// file first.
func TestRenameAssetInAGitLabOrderVault(t *testing.T) {
	root := t.TempDir()
	v, err := New(root, Options{})
	if err != nil {
		t.Fatal(err)
	}
	setWikilinkOrder(t, v, wikilinkOrderAliasTarget)
	writeTestFile(t, root, "assets/manual.pdf", "pdf")
	if _, err := v.WriteNote("inbox/Docs.md", "Read [[The manual|assets/manual.pdf]] and ![[assets/manual.pdf|600]].\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.RenameAsset("assets/manual.pdf", "guide.pdf"); err != nil {
		t.Fatal(err)
	}
	if got := readTestFile(t, root, "inbox/Docs.md"); got != "Read [[The manual|assets/guide.pdf]] and ![[assets/guide.pdf|600]].\n" {
		t.Errorf("after the rename: %q", got)
	}
	// The default order still reads the file before the pipe.
	if got, n := rewriteAssetReferencesInBody("[[assets/guide.pdf|The manual]]", []AssetMeta{{Path: "assets/guide.pdf"}}, "inbox/Docs.md", "assets/guide.pdf", "assets/g.pdf", wikilinkOrderTargetAlias); got != "[[assets/g.pdf|The manual]]" || n != 1 {
		t.Errorf("default order: %q (%d)", got, n)
	}
}
