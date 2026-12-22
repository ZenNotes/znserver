package httpserver

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ZenNotes/znserver/internal/config"
)

// The exchange a client has to archive a folder (ZenNotes#1188): the
// capability it looks for, and the steps it follows its open notes by.
func TestFolderMoveOverHTTP(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "inbox", "Work"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "inbox", "Work", "Plan.md"), []byte("plan"), 0o644); err != nil {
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
	resp, err := client.Get(server.URL + "/api/capabilities")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var capabilities map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&capabilities); err != nil || capabilities["supportsFolderMove"] != true {
		t.Errorf("supportsFolderMove = %v (%v)", capabilities["supportsFolderMove"], err)
	}
	body, _ := json.Marshal(map[string]string{"folder": "inbox", "subpath": "Work", "targetFolder": "archive"})
	moved, err := client.Post(server.URL+"/api/folders/move", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer moved.Body.Close()
	raw, _ := io.ReadAll(moved.Body)
	if got, want := strings.TrimSpace(string(raw)), `{"steps":[{"from":"inbox/Work","to":"archive/Work","directory":true}]}`; moved.StatusCode != http.StatusOK || got != want {
		t.Errorf("%d %s", moved.StatusCode, got)
	}
	if _, err := os.Stat(filepath.Join(root, "archive", "Work", "Plan.md")); err != nil {
		t.Error(err)
	}
}
