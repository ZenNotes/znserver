package httpserver

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ZenNotes/znserver"
	"github.com/ZenNotes/znserver/internal/config"
	"github.com/ZenNotes/znserver/internal/vault"
	"github.com/ZenNotes/znserver/internal/watcher"
	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

// Per-request body envelope allowances applied on top of the
// configured note/asset size limits. They cover JSON keys + structural
// overhead (writeNote) and multipart boundaries + form fields
// (uploadAsset). Generous enough to never reject a payload that's
// within the configured limit.
const (
	jsonEnvelopeBytes      int64 = 64 << 10  // 64 KiB
	multipartOverheadBytes int64 = 256 << 10 // 256 KiB
)

type Server struct {
	mu              sync.RWMutex
	Config          config.Config
	Vault           *vault.Vault
	Watcher         *watcher.Watcher
	Static          fs.FS // embedded web bundle, may be nil in dev
	sessions        *sessionStore
	loginLimiter    *attemptLimiter
	wsRejectLimiter *attemptLimiter
	loggedOrigins   sync.Map // origin -> struct{}; dedupes CORS-rejection logs
	// loggedOriginCount is how many are in loggedOrigins.
	loggedOriginCount atomic.Int64

	// Set once by EnableMCP before Router runs, and read-only after. mcp stays nil
	// unless MCP is on, in which case /mcp is not routed at all.
	mcp       http.Handler
	mcpTokens map[[sha256.Size]byte]bool
	// mcpResponseBytes is mcpResponseLimit, worked out once.
	mcpResponseBytes int64
	// self is the finished router, which the MCP tools call in-process.
	self http.Handler

	// The sync maintenance loop (sync.go), once StartSyncMaintenance runs.
	// Guarded by syncMaintMu, never by mu.
	syncMaintMu     sync.Mutex
	syncCtx         context.Context
	syncCancel      context.CancelFunc
	syncVaultCancel func()
}

func init() {
	// Go's builtin MIME table lacks web-font types, and static assets are served
	// with X-Content-Type-Options: nosniff, so register them explicitly. The web
	// bundle self-hosts Excalidraw's woff2 fonts under /excalidraw-assets/.
	_ = mime.AddExtensionType(".woff2", "font/woff2")
	_ = mime.AddExtensionType(".woff", "font/woff")
	_ = mime.AddExtensionType(".ttf", "font/ttf")
	_ = mime.AddExtensionType(".otf", "font/otf")
}

func New(v *vault.Vault, w *watcher.Watcher, static fs.FS, cfg config.Config) *Server {
	// Opt-in: persist browser sessions next to the host config so they survive a
	// restart. Off by default — an empty path keeps the store purely in-memory.
	sessionsPath := ""
	if cfg.PersistSessions {
		sessionsPath = config.SessionsPath()
	}
	return &Server{
		Vault:           v,
		Watcher:         w,
		Static:          static,
		Config:          cfg,
		sessions:        newSessionStore(sessionsPath),
		loginLimiter:    newAttemptLimiter(10*time.Minute, 10),
		wsRejectLimiter: newAttemptLimiter(1*time.Minute, 20),
	}
}

func (s *Server) currentVault() *vault.Vault {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Vault
}

func (s *Server) currentWatcher() *watcher.Watcher {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Watcher
}

func (s *Server) currentConfig() config.Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Config
}

func (s *Server) switchVaultRoot(nextPath string) (*vault.Vault, error) {
	cfg := s.currentConfig()
	nextVault, err := vault.New(nextPath, VaultOptions(cfg))
	if err != nil {
		return nil, err
	}
	// Non-fatal: a vault switch must not fail just because inotify is
	// unavailable; fall back to a no-op watcher in that case. (#179)
	nextWatcher := watcher.StartOrDisabled(nextVault.Root(), cfg.DisableWatcher)
	// Seed the new watcher with this vault's folder layout, as startup does
	// (main.go). Without it the watcher sorts events into the default system
	// folder names until vault.json next changes, so a vault that remaps
	// Trash or Inbox reports its notes in the wrong folder after a switch.
	if settings, err := nextVault.GetSettings(); err == nil {
		nextWatcher.SetFolderPaths(settings.SystemFolderPaths)
	}

	s.mu.Lock()
	prevWatcher := s.Watcher
	s.Vault = nextVault
	s.Watcher = nextWatcher
	s.Config.VaultPath = nextVault.Root()
	cfg = s.Config
	s.mu.Unlock()

	if prevWatcher != nil {
		prevWatcher.Close()
	}
	s.restartSyncMaintenance(nextVault, nextWatcher)
	_ = config.SaveHost(cfg)
	return nextVault, nil
}

// VaultOptions are the vault settings a config asks for, the same at startup
// and on a vault switch.
func VaultOptions(cfg config.Config) vault.Options {
	return vault.Options{
		FileMode:         cfg.VaultFileMode,
		DirMode:          cfg.VaultDirMode,
		MaxAssetBytes:    cfg.MaxAssetBytes,
		MaxNoteBytes:     cfg.MaxNoteBytes,
		SyncLogRetention: cfg.SyncLogRetention,
	}
}

func (s *Server) Router() http.Handler {
	inner := chi.NewRouter()
	inner.Route("/api", func(r chi.Router) {
		r.Get("/healthz", s.healthz)
		r.Get("/version", s.version)
		r.Get("/capabilities", s.capabilities)
		r.Get("/platform", s.platform)
		r.Get("/session", s.sessionStatus)
		r.Post("/session/login", s.sessionLogin)
		r.Post("/session/logout", s.sessionLogout)

		r.Group(func(r chi.Router) {
			r.Use(s.requireAuth)
			s.registerProtectedRoutes(r)
		})
	})

	// Legacy root-level API compatibility. Keep this around so the web client
	// still works during partial restarts or when an older bundle is cached.
	inner.Get("/healthz", s.healthz)
	inner.Get("/version", s.version)
	inner.Get("/capabilities", s.capabilities)
	inner.Get("/platform", s.platform)
	inner.Get("/session", s.sessionStatus)
	inner.Post("/session/login", s.sessionLogin)
	inner.Post("/session/logout", s.sessionLogout)
	inner.Group(func(r chi.Router) {
		r.Use(s.requireAuth)
		s.registerProtectedRoutes(r)
	})

	// Outside requireAuth, which takes the server's token: /mcp has its own.
	if s.mcp != nil {
		inner.Handle("/mcp", s.mcp)
	}

	// Static / PWA fallback.
	if s.Static != nil {
		inner.Get("/*", s.serveStatic)
	}

	outer := chi.NewRouter()
	outer.Use(middleware.RequestID)
	// Intentionally not using middleware.RealIP: it rewrites
	// r.RemoteAddr from X-Forwarded-For unconditionally, which would
	// let any client spoof the rate-limit and audit identity.
	// clientAddressKey() does trust-aware extraction instead.
	outer.Use(s.securityHeadersMiddleware)
	outer.Use(s.hostGuard)
	outer.Use(s.corsMiddleware)
	outer.Use(s.crossSiteGuard)
	outer.Use(middleware.Recoverer)

	s.self = outer
	basePath := s.currentConfig().BasePath
	if basePath != "" {
		outer.Mount(basePath, inner)
		return outer
	}
	outer.Mount("/", inner)
	return outer
}

func (s *Server) registerProtectedRoutes(r chi.Router) {
	r.Post("/session/rotate-token", s.sessionRotateToken)

	r.Get("/vault", s.vaultInfo)
	r.Get("/vault/settings", s.vaultSettings)
	r.Post("/vault/settings", s.setVaultSettings)
	r.Post("/vault/select", s.selectVault)
	r.Get("/fs/browse", s.browseDirectories)

	r.Get("/notes", s.listNotes)
	r.Get("/folders", s.listFolders)
	r.Get("/assets", s.listAssets)
	r.Get("/assets/exists", s.assetsExists)
	r.Get("/assets/raw", s.rawAsset)
	r.Post("/assets/upload", s.uploadAsset)
	r.Post("/assets/rename", s.renameAsset)
	r.Post("/assets/move", s.moveAsset)
	r.Post("/assets/duplicate", s.duplicateAsset)
	r.Post("/assets/delete", s.deleteAsset)
	r.Get("/assets/deleted", s.listDeletedAssets)
	r.Post("/assets/restore", s.restoreDeletedAsset)
	r.Post("/assets/purge", s.purgeDeletedAsset)
	r.Post("/assets/empty-deleted", s.emptyDeletedAssets)

	r.Get("/notes/read", s.readNote)
	r.Get("/comments/read", s.readComments)
	r.Post("/comments/write", s.writeComments)
	r.Post("/notes/write", s.writeNote)
	r.Post("/notes/create", s.createNote)
	r.Post("/excalidraw/create", s.createExcalidraw)
	r.Post("/notes/rename", s.renameNote)
	r.Post("/notes/delete", s.deleteNote)
	r.Post("/notes/trash", s.trashNote)
	r.Post("/notes/restore", s.restoreNote)
	r.Post("/notes/empty-trash", s.emptyTrash)
	r.Post("/notes/archive", s.archiveNote)
	r.Post("/notes/unarchive", s.unarchiveNote)
	r.Post("/notes/duplicate", s.duplicateNote)
	r.Post("/notes/move", s.moveNote)

	r.Post("/folders/create", s.createFolder)
	r.Post("/folders/rename", s.renameFolder)
	r.Post("/folders/move", s.moveFolder)
	r.Post("/folders/delete", s.deleteFolder)
	r.Post("/folders/duplicate", s.duplicateFolder)

	r.Get("/templates", s.listTemplates)
	r.Get("/templates/read", s.readTemplate)
	r.Post("/templates/write", s.writeTemplate)
	r.Post("/templates/delete", s.deleteTemplate)

	r.Get("/search/capabilities", s.searchCapabilities)
	r.Get("/search/text", s.searchText)

	r.Get("/tasks", s.allTasks)
	r.Get("/tasks/for", s.tasksFor)

	r.Post("/demo/generate", s.demoGenerate)
	r.Post("/demo/remove", s.demoRemove)

	r.Get("/workflows", s.listWorkflows)
	r.Post("/workflows/write", s.writeWorkflow)
	r.Post("/workflows/delete", s.deleteWorkflow)
	r.Post("/workflows/apply", s.applyWorkflow)
	r.Post("/workflows/undo", s.undoWorkflowRun)
	r.Get("/workflows/runs", s.listWorkflowRuns)
	r.Post("/workflows/runs/delete", s.deleteWorkflowRuns)

	r.Get("/watch", s.watchWS)

	r.Get("/sync/manifest", s.syncManifest)
	r.Get("/sync/changes", s.syncChanges)
	r.Get("/sync/revision", s.syncRevision)
	r.Post("/sync/mutations", s.syncMutations)
}

func platformName() string {
	switch runtime.GOOS {
	case "darwin":
		return "darwin"
	case "windows":
		return "win32"
	default:
		return "linux"
	}
}

func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := s.currentConfig()
		expected := strings.TrimSpace(cfg.AuthToken)
		if expected == "" {
			next.ServeHTTP(w, r)
			return
		}

		provided := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if subtleCompare(provided, expected) || s.requestAuthenticatedViaSession(r) {
			next.ServeHTTP(w, r)
			return
		}

		if strings.HasSuffix(r.URL.Path, "/watch") || r.URL.Path == "/watch" {
			if !s.wsRejectLimiter.allow(s.clientAddressKey(r)) {
				http.Error(w, "too many unauthorized websocket attempts", http.StatusTooManyRequests)
				return
			}
		}

		w.Header().Set("WWW-Authenticate", `Bearer realm="ZenNotes"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
}

// --- Responses ---

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	var statusErr httpStatusError
	if errors.As(err, &statusErr) {
		http.Error(w, statusErr.Error(), statusErr.code)
		return
	}
	if errors.Is(err, vault.ErrPathEscape) || errors.Is(err, vault.ErrThroughSymlink) || errors.Is(err, vault.ErrOwnFolder) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if errors.Is(err, vault.ErrInvalidWorkflow) || errors.Is(err, vault.ErrInvalidTemplate) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if errors.Is(err, vault.ErrWorkflowConflict) || errors.Is(err, vault.ErrNoteChanged) || errors.Is(err, vault.ErrNoteNameTaken) {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	// A missing file is the caller's answer, not our failure. Clients rely on
	// this to tell "absent" apart from "broken": desktop remote databases map
	// 404 to null and surface everything else.
	if errors.Is(err, os.ErrNotExist) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	// Asking to read a directory as a file is a malformed request, not a
	// server failure, and saying 500 sent one report chasing a broken server
	// that was working correctly.
	//
	// The vault layer classifies this from its own stat, because the errno is
	// not portable: reading a directory gives EISDIR on Unix and
	// ERROR_INVALID_FUNCTION on Windows, which is how this answered 400 on
	// macOS and Linux and 500 on Windows for two weeks. EISDIR stays as a
	// fallback for read paths that have not been classified, where it is still
	// right on the platforms that produce it.
	if errors.Is(err, vault.ErrIsDirectory) || errors.Is(err, syscall.EISDIR) {
		http.Error(w, "path is a directory, not a file", http.StatusBadRequest)
		return
	}
	log.Printf("handler error: %v", err)
	http.Error(w, "internal server error", http.StatusInternalServerError)
}

// Error body for the vault-picker routes (/fs/browse, /vault/select).
//
// Every other route answers an error with plain text, which is fine because
// nothing has to tell those errors apart from anything else. These two do: a
// server that predates the routes answers with the router's own plain-text
// 404, and a current server answers a vanished directory with a 404 of its
// own. Only the JSON body distinguishes them, so the web client shows "that
// directory is gone" instead of "upgrade your server" (and vice versa).
type routeErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeCodedError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	message := "internal server error"
	var statusErr httpStatusError
	switch {
	case errors.As(err, &statusErr):
		status, message = statusErr.code, statusErr.Error()
	case errors.Is(err, vault.ErrPathEscape), errors.Is(err, vault.ErrThroughSymlink):
		status, message = http.StatusBadRequest, err.Error()
	case errors.Is(err, os.ErrNotExist):
		status, message = http.StatusNotFound, err.Error()
	default:
		log.Printf("handler error: %v", err)
	}
	writeJSON(w, status, routeErrorBody{Code: errorCodeForStatus(status), Message: message})
}

func errorCodeForStatus(status int) string {
	switch status {
	case http.StatusNotFound:
		return "not_found"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusBadRequest:
		return "bad_request"
	case http.StatusConflict:
		return "conflict"
	default:
		return "internal_error"
	}
}

// readJSON decodes a request body that says it is JSON, and refuses any other.
// An HTML form can send text/plain, urlencoded or multipart to any site with no
// preflight, and a text/plain body can hold valid JSON, so the label is what
// tells a client's request from a form's. application/json cannot come from a
// form, and every client of this API sends it.
func readJSON[T any](r *http.Request, out *T) error {
	if !isJSONContentType(r.Header.Get("Content-Type")) {
		return httpStatusError{
			code: http.StatusUnsupportedMediaType,
			msg:  "request body must be JSON sent as Content-Type: application/json",
		}
	}
	return json.NewDecoder(r.Body).Decode(out)
}

func isJSONContentType(value string) bool {
	mediaType, _, err := mime.ParseMediaType(value)
	return err == nil && mediaType == "application/json"
}

// writeBodyError answers a body readJSON could not take: 415 for one that is not
// JSON, 400 for JSON that does not decode.
func writeBodyError(w http.ResponseWriter, err error) {
	var statusErr httpStatusError
	if errors.As(err, &statusErr) {
		http.Error(w, statusErr.Error(), statusErr.code)
		return
	}
	http.Error(w, err.Error(), http.StatusBadRequest)
}

// --- Handlers: meta ---

func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) version(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"version": znserver.Version(),
		"go":      runtime.Version(),
	})
}

func (s *Server) capabilities(w http.ResponseWriter, _ *http.Request) {
	cfg := s.currentConfig()
	writeJSON(w, http.StatusOK, map[string]any{
		// The release this binary was built from, which clients print in bug
		// reports (`:version` and Settings' version details).
		"version":                   znserver.Version(),
		"platform":                  platformName(),
		"authRequired":              strings.TrimSpace(cfg.AuthToken) != "",
		"supportsSessionLogin":      true,
		"browseRootsEnforced":       !cfg.AllowUnscopedBrowse,
		"supportsVaultSelection":    true,
		"supportsDirectoryBrowsing": true,
		// Honest, not aspirational: the watcher can be a no-op fallback
		// (inotify-restricted hosts, ZENNOTES_DISABLE_WATCHER, #179), and a
		// client that believes a dead feed never refreshes on its own.
		"supportsWatch": s.currentWatcher().Active(),
		// The full asset mutation family incl. the deleted-assets store
		// (delete/duplicate/restore/purge). Desktop remote workspaces gate
		// on this to give older servers a "server needs an update" message
		// instead of a bare 404.
		"supportsAssetOps": true,
		// Workflow files and run journals live in the mounted vault, and the
		// prepared-run endpoint applies them under the same vault lock as note
		// writes. Its presence lets bundled web clients enable authoring and Run.
		"supportsWorkflows": true,
		// Custom-template CRUD under .zennotes/templates/ (the /templates
		// routes), the same files the desktop keeps for a local vault. Absent
		// before 2.46: the web client and a desktop on a remote vault hide New
		// template and Edit there and say the server needs an update.
		"supportsCustomTemplates": true,
		// vault.json's `sharesLocation` (where a share from the macOS Share
		// menu is filed) survives the /vault/settings round-trip. Absent
		// before 2.79, whose settings save drops it: a desktop on such a
		// server hides Default shares location rather than offer a choice
		// the server forgets, and files its shares in Quick Notes.
		"supportsSharesLocation": true,
		// vault.json's `templates.folder` (#1024) survives the
		// /vault/settings round-trip, and the task scan and text search leave
		// that folder out. Absent before 2.80, whose settings save drops it:
		// the clients hide the Template folder row rather than offer a choice
		// the server forgets.
		"supportsTemplateFolder": true,
		// vault.json's `oneLine.folder`, the one line a day journal's folder
		// and so its name, survives the /vault/settings round-trip and follows
		// a folder rename. Absent on a server that drops it, where the clients
		// keep the journal under its first name.
		"supportsOneLineFolder": true,
		// POST /folders/move takes a whole folder between the notes area and
		// the Archive (ZenNotes#1188). Absent on older servers, where the
		// clients leave Move to Archive out of a folder's menu.
		"supportsFolderMove": true,
		// Listings mark a note or asset that is a link (`symlink`). Absent on a
		// server that lists them unmarked, where a client showing only part of
		// a vault cannot tell a linked file from a real one, and so cannot
		// trust a listed path to stay inside what it shows.
		"supportsSymlinkMarks": true,
		// POST /notes/rename takes a `scope`: the path the note must end at and the
		// only notes whose links may follow (ZenNotes/znserver#123). Absent on older
		// servers, which ignore the field and write into every note, so a client that
		// shows only part of a vault must not rename there.
		"supportsScopedNoteRename": true,
		// A note read and a note write return the note's `sha256`, and a
		// write that sends it back as `baseSha256` is refused with 409 when
		// the note changed since (#1108). Absent on older servers, which
		// ignore the field and write unconditionally, so a client that sends
		// it there gets exactly what it got before.
		"supportsConditionalNoteWrites": true,
		// The offline copy's sync protocol (#1108): /api/sync/manifest,
		// /api/sync/changes and /api/sync/mutations, the subset of ZenNotes
		// Cloud's sync API its engine needs to keep a mirror of this vault,
		// and from 2 /api/sync/revision. A number, the protocol's version
		// (see syncProtocolVersion), so a later change can raise it; absent
		// on servers without it.
		"supportsSync": syncProtocolVersion,
		// Says out loud that a missing file answers 404 rather than 500.
		// Databases are composed from file reads where "absent" and "failed"
		// mean opposite things (see remote-absence.ts), and a server that
		// cannot say which is which forced clients to probe for the answer.
		// Absent from every server before 2.20.2, which is exactly what makes
		// it usable as a signal.
		"reportsMissingAsNotFound": true,
	})
}

func (s *Server) platform(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"platform": platformName()})
}

func (s *Server) vaultInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.currentVault().Info())
}

func (s *Server) vaultSettings(w http.ResponseWriter, _ *http.Request) {
	settings, err := s.currentVault().GetSettings()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}

func (s *Server) setVaultSettings(w http.ResponseWriter, r *http.Request) {
	var body json.RawMessage
	var req vault.VaultSettings
	var sent struct {
		OneLine json.RawMessage `json:"oneLine"`
	}
	err := readJSON(r, &body)
	if err == nil {
		err = json.Unmarshal(body, &req)
	}
	if err != nil {
		writeBodyError(w, err)
		return
	}
	_ = json.Unmarshal(body, &sent)
	save := s.currentVault().SetSettings
	if sent.OneLine == nil {
		save = s.currentVault().SetSettingsKeepingOneLine
	}
	settings, err := save(req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}

func (s *Server) selectVault(w http.ResponseWriter, r *http.Request) {
	if osPath := strings.TrimSpace(os.Getenv("ZENNOTES_VAULT_PATH")); osPath != "" {
		http.Error(w, "vault path is managed by ZENNOTES_VAULT_PATH", http.StatusConflict)
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	if strings.TrimSpace(req.Path) == "" {
		http.Error(w, "vault path is required", http.StatusBadRequest)
		return
	}
	allowedPath, err := s.ensureBrowsePathAllowed(req.Path)
	if err != nil {
		writeCodedError(w, err)
		return
	}
	nextVault, err := s.switchVaultRoot(allowedPath)
	if err != nil {
		writeCodedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, nextVault.Info())
}

type directoryBrowseEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type directoryBrowseShortcut struct {
	Label string `json:"label"`
	Path  string `json:"path"`
}

type directoryBrowseResult struct {
	CurrentPath string                    `json:"currentPath"`
	ParentPath  *string                   `json:"parentPath"`
	Entries     []directoryBrowseEntry    `json:"entries"`
	Shortcuts   []directoryBrowseShortcut `json:"shortcuts"`
}

func appendBrowseShortcut(shortcuts []directoryBrowseShortcut, label string, path string) []directoryBrowseShortcut {
	cleaned := strings.TrimSpace(path)
	if cleaned == "" {
		return shortcuts
	}
	for _, shortcut := range shortcuts {
		if shortcut.Path == cleaned {
			return shortcuts
		}
	}
	if info, err := os.Stat(cleaned); err != nil || !info.IsDir() {
		return shortcuts
	}
	return append(shortcuts, directoryBrowseShortcut{Label: label, Path: cleaned})
}

func browseRootLabel(path string, index int) string {
	cleaned := filepath.Clean(path)
	root := filesystemRootForPath(cleaned)
	if cleaned == root {
		return "Mounted Root"
	}
	base := filepath.Base(cleaned)
	if base == "." || base == string(filepath.Separator) || strings.TrimSpace(base) == "" {
		return "Mounted Root"
	}
	if index == 0 {
		return base
	}
	return base
}

func defaultBrowsePath() string {
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return home
	}
	if runtime.GOOS == "windows" {
		return `C:\`
	}
	return string(filepath.Separator)
}

func filesystemRootForPath(p string) string {
	if volume := filepath.VolumeName(p); volume != "" {
		return volume + string(filepath.Separator)
	}
	return string(filepath.Separator)
}

func (s *Server) browseDirectories(w http.ResponseWriter, r *http.Request) {
	requested := strings.TrimSpace(r.URL.Query().Get("path"))
	target := requested
	if target == "" {
		target = s.defaultBrowsePath()
	}
	target, err := s.ensureBrowsePathAllowed(target)
	if err != nil {
		writeCodedError(w, err)
		return
	}

	dirEntries, err := os.ReadDir(target)
	if err != nil {
		writeCodedError(w, err)
		return
	}

	entries := make([]directoryBrowseEntry, 0, len(dirEntries))
	for _, entry := range dirEntries {
		childPath := filepath.Join(target, entry.Name())
		childInfo, err := os.Stat(childPath)
		if err != nil || !childInfo.IsDir() {
			continue
		}
		if _, err := s.ensureBrowsePathAllowed(childPath); err != nil {
			continue
		}
		entries = append(entries, directoryBrowseEntry{
			Name: entry.Name(),
			Path: childPath,
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		left := strings.ToLower(entries[i].Name)
		right := strings.ToLower(entries[j].Name)
		if left == right {
			return entries[i].Name < entries[j].Name
		}
		return left < right
	})

	parentPath := filepath.Dir(target)
	var parent *string
	if parentPath != "" && parentPath != target {
		if allowedParent, err := s.ensureBrowsePathAllowed(parentPath); err == nil {
			parent = &allowedParent
		}
	}

	writeJSON(w, http.StatusOK, directoryBrowseResult{
		CurrentPath: target,
		ParentPath:  parent,
		Entries:     entries,
		Shortcuts:   s.browseShortcuts(),
	})
}

// --- Listing ---

func (s *Server) listNotes(w http.ResponseWriter, _ *http.Request) {
	notes, err := s.currentVault().ListNotes()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, notes)
}

func (s *Server) listFolders(w http.ResponseWriter, _ *http.Request) {
	folders, err := s.currentVault().ListFolders()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, folders)
}

func (s *Server) listAssets(w http.ResponseWriter, _ *http.Request) {
	assets, err := s.currentVault().ListAssets()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, assets)
}

func (s *Server) assetsExists(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{"exists": s.currentVault().HasAssetsDir()})
}

// --- Notes ---

func (s *Server) readNote(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	if _, isMCP := r.Context().Value(mcpResponseLimitKey{}).(int64); isMCP {
		size, err := s.currentVault().NoteSize(rel)
		if err != nil {
			writeError(w, err)
			return
		}
		if tooLargeForMCP(w, r, size) {
			return
		}
	}
	note, err := s.currentVault().ReadNote(rel)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, note)
}

func (s *Server) readComments(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	comments, err := s.currentVault().ReadNoteComments(rel)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, comments)
}

func (s *Server) writeComments(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path     string              `json:"path"`
		Comments []vault.NoteComment `json:"comments"`
	}
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	comments, err := s.currentVault().WriteNoteComments(req.Path, req.Comments)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, comments)
}

func (s *Server) writeNote(w http.ResponseWriter, r *http.Request) {
	cfg := s.currentConfig()
	r.Body = http.MaxBytesReader(w, r.Body, cfg.MaxNoteBytes+jsonEnvelopeBytes)
	var req struct {
		Path string `json:"path"`
		Body string `json:"body"`
		// The sha256 a read or a write of this note returned. Optional:
		// without it the write is unconditional, as for every older client.
		BaseSha256 string `json:"baseSha256"`
	}
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	base := strings.TrimSpace(req.BaseSha256)
	// A base that is not a SHA-256 is a client bug. Refuse it rather than
	// compare it (it could never match) or drop it (that would turn a write
	// the client meant to be conditional into one that is not).
	if base != "" && !vault.IsSha256Hex(base) {
		http.Error(w, "baseSha256 must be a hex SHA-256", http.StatusBadRequest)
		return
	}
	meta, err := s.currentVault().WriteNoteIfUnchanged(req.Path, req.Body, base)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) createNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Folder  vault.NoteFolder `json:"folder"`
		Title   string           `json:"title"`
		Subpath string           `json:"subpath"`
	}
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	meta, err := s.currentVault().CreateNote(req.Folder, req.Title, req.Subpath)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) createExcalidraw(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Folder  vault.NoteFolder `json:"folder"`
		Title   string           `json:"title"`
		Subpath string           `json:"subpath"`
	}
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	meta, err := s.currentVault().CreateExcalidraw(req.Folder, req.Title, req.Subpath)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) renameNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path  string `json:"path"`
		Title string `json:"title"`
		// Scope is sent for a client that sees only part of the vault. Left out, links
		// follow in every note and a taken name gets a number, as the apps expect.
		Scope *struct {
			Path           string   `json:"path"`
			RewriteLinksIn []string `json:"rewriteLinksIn"`
		} `json:"scope"`
	}
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	var scope *vault.RenameScope
	if req.Scope != nil {
		scope = &vault.RenameScope{Path: req.Scope.Path, RewriteLinksIn: req.Scope.RewriteLinksIn}
	}
	meta, err := s.currentVault().RenameNoteWithin(req.Path, req.Title, scope)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) deleteNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	if err := s.currentVault().DeleteNote(req.Path); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) trashNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	meta, err := s.currentVault().MoveToTrash(req.Path)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) restoreNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	meta, err := s.currentVault().RestoreFromTrash(req.Path)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) emptyTrash(w http.ResponseWriter, _ *http.Request) {
	if err := s.currentVault().EmptyTrash(); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) archiveNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	meta, err := s.currentVault().ArchiveNote(req.Path)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) unarchiveNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	meta, err := s.currentVault().UnarchiveNote(req.Path)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) duplicateNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	meta, err := s.currentVault().DuplicateNote(req.Path)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) moveNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path          string           `json:"path"`
		TargetFolder  vault.NoteFolder `json:"targetFolder"`
		TargetSubpath string           `json:"targetSubpath"`
	}
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	meta, err := s.currentVault().MoveNote(req.Path, req.TargetFolder, req.TargetSubpath)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

// --- Folders ---

func (s *Server) createFolder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Folder  vault.NoteFolder `json:"folder"`
		Subpath string           `json:"subpath"`
	}
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	if err := s.currentVault().CreateFolder(req.Folder, req.Subpath); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) renameFolder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Folder     vault.NoteFolder `json:"folder"`
		OldSubpath string           `json:"oldSubpath"`
		NewSubpath string           `json:"newSubpath"`
	}
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	out, err := s.currentVault().RenameFolder(req.Folder, req.OldSubpath, req.NewSubpath)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"subpath": out})
}

func (s *Server) moveFolder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Folder       vault.NoteFolder `json:"folder"`
		Subpath      string           `json:"subpath"`
		TargetFolder vault.NoteFolder `json:"targetFolder"`
	}
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	steps, err := s.currentVault().MoveFolder(req.Folder, req.Subpath, req.TargetFolder)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"steps": steps})
}

func (s *Server) deleteFolder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Folder  vault.NoteFolder `json:"folder"`
		Subpath string           `json:"subpath"`
	}
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	if err := s.currentVault().DeleteFolder(req.Folder, req.Subpath); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) duplicateFolder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Folder  vault.NoteFolder `json:"folder"`
		Subpath string           `json:"subpath"`
	}
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	out, err := s.currentVault().DuplicateFolder(req.Folder, req.Subpath)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"subpath": out})
}

// --- Tasks + Search ---

func (s *Server) allTasks(w http.ResponseWriter, r *http.Request) {
	tasks, err := s.currentVault().ScanTasksWith(vault.ParseTasksOptions{
		IncludeExcluded: taskQueryIncludesExcluded(r),
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tasks)
}

func (s *Server) tasksFor(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	tasks, err := s.currentVault().ScanTasksForPathWith(rel, vault.ParseTasksOptions{
		IncludeExcluded: taskQueryIncludesExcluded(r),
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tasks)
}

// taskQueryIncludesExcluded reads the ?includeExcluded= escape hatch (#458):
// scan past the vault's excluded-folders list and the note-level `tasks:`
// opt-out. Accepts the same truthy spellings the config loader does.
func taskQueryIncludesExcluded(r *http.Request) bool {
	switch strings.ToLower(r.URL.Query().Get("includeExcluded")) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func (s *Server) searchCapabilities(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.currentVault().SearchCapabilities())
}

func (s *Server) searchText(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	// A scoped MCP client filters what it gets, so it must see past the usual cap for a
	// visible match not to be crowded out by hidden ones.
	limit := vault.DefaultTextSearchLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 || parsed > vault.MaxTextSearchLimit {
			http.Error(w, "limit must be between 1 and "+strconv.Itoa(vault.MaxTextSearchLimit), http.StatusBadRequest)
			return
		}
		limit = parsed
	}
	matches, err := s.currentVault().SearchTextUpTo(q, limit)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, matches)
}

// --- Demo tour ---

func (s *Server) demoGenerate(w http.ResponseWriter, _ *http.Request) {
	res, err := s.currentVault().GenerateDemoTour()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) demoRemove(w http.ResponseWriter, _ *http.Request) {
	res, err := s.currentVault().RemoveDemoTour()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- Assets ---

func (s *Server) rawAsset(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	abs, err := s.currentVault().AssetAbsPath(rel)
	if err != nil {
		writeError(w, err)
		return
	}
	ext := strings.ToLower(filepath.Ext(abs))
	contentType := mime.TypeByExtension(ext)
	if inertAssetExt[ext] {
		contentType = "text/plain; charset=utf-8"
	}
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	// A vault's files are not this site's code, and whoever wrote one may have had less
	// access than the person now viewing it. As a page or a document, a file runs no
	// script and gets no access to this origin. An image still draws, SVG included, and
	// PDFs are exempt because the browser's viewer does not work in a sandbox (#121).
	if ext != ".pdf" {
		w.Header().Set("Content-Security-Policy", s.contentSecurityPolicyFor(r)+"; sandbox")
	}
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeFile(w, r, abs)
}

// inertAssetExt are files a page could load as code with a `<script>` tag or the like,
// where a sandbox on the file itself does nothing. With nosniff, a browser will not run
// them as plain text.
var inertAssetExt = map[string]bool{".js": true, ".mjs": true, ".cjs": true, ".wasm": true}

func (s *Server) uploadAsset(w http.ResponseWriter, r *http.Request) {
	cfg := s.currentConfig()
	r.Body = http.MaxBytesReader(w, r.Body, cfg.MaxAssetBytes+multipartOverheadBytes)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// net/http cleans up only the form on the request it started with, and the router
	// hands this handler a copy.
	defer func() { _ = r.MultipartForm.RemoveAll() }()
	notePath := r.FormValue("notePath")
	file, header, err := r.FormFile("file")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	defer file.Close()
	asset, err := s.currentVault().ImportAsset(notePath, header.Filename, file)
	if err != nil {
		if errors.Is(err, vault.ErrAssetTooLarge) {
			http.Error(w, "asset too large", http.StatusRequestEntityTooLarge)
			return
		}
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, asset)
}

func (s *Server) renameAsset(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
		Name string `json:"name"`
	}
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	meta, err := s.currentVault().RenameAsset(req.Path, req.Name)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) moveAsset(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path      string `json:"path"`
		TargetDir string `json:"targetDir"`
	}
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	meta, err := s.currentVault().MoveAsset(req.Path, req.TargetDir)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) duplicateAsset(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	meta, err := s.currentVault().DuplicateAsset(req.Path)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) deleteAsset(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	deleted, err := s.currentVault().DeleteAsset(req.Path)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, deleted)
}

func (s *Server) listDeletedAssets(w http.ResponseWriter, _ *http.Request) {
	deleted, err := s.currentVault().ListDeletedAssets()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, deleted)
}

func (s *Server) restoreDeletedAsset(w http.ResponseWriter, r *http.Request) {
	var req vault.DeletedAsset
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	meta, err := s.currentVault().RestoreDeletedAsset(req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) purgeDeletedAsset(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UndoToken string `json:"undoToken"`
	}
	if err := readJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	if err := s.currentVault().PurgeDeletedAsset(req.UndoToken); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) emptyDeletedAssets(w http.ResponseWriter, _ *http.Request) {
	if err := s.currentVault().EmptyDeletedAssets(); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- WebSocket watcher ---

// watchPingInterval is how often watchWS pings a subscriber to detect a dead
// peer. A var, not a const, so the regression test can shrink it and prove
// events survive ping cycles without waiting out real 25-second ticks.
var watchPingInterval = 25 * time.Second

func (s *Server) watchWS(w http.ResponseWriter, r *http.Request) {
	// crossSiteGuard refuses an untrusted handshake before routing. The same
	// decision runs again here so the feed stays closed to other pages even if
	// it is ever mounted where the guard does not reach.
	if s.crossSiteVerdict(r) == siteRefused {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		// The library's own check admits only an Origin that matches Host, which
		// would refuse ZENNOTES_ALLOWED_ORIGINS and dev mode. crossSiteVerdict
		// above is the origin check.
		InsecureSkipVerify: true,
	})
	if err != nil {
		log.Printf("ws accept failed: %v", err)
		return
	}
	defer ws.Close(websocket.StatusNormalClosure, "")
	// This connection is write-only, but the library only processes incoming
	// control frames during a read. Without CloseRead the client's pong is
	// never seen, so the first keepalive Ping below blocked forever and the
	// subscriber went silent 25 seconds after connecting — the "changes don't
	// appear until I refresh" report in the flesh. CloseRead spawns the reader
	// that keeps pings honest and cancels the context when the peer goes away.
	ctx := ws.CloseRead(r.Context())

	events, unsubscribe := s.currentWatcher().Subscribe()
	defer unsubscribe()

	pingTicker := time.NewTicker(watchPingInterval)
	defer pingTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			payload, _ := json.Marshal(ev)
			if err := ws.Write(ctx, websocket.MessageText, payload); err != nil {
				return
			}
		case <-pingTicker.C:
			if err := ws.Ping(ctx); err != nil {
				return
			}
		}
	}
}

// --- Static / PWA fallback ---

func (s *Server) serveStatic(w http.ResponseWriter, r *http.Request) {
	// chi's Mount routes by a stripped path but leaves r.URL.Path intact,
	// so under a base-path deploy this still carries the prefix (e.g.
	// "/zennotes/assets/app.css"). Trim it before resolving against the
	// embedded bundle, otherwise every asset misses and falls back to
	// index.html with a text/html MIME type (issue #58).
	urlPath := r.URL.Path
	if basePath := s.currentConfig().BasePath; basePath != "" {
		urlPath = strings.TrimPrefix(urlPath, basePath)
	}
	urlPath = strings.TrimPrefix(urlPath, "/")
	if urlPath == "" {
		urlPath = "index.html"
	}
	f, err := s.Static.Open(urlPath)
	if err != nil {
		// A /.well-known/ path is a question for this server, never an app route, so
		// a miss is a real 404. Answering one with the app's page says "yes" in HTML:
		// MCP clients probe the OAuth metadata URLs there, and a 200 they cannot parse
		// keeps some of them retrying forever instead of using a plain token (#56).
		if urlPath == ".well-known" || strings.HasPrefix(urlPath, ".well-known/") {
			http.NotFound(w, r)
			return
		}
		// SPA fallback: serve index.html for unknown paths.
		s.serveIndexHTML(w)
		return
	}
	defer f.Close()
	if urlPath == "index.html" {
		s.serveIndexHTML(w)
		return
	}
	ext := strings.ToLower(filepath.Ext(urlPath))
	if t := mime.TypeByExtension(ext); t != "" {
		w.Header().Set("Content-Type", t)
	}
	_, _ = copyReadSeeker(w, f)
}

// serveIndexHTML reads the SPA shell from the embedded bundle and
// returns it with a small runtime patch so the JS bundle knows which
// base path to use for API + WebSocket calls.
func (s *Server) serveIndexHTML(w http.ResponseWriter) {
	f, err := s.Static.Open("index.html")
	if err != nil {
		http.NotFound(w, nil)
		return
	}
	defer f.Close()

	body, err := readAll(f)
	if err != nil {
		http.NotFound(w, nil)
		return
	}

	basePath := s.currentConfig().BasePath
	if basePath != "" {
		body = injectBasePathHint(body, basePath)
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(body)
}

func readAll(f fs.File) ([]byte, error) {
	buf := make([]byte, 0, 4*1024)
	tmp := make([]byte, 4*1024)
	for {
		n, err := f.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
		}
		if err != nil {
			if err.Error() == "EOF" {
				return buf, nil
			}
			return nil, err
		}
	}
}

// injectBasePathHint splices a `<meta name="zn-base-path" ...>` tag into
// the SPA shell so the bundled JS can route API calls through the
// configured prefix. A meta tag (instead of an inline script) keeps us
// inside the strict CSP — script-src is locked to 'self'.
func injectBasePathHint(body []byte, basePath string) []byte {
	snippet := []byte(`<meta name="zn-base-path" content="` + htmlAttrEscape(basePath) + `">`)
	if idx := indexOfFold(body, []byte("</head>")); idx >= 0 {
		out := make([]byte, 0, len(body)+len(snippet))
		out = append(out, body[:idx]...)
		out = append(out, snippet...)
		out = append(out, body[idx:]...)
		return out
	}
	return append(snippet, body...)
}

// htmlAttrEscape escapes the characters that would let a base-path
// value break out of a double-quoted HTML attribute.
func htmlAttrEscape(value string) string {
	replacer := strings.NewReplacer(
		"&", "&amp;",
		"\"", "&quot;",
		"<", "&lt;",
		">", "&gt;",
	)
	return replacer.Replace(value)
}

func indexOfFold(haystack, needle []byte) int {
	n := len(needle)
	if n == 0 || n > len(haystack) {
		return -1
	}
	for i := 0; i+n <= len(haystack); i++ {
		match := true
		for j := 0; j < n; j++ {
			a := haystack[i+j]
			b := needle[j]
			if a >= 'A' && a <= 'Z' {
				a += 'a' - 'A'
			}
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if a != b {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func copyReadSeeker(w http.ResponseWriter, f fs.File) (int64, error) {
	if rs, ok := f.(interface {
		Read(p []byte) (int, error)
	}); ok {
		buf := make([]byte, 32*1024)
		var total int64
		for {
			n, err := rs.Read(buf)
			if n > 0 {
				if _, werr := w.Write(buf[:n]); werr != nil {
					return total, werr
				}
				total += int64(n)
			}
			if err != nil {
				if err.Error() == "EOF" {
					return total, nil
				}
				return total, err
			}
		}
	}
	return 0, nil
}
