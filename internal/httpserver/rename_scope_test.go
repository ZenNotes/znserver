package httpserver

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ZenNotes/znserver/internal/config"
)

// ZenNotes/znserver#123: a client that sees part of the vault renames without the
// server writing into the notes it cannot see. Everyone else's rename is unchanged.
func TestScopedRenameOverHTTP(t *testing.T) {
	const renamed = `"path":"inbox/Shared/Plan B.md"`
	for name, c := range map[string]struct {
		scope       string
		status      int
		run, diary  string
		wantInReply string
	}{
		"no scope":         {``, 200, "[[Plan B]]", "[[Plan B]]", renamed},
		"one note":         {`,"scope":{"path":"inbox/Shared/Plan B.md","rewriteLinksIn":["inbox/Shared/Run.md"]}`, 200, "[[Plan B]]", "[[Plan]]", renamed},
		"an empty list":    {`,"scope":{"path":"inbox/Shared/Plan B.md","rewriteLinksIn":[]}`, 200, "[[Plan]]", "[[Plan]]", renamed},
		"a null list":      {`,"scope":{"path":"inbox/Shared/Plan B.md","rewriteLinksIn":null}`, 200, "[[Plan]]", "[[Plan]]", renamed},
		"an empty scope":   {`,"scope":{}`, 409, "[[Plan]]", "[[Plan]]", ""},
		"a path it is not": {`,"scope":{"path":"inbox/Shared/Other.md","rewriteLinksIn":["inbox/Shared/Run.md"]}`, 409, "[[Plan]]", "[[Plan]]", ""},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			for rel, body := range map[string]string{"Shared/Plan.md": "# Plan\n", "Shared/Run.md": "[[Plan]]", "Hidden/Diary.md": "[[Plan]]"} {
				abs := filepath.Join(root, "inbox", filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			server, _ := newTestServer(t, config.Config{VaultPath: root})
			response, err := http.Post(server.URL+"/api/notes/rename", "application/json",
				strings.NewReader(`{"path":"inbox/Shared/Plan.md","title":"Plan B"`+c.scope+`}`))
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			reply, _ := io.ReadAll(response.Body)
			if response.StatusCode != c.status || !strings.Contains(string(reply), c.wantInReply) {
				t.Errorf("%d %s", response.StatusCode, reply)
			}
			run, _ := os.ReadFile(filepath.Join(root, "inbox/Shared/Run.md"))
			diary, _ := os.ReadFile(filepath.Join(root, "inbox/Hidden/Diary.md"))
			if string(run) != c.run || string(diary) != c.diary {
				t.Errorf("Run %q, Diary %q", run, diary)
			}
		})
	}
}
