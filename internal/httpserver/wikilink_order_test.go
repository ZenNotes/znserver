package httpserver

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/ZenNotes/znserver/internal/config"
)

// The vault's wikilink order over HTTP (ZenNotes#1189): the capability says the
// server keeps it, a settings save keeps it, and a client that leaves `links`
// out (an app that does not know it) leaves it as it was.
func TestWikilinkOrderOverHTTP(t *testing.T) {
	root := t.TempDir()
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

	if got := string(send("GET", "/api/capabilities", nil)["supportsWikilinkOrder"]); got != "true" {
		t.Errorf("supportsWikilinkOrder = %s", got)
	}
	gitlab := `{"wikilinkOrder":"alias-target"}`
	links := func(settings map[string]json.RawMessage) string { return string(settings["links"]) }
	next := send("GET", "/api/vault/settings", nil)
	for _, tc := range []struct{ sent, want string }{
		{gitlab, gitlab},
		{"", gitlab},
		{`{}`, ""},
		{"", ""},
		{`{"wikilinkOrder":"target-alias"}`, ""},
		{gitlab, gitlab},
		{`null`, ""},
	} {
		delete(next, "links")
		if tc.sent != "" {
			next["links"] = json.RawMessage(tc.sent)
		}
		if got := links(send("POST", "/api/vault/settings", next)); got != tc.want {
			t.Errorf("POST with links %q answered %q, want %q", tc.sent, got, tc.want)
		}
		if got := links(send("GET", "/api/vault/settings", nil)); got != tc.want {
			t.Errorf("after links %q GET answered %q, want %q", tc.sent, got, tc.want)
		}
	}
}
