package httpserver

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/ZenNotes/znserver/internal/config"
)

// The journal's folder over HTTP, as a client renames it: the capability says
// the server keeps it, a settings save keeps it, and a folder rename moves it.
func TestOneLineFolderOverHTTP(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "inbox", "Diary")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "2026.md"), []byte("- 2026-12-21 A line.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	server, _ := newTestServer(t, config.Config{
		VaultPath:        root,
		DefaultVaultPath: root,
		Bind:             "127.0.0.1:7878",
		AuthToken:        "secret-token",
		BrowseRoots:      []string{root},
	})
	client := &http.Client{Jar: loginAndJar(t, server, "secret-token")}
	send := func(method, path string, payload any) map[string]json.RawMessage {
		t.Helper()
		var body bytes.Buffer
		if payload != nil {
			if err := json.NewEncoder(&body).Encode(payload); err != nil {
				t.Fatal(err)
			}
		}
		req, err := http.NewRequest(method, server.URL+path, &body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]json.RawMessage
		if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &out) != nil {
			t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, raw)
		}
		return out
	}

	if got := string(send("GET", "/api/capabilities", nil)["supportsOneLineFolder"]); got != "true" {
		t.Errorf("supportsOneLineFolder = %s", got)
	}
	next := send("GET", "/api/vault/settings", nil)
	next["oneLine"] = json.RawMessage(`{"folder":" Diary/ "}`)
	if got := string(send("POST", "/api/vault/settings", next)["oneLine"]); got != `{"folder":"Diary"}` {
		t.Errorf("POST answered oneLine %s", got)
	}
	send("POST", "/api/folders/rename", map[string]string{"folder": "inbox", "oldSubpath": "Diary", "newSubpath": "Journal"})
	if got := string(send("GET", "/api/vault/settings", nil)["oneLine"]); got != `{"folder":"Journal"}` {
		t.Errorf("after the rename GET answered oneLine %s", got)
	}
}
