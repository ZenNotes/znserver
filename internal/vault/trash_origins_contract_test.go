package vault

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// The shared trash-origins table (testdata/trash-origins.cases.json, copied
// from ZenNotes/zennotes packages/bridge-contract/fixtures by
// tooling/scripts/sync-contract-fixtures.mjs). Every program that moves notes
// in and out of the trash runs it, so all five read and write the record the
// same way.

type trashOriginsCase struct {
	Name       string            `json:"name"`
	Text       *string           `json:"text"`
	Origins    map[string]string `json:"origins"`
	TrashPath  string            `json:"trashPath"`
	From       string            `json:"from"`
	FromFolder string            `json:"fromFolder"`
	To         string            `json:"to"`
	ToFolder   string            `json:"toFolder"`
	Target     string            `json:"target"`
	Dir        string            `json:"dir"`
	After      map[string]string `json:"after"`
}

func toTrashOrigins(in map[string]string) TrashOrigins {
	out := TrashOrigins{}
	for path, origin := range in {
		out[path] = NoteFolder(origin)
	}
	return out
}

func fromTrashOrigins(in TrashOrigins) map[string]string {
	out := map[string]string{}
	for path, origin := range in {
		out[path] = string(origin)
	}
	return out
}

func TestSharedTrashOriginsContract(t *testing.T) {
	data, err := os.ReadFile("testdata/trash-origins.cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Path        string             `json:"path"`
		Parse       []trashOriginsCase `json:"parse"`
		Serialize   []trashOriginsCase `json:"serialize"`
		Record      []trashOriginsCase `json:"record"`
		Restore     []trashOriginsCase `json:"restore"`
		Forget      []trashOriginsCase `json:"forget"`
		ForgetUnder []trashOriginsCase `json:"forgetUnder"`
		Move        []trashOriginsCase `json:"move"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if fixture.Path != internalVaultDir+"/"+trashOriginsFile {
		t.Fatalf("record path = %q, want %s/%s", fixture.Path, internalVaultDir, trashOriginsFile)
	}
	for name, section := range map[string][]trashOriginsCase{
		"parse": fixture.Parse, "serialize": fixture.Serialize, "record": fixture.Record,
		"restore": fixture.Restore, "forget": fixture.Forget, "forgetUnder": fixture.ForgetUnder, "move": fixture.Move,
	} {
		if len(section) == 0 {
			t.Fatalf("section %s is empty", name)
		}
	}
	equal := func(t *testing.T, got TrashOrigins, want map[string]string) {
		t.Helper()
		if want == nil {
			want = map[string]string{}
		}
		if g := fromTrashOrigins(got); !reflect.DeepEqual(g, want) {
			t.Fatalf("got %v, want %v", g, want)
		}
	}
	// Every function returns a record and leaves its input alone.
	unchanged := func(t *testing.T, input TrashOrigins, want map[string]string) {
		t.Helper()
		if g := fromTrashOrigins(input); !reflect.DeepEqual(g, want) && !(len(g) == 0 && len(want) == 0) {
			t.Fatalf("input changed to %v, want %v", g, want)
		}
	}

	for _, tc := range fixture.Parse {
		t.Run("parse/"+tc.Name, func(t *testing.T) {
			var text []byte
			if tc.Text != nil {
				text = []byte(*tc.Text)
			}
			equal(t, parseTrashOrigins(text), tc.Origins)
		})
	}
	for _, tc := range fixture.Serialize {
		t.Run("serialize/"+tc.Name, func(t *testing.T) {
			if tc.Text == nil {
				t.Fatal("serialize case has no text")
			}
			got := string(serializeTrashOrigins(toTrashOrigins(tc.Origins)))
			if got != *tc.Text {
				t.Fatalf("got %q, want %q", got, *tc.Text)
			}
			// And it reads back as itself.
			equal(t, parseTrashOrigins([]byte(got)), tc.Origins)
		})
	}
	for _, tc := range fixture.Record {
		t.Run("record/"+tc.Name, func(t *testing.T) {
			input := toTrashOrigins(tc.Origins)
			equal(t, recordTrashed(input, tc.TrashPath, NoteFolder(tc.From)), tc.After)
			unchanged(t, input, tc.Origins)
		})
	}
	for _, tc := range fixture.Restore {
		t.Run("restore/"+tc.Name, func(t *testing.T) {
			input := toTrashOrigins(tc.Origins)
			if got := restoreTarget(input, tc.TrashPath); string(got) != tc.Target {
				t.Fatalf("target = %q, want %q", got, tc.Target)
			}
			equal(t, forgetTrashed(input, tc.TrashPath), tc.After)
			unchanged(t, input, tc.Origins)
		})
	}
	for _, tc := range fixture.Forget {
		t.Run("forget/"+tc.Name, func(t *testing.T) {
			input := toTrashOrigins(tc.Origins)
			equal(t, forgetTrashed(input, tc.TrashPath), tc.After)
			unchanged(t, input, tc.Origins)
		})
	}
	for _, tc := range fixture.ForgetUnder {
		t.Run("forgetUnder/"+tc.Name, func(t *testing.T) {
			input := toTrashOrigins(tc.Origins)
			equal(t, forgetTrashedUnder(input, tc.Dir), tc.After)
			unchanged(t, input, tc.Origins)
		})
	}
	for _, tc := range fixture.Move {
		t.Run("move/"+tc.Name, func(t *testing.T) {
			input := toTrashOrigins(tc.Origins)
			equal(t, followMove(input, tc.From, NoteFolder(tc.FromFolder), tc.To, NoteFolder(tc.ToFolder)), tc.After)
			unchanged(t, input, tc.Origins)
		})
	}
}
