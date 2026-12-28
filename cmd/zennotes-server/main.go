package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/ZenNotes/znserver"
	"github.com/ZenNotes/znserver/internal/config"
	"github.com/ZenNotes/znserver/internal/httpserver"
	"github.com/ZenNotes/znserver/internal/vault"
	"github.com/ZenNotes/znserver/internal/watcher"
	"github.com/ZenNotes/znserver/web"
)

func main() {
	if len(os.Args) >= 2 {
		if os.Args[1] == "healthcheck" {
			os.Exit(runHealthcheck())
		}
		if text := infoText(os.Args[1]); text != "" {
			fmt.Print(text)
			return
		}
	}

	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	// First, so a bug report carries the version even when startup fails below.
	log.Printf("ZenNotes Server: v%s", znserver.Version())
	applyMemoryLimit()

	cfg := config.Load()
	if strings.TrimSpace(cfg.AuthToken) == "" && !cfg.AllowInsecureNoAuth && !bindIsLoopback(cfg.Bind) {
		log.Fatal("refusing to start without an auth token on a non-loopback bind; set ZENNOTES_AUTH_TOKEN, point ZENNOTES_AUTH_TOKEN_FILE at a readable token file, or set ZENNOTES_ALLOW_INSECURE_NOAUTH=1 to override")
	}
	mcpCfg, err := config.LoadMCP()
	if err != nil {
		log.Fatalf("refusing to start: %v", err)
	}
	logStartupBanner(cfg)
	logMCPBanner(cfg, mcpCfg)

	v, err := vault.New(cfg.VaultPath, httpserver.VaultOptions(cfg))
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			logVaultPermissionHelp(cfg.VaultPath, err)
			os.Exit(1)
		}
		log.Fatalf("vault init: %v", err)
	}

	if config.LegacyVaultConfigExists(v.Root()) {
		log.Printf("warning: ignoring legacy vault config at %s; server secrets now stay in host config only", config.LegacyVaultConfigPath(v.Root()))
	}

	// Never fatal: where inotify is restricted (e.g. unprivileged LXC) the
	// watcher falls back to a no-op so the server still serves the vault. (#179)
	w := watcher.StartOrDisabled(v.Root(), cfg.DisableWatcher)
	defer w.Close()

	// Seed from the vault's normalized settings; the watcher re-normalizes for
	// itself whenever vault.json changes, so both agree on the folder layout.
	if settings, err := v.GetSettings(); err == nil {
		w.SetFolderPaths(settings.SystemFolderPaths)
	}

	dist, err := web.Dist()
	if err != nil {
		log.Printf("warning: embedded web bundle not available: %v", err)
		dist = nil
	}

	srv := httpserver.New(v, w, dist, cfg)
	if err := srv.EnableMCP(mcpCfg); err != nil {
		log.Fatalf("refusing to start: %v", err)
	}
	httpSrv := newHTTPServer(cfg.Bind, srv.Router())

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	// Offline copies (#1108): record edits made outside the server.
	srv.StartSyncMaintenance(ctx)
	defer srv.StopSyncMaintenance()

	go func() {
		log.Printf("listening on http://%s", cfg.Bind)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http serve: %v", err)
		}
	}()

	if !bindIsLoopback(cfg.Bind) && !cfg.BehindTLS {
		go warnInsecureExposureLoop(ctx)
	}

	<-ctx.Done()
	log.Printf("shutting down…")

	shutdownCtx, stopShutdown := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopShutdown()
	_ = httpSrv.Shutdown(shutdownCtx)
}

func newHTTPServer(bind string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:         bind,
		Handler:      handler,
		ReadTimeout:  0, // Websocket-friendly.
		WriteTimeout: 0,
		// Headers come first on every request, websockets included.
		ReadHeaderTimeout: 30 * time.Second,
	}
}

// logVaultPermissionHelp turns the cryptic "mkdir … permission denied" into
// actionable guidance: the container runs as a non-root UID, so a bind-mounted
// host vault has to be writable by that UID (#227).
func logVaultPermissionHelp(vaultPath string, err error) {
	log.Printf("vault init: %v", err)
	log.Printf("→ ZenNotes runs as UID %d:%d and cannot write to the vault directory %q.", os.Getuid(), os.Getgid(), vaultPath)
	log.Printf("→ The mounted host directory must be writable by that UID. Either:")
	log.Printf("→   • run the container as a user that owns it:  docker run --user \"$(id -u):$(id -g)\" …")
	log.Printf("→   • or make the host directory owned by / writable for UID %d (e.g. chown).", os.Getuid())
	log.Printf("→ See https://github.com/ZenNotes/zennotes/blob/main/docs/how-to/self-host-with-docker.md#permissions")
}

func logStartupBanner(cfg config.Config) {
	log.Printf("vault:        %s", cfg.VaultPath)
	log.Printf("bind:         %s", cfg.Bind)
	authMode := "ZENNOTES_AUTH_TOKEN required"
	if strings.TrimSpace(cfg.AuthToken) == "" {
		authMode = "OPEN (no auth token set — anyone reachable can read/write)"
	}
	log.Printf("auth:         %s", authMode)
	tlsMode := "behind TLS proxy (cookies marked Secure, HSTS sent)"
	if !cfg.BehindTLS {
		tlsMode = "plain HTTP (set ZENNOTES_BEHIND_TLS=1 once a TLS proxy is in front)"
	}
	log.Printf("tls:          %s", tlsMode)
	log.Printf("cors:         %s", corsMode(cfg))
	if mode := hostsMode(cfg); mode != "" {
		log.Printf("hosts:        %s", mode)
	}
	if !bindIsLoopback(cfg.Bind) && !cfg.BehindTLS {
		log.Printf("WARNING: bound to a non-loopback address without ZENNOTES_BEHIND_TLS=1.")
		log.Printf("WARNING: put a TLS-terminating reverse proxy in front before exposing publicly.")
	}
}

// logMCPBanner says whether /mcp exists, and for whom. It names credentials, which
// are labels the operator chose, and nothing else about them.
func logMCPBanner(cfg config.Config, m config.MCPConfig) {
	if !m.Enabled {
		log.Printf("mcp:          off (set ZENNOTES_MCP_ENABLED=1 to serve %s/mcp)", cfg.BasePath)
		return
	}
	names := make([]string, 0, len(m.Credentials))
	for _, c := range m.Credentials {
		names = append(names, c.Name)
	}
	log.Printf("mcp:          on at %s/mcp, credentials: %s", cfg.BasePath, strings.Join(names, ", "))
}

// corsMode describes the effective cross-origin policy at a glance, so an
// operator can see what is allowed at startup instead of inferring it from
// rejection lines after a client fails. (#482)
//
// It names exactly the rules originDecisionFor applies. The bind is not one of
// them: listening on loopback admits no extra origin.
func corsMode(cfg config.Config) string {
	dev := ""
	if cfg.DevMode {
		dev = " plus any loopback origin with credentials (ZENNOTES_DEV)"
	}
	for _, origin := range cfg.AllowedOrigins {
		if strings.TrimSpace(origin) == httpserver.AllowAllOrigins {
			return "any origin (ZENNOTES_ALLOWED_ORIGINS=*; credentials withheld cross-origin)" + dev
		}
	}
	if len(cfg.AllowedOrigins) == 0 {
		if cfg.DevMode {
			return "same-origin" + dev
		}
		return "same-origin only (set ZENNOTES_ALLOWED_ORIGINS for browser or WebView clients)"
	}
	return fmt.Sprintf("same-origin plus %s", strings.Join(cfg.AllowedOrigins, ", ")) + dev
}

// hostsMode names the Host names the server answers to, when it limits them:
// only on a loopback bind with no auth token (see hostGuardActive).
func hostsMode(cfg config.Config) string {
	if strings.TrimSpace(cfg.AuthToken) != "" || !bindIsLoopback(cfg.Bind) {
		return ""
	}
	mode := "localhost and IP addresses"
	if len(cfg.AllowedHosts) > 0 {
		return mode + " plus " + strings.Join(cfg.AllowedHosts, ", ")
	}
	return mode + " only (no auth token; set ZENNOTES_ALLOWED_HOSTS to add a name)"
}

func warnInsecureExposureLoop(ctx context.Context) {
	t := time.NewTicker(15 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			log.Printf("WARNING: still serving plain HTTP on a non-loopback bind; configure a TLS proxy and set ZENNOTES_BEHIND_TLS=1")
		}
	}
}

func bindIsLoopback(bind string) bool {
	host, _, err := net.SplitHostPort(bind)
	if err != nil {
		host = bind
	}
	host = strings.Trim(host, "[]")
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
