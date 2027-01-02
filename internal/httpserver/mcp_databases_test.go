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

// The tools that shape a database (#134) write through the same routes, and a
// credential's paths hold for where a new one goes as for the ones there are.
func TestMCPDatabaseDesignRoundTrip(t *testing.T) {
	server, s := newMCPServer(t, nil, mcpConfig("write", "inbox/Projects"))
	root := s.currentVault().Root()
	seedMCPDatabases(t, root)
	url := server.URL + "/mcp"

	made := mustMCP(t, url, "create_database", map[string]any{
		"title":   "Orders",
		"subpath": "Projects/Shop",
		"fields": []any{
			map[string]any{"name": "Item"},
			map[string]any{"name": "Price", "type": "number"},
			map[string]any{"name": "Twice", "type": "number", "formula": "=[@Price]*2"},
			map[string]any{"name": "Stage", "type": "select", "options": []any{"New", "Sent"}},
		},
		"views": []any{map[string]any{"type": "board"}, map[string]any{"name": "Dear", "filters": []any{map[string]any{"field": "Twice", "op": "gt", "value": 50}}}},
	})
	const orders = "inbox/Projects/Shop/Orders.base"
	if !strings.Contains(made, orders+"/data.csv") || !strings.Contains(made, `"groupBy": "Stage"`) {
		t.Fatalf("create_database: %s", made)
	}
	for _, rel := range []string{orders + "/data.csv", orders + "/schema.json"} {
		info, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %o", rel, info.Mode().Perm())
		}
	}
	if got := mustMCP(t, url, "create_record", map[string]any{"database": "Orders", "values": map[string]any{"Item": "Lamp", "Price": 30}}); !strings.Contains(got, `"Twice": 60`) {
		t.Errorf("create_record: %s", got)
	}
	mustMCP(t, url, "update_database", map[string]any{"database": "Orders", "fields": []any{map[string]any{"field": "Price", "name": "Cost"}}})
	if got := mustMCP(t, url, "delete_field", map[string]any{"database": "Orders", "field": "Stage"}); !strings.Contains(got, `"valuesDeleted": 0`) {
		t.Errorf("delete_field: %s", got)
	}
	mustMCP(t, url, "delete_view", map[string]any{"database": "Orders", "view": "Board"})
	data, err := os.ReadFile(filepath.Join(root, orders, "data.csv"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(data), "id,Item,Cost,Twice\n") || !strings.Contains(string(data), ",Lamp,30,60\n") {
		t.Errorf("data.csv after the round trip:\n%s", data)
	}

	secret := filepath.Join(root, "inbox/Private/Secrets.base/schema.json")
	before, err := os.ReadFile(secret)
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range []struct {
		tool, want string
		args       map[string]any
	}{
		{"create_database", "only inside: inbox/Projects", map[string]any{"title": "Out", "subpath": "Private"}},
		{"create_database", "only inside: inbox/Projects", map[string]any{"title": "Out", "subpath": "Projects/../Private"}},
		{"create_database", "only inside: inbox/Projects", map[string]any{"title": "Out"}},
		{"update_database", "No database matches", map[string]any{"database": "Secrets", "fields": []any{map[string]any{"name": "X"}}}},
		{"delete_field", "No database matches", map[string]any{"database": "inbox/Private/Secrets.base", "field": "Status"}},
		{"delete_view", "No database matches", map[string]any{"database": "INBOX/PRIVATE/SECRETS.BASE", "view": "Table"}},
	} {
		if text, failed := mcpCall(t, url, call.tool, call.args); !failed || !strings.Contains(text, call.want) {
			t.Errorf("%s %v: %s", call.tool, call.args, text)
		}
	}
	if after, err := os.ReadFile(secret); err != nil || string(after) != string(before) {
		t.Errorf("a database outside the credential's paths changed:\n%s", after)
	}
	for _, dir := range []string{"", "inbox", "inbox/*"} {
		if found, _ := filepath.Glob(filepath.Join(root, filepath.FromSlash(dir), "Out.base")); len(found) > 0 {
			t.Errorf("created outside the credential's paths: %v", found)
		}
	}
}

func TestMCPDatabaseDesignNeedsWriteAccess(t *testing.T) {
	for _, access := range []string{"read", "comment"} {
		server, s := newMCPServer(t, nil, mcpConfig(access))
		root := s.currentVault().Root()
		seedMCPDatabases(t, root)
		for tool, args := range map[string]map[string]any{
			"create_database": {"title": "New"},
			"update_database": {"database": "Tracker", "fields": []any{map[string]any{"name": "X"}}},
			"delete_field":    {"database": "Tracker", "field": "Status"},
			"delete_view":     {"database": "Tracker", "view": "Table"},
		} {
			if text, failed := mcpCall(t, server.URL+"/mcp", tool, args); !failed || !strings.Contains(text, "Unknown tool") {
				t.Errorf("%s for a %s credential: %s", tool, access, text)
			}
		}
		schema, _ := os.ReadFile(filepath.Join(root, "inbox/Projects/Tracker.base/schema.json"))
		if string(schema) != mcpTrackerSchema {
			t.Errorf("schema.json changed:\n%s", schema)
		}
	}
}
