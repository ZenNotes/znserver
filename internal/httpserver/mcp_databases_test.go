package httpserver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The database tools (#109) are tui's, and the shared scope contract runs them
// through /mcp from there. These check what is this server's: the tools reach a
// database's files through the routes /mcp allows, under the server's own file
// rules, and a credential's access and paths hold for them.

const mcpTrackerSchema = `{"version":1,"idFieldId":"f-id","fields":[
{"id":"f-id","name":"id","type":"text","hidden":true},
{"id":"f-name","name":"Name","type":"text"},
{"id":"f-status","name":"Status","type":"select","options":[{"id":"o1","value":"Todo"}]},
{"id":"f-done","name":"Done","type":"checkbox"}],
"views":[{"id":"v1","name":"Table","type":"table"}],"activeViewId":"v1"}`

func seedMCPDatabases(t *testing.T, root string) {
	t.Helper()
	for rel, body := range map[string]string{
		"inbox/Projects/Tracker.base/data.csv":    "id,Name,Status,Done\nr1,Ship it,Todo,false\n",
		"inbox/Projects/Tracker.base/schema.json": mcpTrackerSchema,
		"inbox/Private/Secrets.base/data.csv":     "id,Name,Status,Done\ns1,Hidden,Todo,false\n",
		"inbox/Private/Secrets.base/schema.json":  mcpTrackerSchema,
	} {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func mustMCP(t *testing.T, url, tool string, args map[string]any) string {
	t.Helper()
	text, failed := mcpCall(t, url, tool, args)
	if failed {
		t.Fatalf("%s %v: %s", tool, args, text)
	}
	return text
}

func TestMCPDatabaseRecordsRoundTrip(t *testing.T) {
	server, s := newMCPServer(t, nil, mcpConfig("write", "inbox/Projects"))
	root := s.currentVault().Root()
	seedMCPDatabases(t, root)
	url := server.URL + "/mcp"

	listed := mustMCP(t, url, "list_databases", map[string]any{})
	if !strings.Contains(listed, "inbox/Projects/Tracker.base/data.csv") || strings.Contains(listed, "Secrets") {
		t.Fatalf("list_databases: %s", listed)
	}

	created := mustMCP(t, url, "create_record", map[string]any{
		"database": "Tracker",
		"values":   map[string]any{"Name": "Write tests", "Status": "Review", "Done": true},
		"page":     true,
	})
	var record struct {
		ID     string         `json:"id"`
		Values map[string]any `json:"values"`
		Page   string         `json:"page"`
	}
	if err := json.Unmarshal([]byte(created), &record); err != nil {
		t.Fatalf("%v: %s", err, created)
	}
	if record.ID == "" || record.Values["Status"] != "Review" || record.Values["Done"] != true || record.Page != "inbox/Projects/Tracker.base/Write tests.md" {
		t.Fatalf("create_record: %s", created)
	}
	// The files were written by this server, under its own rules.
	for _, rel := range []string{"inbox/Projects/Tracker.base/data.csv", "inbox/Projects/Tracker.base/schema.json", record.Page} {
		info, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %o", rel, info.Mode().Perm())
		}
	}
	schema, _ := os.ReadFile(filepath.Join(root, "inbox/Projects/Tracker.base/schema.json"))
	if !strings.Contains(string(schema), `"Review"`) {
		t.Errorf("the new option is not in schema.json:\n%s", schema)
	}

	updated := mustMCP(t, url, "update_record", map[string]any{"database": "Tracker", "id": "r1", "values": map[string]any{"Done": "yes"}})
	if !strings.Contains(updated, `"Done": true`) {
		t.Fatalf("update_record: %s", updated)
	}
	mustMCP(t, url, "delete_record", map[string]any{"database": "Tracker", "id": record.ID})
	data, _ := os.ReadFile(filepath.Join(root, "inbox/Projects/Tracker.base/data.csv"))
	if got := string(data); got != "id,Name,Status,Done\nr1,Ship it,Todo,true\n" {
		t.Errorf("data.csv after the round trip:\n%s", got)
	}

	if text, failed := mcpCall(t, url, "read_record", map[string]any{"database": "inbox/Private/Secrets.base", "id": "s1"}); !failed || !strings.Contains(text, "No database matches") {
		t.Errorf("a database outside the credential's paths: %s", text)
	}
}

func TestMCPReadCredentialCannotChangeRecords(t *testing.T) {
	server, s := newMCPServer(t, nil, mcpConfig("read"))
	root := s.currentVault().Root()
	seedMCPDatabases(t, root)
	url := server.URL + "/mcp"
	if text := mustMCP(t, url, "read_record", map[string]any{"database": "Tracker", "id": "r1"}); !strings.Contains(text, "Ship it") {
		t.Fatalf("read_record: %s", text)
	}
	for _, tool := range []string{"create_record", "update_record", "delete_record"} {
		text, failed := mcpCall(t, url, tool, map[string]any{"database": "Tracker", "id": "r1", "values": map[string]any{"Name": "x"}})
		if !failed || !strings.Contains(text, "Unknown tool") {
			t.Errorf("%s for a read credential: %s", tool, text)
		}
	}
	data, _ := os.ReadFile(filepath.Join(root, "inbox/Projects/Tracker.base/data.csv"))
	if string(data) != "id,Name,Status,Done\nr1,Ship it,Todo,false\n" {
		t.Errorf("data.csv changed:\n%s", data)
	}
}
