// Package api exposes the orchestrator over HTTP: desktop provisioning plus
// the noVNC assets and the WebSocket-to-VNC bridge.
package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"warmbox/internal/catalog"
	"warmbox/internal/desktop"
	"warmbox/internal/egress"
	"warmbox/internal/imagecfg"
	"warmbox/internal/release"
	"warmbox/internal/update"
	"warmbox/internal/vnc"
	"warmbox/internal/volume"
	"warmbox/web"
)

// Server wires the manager, warm pool, volume store and VNC bridge into an
// http.Handler.
type Server struct {
	mgr     *desktop.Manager
	pool    *desktop.Pool
	cfg     *desktop.Config
	volumes *volume.Store
	catalog *catalog.DB
	log     io.Writer
	started time.Time
	info    StatusInfo
	web     http.Handler

	// updater is the background "is there a newer release?" check surfaced by
	// GET /api/status; nil when the daemon did not wire one (tests).
	updater *update.Manager

	// pulls tracks guest-image downloads: the one in flight, and how the last
	// one for each image ended.
	pulls *pullRegistry

	polMu    sync.Mutex
	policies map[string]egress.Policy // per-desktop egress policy

	// noVNCHandler is the noVNC FileServer, built once at construction
	// (the assets are version-pinned) instead of per request. Built lazily
	// for Servers assembled as struct literals (some tests do).
	novncMu      sync.Mutex
	noVNCHandler http.Handler
	agentProxyMu sync.Mutex
	agentProxies map[string]*httputil.ReverseProxy // built once per agent path template
	probeMu      sync.Mutex
	voxlCache    map[string]voxlProbeEntry
	agentReady   map[string]agentReadyEntry
}

// New builds a Server. volumes and cat may be nil when those are disabled.
func New(mgr *desktop.Manager, p *desktop.Pool, cfg *desktop.Config, volumes *volume.Store, cat *catalog.DB, log io.Writer) *Server {
	if log == nil {
		log = io.Discard
	}
	s := &Server{
		mgr: mgr, pool: p, cfg: cfg, volumes: volumes, catalog: cat, log: log,
		started: time.Now(), web: web.Handler(), policies: map[string]egress.Policy{},
		pulls:        newPullRegistry(),
		agentProxies: map[string]*httputil.ReverseProxy{},
		voxlCache:    map[string]voxlProbeEntry{},
		agentReady:   map[string]agentReadyEntry{},
	}
	// Build the noVNC file server once here, not per request (see novnc).
	s.noVNCHandler = buildNoVNCHandler(noVNCDirOf(cfg))
	return s
}

// noVNCDirOf is the noVNC asset directory for a (possibly nil) config.
func noVNCDirOf(cfg *desktop.Config) string {
	if cfg == nil {
		return ""
	}
	return cfg.NoVNCDir
}

// effectivePolicy merges a request's allow/deny with the daemon defaults. A
// request with neither inherits the daemon policy.
func (s *Server) effectivePolicy(allow, deny []string) egress.Policy {
	if len(allow) == 0 && len(deny) == 0 {
		return egress.Policy{Allow: s.cfg.Allow, Deny: s.cfg.Deny}
	}
	return egress.Policy{Allow: allow, Deny: deny}
}

func (s *Server) setPolicy(id string, p egress.Policy) {
	s.polMu.Lock()
	if s.policies == nil {
		s.policies = map[string]egress.Policy{}
	}
	s.policies[id] = p
	s.polMu.Unlock()
}

func (s *Server) policyFor(id string) egress.Policy {
	s.polMu.Lock()
	defer s.polMu.Unlock()
	return s.policies[id]
}

// deletePolicy drops a desktop's egress policy. A destroyed desktop keeps
// nothing, and a leaked entry would otherwise sit in the map forever (and
// wrongly apply if an id were ever reused).
func (s *Server) deletePolicy(id string) {
	s.polMu.Lock()
	delete(s.policies, id)
	s.polMu.Unlock()
}

// deleteVMState drops everything keyed by a desktop id: its egress policy
// and its probe caches (voxl reachability, agent readiness). Called on
// every destroy path in this file.
func (s *Server) deleteVMState(id string) {
	s.deletePolicy(id)
	s.probeMu.Lock()
	delete(s.voxlCache, id)
	delete(s.agentReady, id)
	s.probeMu.Unlock()
}

// pruneStaleVMState drops per-desktop state for ids the manager no longer
// knows. The expiry reaper lives in lifecycle.go (expireDesktops), which
// this file cannot reach, so list() — polled constantly by the dashboard —
// calls this to collect whatever expiry (or any missed destroy) left
// behind. Integrator note: expireDesktops can simply call deleteVMState(id)
// where it destroys/clears a deadline, and then this is only a backstop.
// A still-booting VM is already in the manager's map before its policy is
// set, so pruning can never drop a live desktop's entry.
func (s *Server) pruneStaleVMState() {
	if s.mgr == nil {
		return
	}
	live := make(map[string]bool)
	for _, info := range s.mgr.List() {
		live[info.ID] = true
	}
	s.polMu.Lock()
	for id := range s.policies {
		if !live[id] {
			delete(s.policies, id)
		}
	}
	s.polMu.Unlock()
	s.probeMu.Lock()
	for id := range s.voxlCache {
		if !live[id] {
			delete(s.voxlCache, id)
		}
	}
	for id := range s.agentReady {
		if !live[id] {
			delete(s.agentReady, id)
		}
	}
	s.probeMu.Unlock()
}

// egressPolicyNonEmpty reports whether a policy restricts anything. A raw
// ISO guest runs no agent and no warmbox proxy plumbing the daemon can
// enforce such a policy through, so a non-empty effective policy on a raw
// image is refused at create time rather than silently unenforced.
func egressPolicyNonEmpty(p egress.Policy) bool {
	return len(p.Allow) > 0 || len(p.Deny) > 0
}

// imageKindOf asks the manager for an image's boot kind ("iso" for a raw
// ISO image). It is the single seam for the desktop package's exported
// ImageKind helper; a nil manager (struct-literal Servers in tests) simply
// knows no kinds.
func (s *Server) imageKindOf(name string) (string, bool) {
	if s == nil || s.mgr == nil || name == "" {
		return "", false
	}
	return s.mgr.ImageKind(name)
}

// imageIsRaw reports whether a named image is a raw ISO image.
func (s *Server) imageIsRaw(name string) bool {
	kind, _ := s.imageKindOf(name)
	return kind == "iso"
}

// vmIsRaw reports whether a booted VM is a raw ISO guest. vm.Raw is the
// authority once the VM exists (set by the desktop package at boot, like
// VM.Headless); callers check it first and use imageIsRaw only before a
// VM exists.
func vmIsRaw(vm *desktop.VM) bool {
	return vm != nil && vm.Raw
}

// canonicalImageName resolves a requested image name against this daemon's
// default, tolerating a nil config.
func (s *Server) canonicalImageName(name string) string {
	def := ""
	if s != nil && s.cfg != nil {
		def = s.cfg.Image
	}
	return desktop.CanonicalImage(name, def)
}

// EgressPolicyForIP resolves the policy for a guest by its address. The egress
// proxy calls this for every connection, so a per-desktop policy is enforced
// without the guest knowing anything about it.
func (s *Server) EgressPolicyForIP(ip string) (egress.Policy, bool) {
	for _, d := range s.mgr.List() {
		if d.GuestIP == ip {
			return s.policyFor(d.ID), true
		}
	}
	return egress.Policy{}, false
}

// setDesktopPolicy updates a desktop's egress policy after creation.
func (s *Server) setDesktopPolicy(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.visibleVM(w, r, id); !ok {
		return
	}
	var req struct {
		Allow []string `json:"allow"`
		Deny  []string `json:"deny"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	p := egress.Policy{Allow: req.Allow, Deny: req.Deny}
	s.setPolicy(id, p)
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "allow": p.Allow, "deny": p.Deny})
}

// Handler returns the root HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /api/desktops", s.create)
	mux.HandleFunc("GET /api/status", s.status)
	mux.HandleFunc("GET /api/images", s.images)
	mux.HandleFunc("POST /api/images/{name}/pull", s.imagePull)

	// Cloud storage (where volume bytes live) — owner-only, see minRoleFor.
	mux.HandleFunc("GET /api/cloud", s.cloudGet)
	mux.HandleFunc("PUT /api/cloud", s.cloudPut)
	mux.HandleFunc("DELETE /api/cloud", s.cloudDelete)
	mux.HandleFunc("GET /api/desktops", s.list)
	mux.HandleFunc("GET /api/desktops/{id}", s.get)
	mux.HandleFunc("DELETE /api/desktops/{id}", s.destroy)
	mux.HandleFunc("POST /api/desktops/{id}/pause", s.pause)
	mux.HandleFunc("POST /api/desktops/{id}/resume", s.resume)
	mux.HandleFunc("POST /api/desktops/{id}/policy", s.setDesktopPolicy)
	// Auto-stop: a desktop that stops by itself after a while, and a way to
	// push that deadline back.
	mux.HandleFunc("POST /api/desktops/{id}/extend", s.extendDesktop)

	// What the guest has run, and what is running in it now. The agent keeps
	// the history on the guest's own disk, so it survives the host's restart
	// and is readable while the desktop is stopped.
	mux.HandleFunc("GET /api/desktops/{id}/history", s.agentHistory)
	mux.HandleFunc("GET /api/desktops/{id}/processes", s.agentProcesses)

	// The screen and synthetic input. The guest does the work, so a caller
	// can drive the desktop without going through the VNC server — which
	// cannot deliver keystrokes to the guest at all.
	mux.HandleFunc("GET /api/desktops/{id}/screenshot", s.agentScreenshot)
	mux.HandleFunc("GET /api/desktops/{id}/screen", s.agentScreen)
	mux.HandleFunc("POST /api/desktops/{id}/input", s.agentInput)
	mux.HandleFunc("GET /api/desktops/{id}/wait", s.agentWait)
	mux.HandleFunc("POST /api/desktops/{id}/record", s.agentRecord)

	// Memory checkpoints: live RAM+device snapshots on disk, restorable
	// without booting (qemu backend; see docs/snapshots.md).
	mux.HandleFunc("POST /api/desktops/{id}/checkpoint", s.checkpoint)
	mux.HandleFunc("GET /api/desktops/{id}/checkpoints", s.checkpoints)
	mux.HandleFunc("DELETE /api/desktops/{id}/checkpoints/{name}", s.checkpointDelete)
	mux.HandleFunc("POST /api/desktops/{id}/restore", s.restore)
	mux.HandleFunc("POST /api/desktops/{id}/hibernate", s.hibernate)
	mux.HandleFunc("POST /api/desktops/{id}/wake", s.wake)

	// Agent API: exec + files inside the guest (proxied to warmbox-agent).
	mux.HandleFunc("POST /api/desktops/{id}/exec", s.agentExec)
	mux.HandleFunc("GET /api/desktops/{id}/files", s.agentFiles)
	mux.HandleFunc("GET /api/desktops/{id}/file", s.agentFileGet)
	mux.HandleFunc("PUT /api/desktops/{id}/file", s.agentFilePut)
	mux.HandleFunc("DELETE /api/desktops/{id}/file", s.agentFileDelete)
	mux.HandleFunc("POST /api/desktops/{id}/file/move", s.agentFileMove)

	// Agent API: runs (background/streaming exec) and sessions.
	mux.HandleFunc("POST /api/desktops/{id}/runs", s.agentRunCreate)
	mux.HandleFunc("GET /api/desktops/{id}/runs", s.agentRunList)
	mux.HandleFunc("GET /api/desktops/{id}/runs/{run}", s.agentRunGet)
	mux.HandleFunc("GET /api/desktops/{id}/runs/{run}/stream", s.agentRunStream)
	mux.HandleFunc("POST /api/desktops/{id}/runs/{run}/stdin", s.agentRunStdin)
	mux.HandleFunc("DELETE /api/desktops/{id}/runs/{run}", s.agentRunKill)
	mux.HandleFunc("POST /api/desktops/{id}/sessions", s.agentSessionCreate)
	mux.HandleFunc("GET /api/desktops/{id}/sessions", s.agentRunList)
	mux.HandleFunc("GET /api/desktops/{id}/sessions/{run}", s.agentRunGet)
	mux.HandleFunc("GET /api/desktops/{id}/sessions/{run}/output", s.agentSessionOutput)
	mux.HandleFunc("POST /api/desktops/{id}/sessions/{run}/input", s.agentSessionInput)
	mux.HandleFunc("POST /api/desktops/{id}/sessions/{run}/resize", s.agentSessionResize)
	mux.HandleFunc("DELETE /api/desktops/{id}/sessions/{run}", s.agentRunKill)

	// Volumes: portable, cloud-backed disks.
	mux.HandleFunc("POST /api/volumes", s.volumeCreate)
	mux.HandleFunc("GET /api/volumes", s.volumeList)
	mux.HandleFunc("GET /api/volumes/{name}", s.volumeGet)
	mux.HandleFunc("DELETE /api/volumes/{name}", s.volumeDelete)
	mux.HandleFunc("POST /api/volumes/{name}/clone", s.volumeClone)
	mux.HandleFunc("POST /api/volumes/gc", s.volumeGC)

	// Snapshots: frozen volume manifests.
	mux.HandleFunc("POST /api/snapshots", s.snapshotCreate)
	mux.HandleFunc("GET /api/snapshots", s.snapshotList)
	mux.HandleFunc("DELETE /api/snapshots/{id}", s.snapshotDelete)

	// Identity: first-run setup, login, sessions, users, workspaces, API tokens.
	// Setup/login are public by necessity (gated inside withAuth); the rest
	// require a session or token with sufficient rank.
	mux.HandleFunc("GET /api/setup/status", s.setupStatus)
	mux.HandleFunc("POST /api/setup", s.setup)
	mux.HandleFunc("POST /api/login", s.login)
	mux.HandleFunc("POST /api/logout", s.logout)
	mux.HandleFunc("GET /api/me", s.me)
	mux.HandleFunc("PATCH /api/me/password", s.changePassword)
	mux.HandleFunc("GET /api/users", s.listUsers)
	mux.HandleFunc("POST /api/users", s.createUser)
	mux.HandleFunc("PATCH /api/users/{id}", s.updateUser)
	mux.HandleFunc("DELETE /api/users/{id}", s.deleteUser)
	mux.HandleFunc("GET /api/workspaces", s.listWorkspaces)
	mux.HandleFunc("POST /api/workspaces", s.createWorkspace)
	mux.HandleFunc("POST /api/workspaces/{id}/members", s.addWorkspaceMember)
	mux.HandleFunc("DELETE /api/workspaces/{id}/members/{userId}", s.removeWorkspaceMember)
	mux.HandleFunc("GET /api/settings", s.getSettings)
	mux.HandleFunc("PATCH /api/settings", s.updateSettings)
	mux.HandleFunc("GET /api/tokens", s.listTokens)
	mux.HandleFunc("POST /api/tokens", s.createToken)
	mux.HandleFunc("DELETE /api/tokens/{id}", s.deleteToken)

	// Guest readiness callback (guest -> host).
	mux.HandleFunc("GET /internal/ready", s.ready)

	// WebSocket bridge to the guest VNC server.
	mux.HandleFunc("GET /websockify/{id}", s.websockify)

	// Publish a guest HTTP server (e.g. an agent-built dashboard) at a link.
	mux.HandleFunc("GET /p/{id}/{port}/", s.expose)

	// The desktop's voxl stream (page, websocket, screenshots, /wait).
	mux.HandleFunc("GET /voxl/{id}/", s.voxlStream)

	// Short desktop URL: the voxl console, or noVNC when the guest has none.
	mux.HandleFunc("GET /d/{id}", s.dash)

	// Static noVNC assets, one namespace per VM.
	mux.HandleFunc("GET /vnc/{id}/", s.novnc)

	mux.HandleFunc("GET /", s.webui)
	// The middleware itself decides what is public (shell, setup, login,
	// readiness) and what needs an identity, so it always wraps the mux —
	// even with no shared token configured.
	return withRequestID(s.securityHeaders(s.withAuth(mux)))
}

// GuestHandler serves just the callback guests make (readiness), for the
// guest-facing listener. Guests hold no credentials, so nothing here may read
// or change user state, and the source is still checked.
func (s *Server) GuestHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /internal/ready", func(w http.ResponseWriter, r *http.Request) {
		if !s.guestSource(r) {
			writeErr(w, r, http.StatusForbidden, "forbidden", "forbidden", nil)
			return
		}
		s.ready(w, r)
	})
	return mux
}

// securityHeaders applies conservative browser defaults to every response: no
// framing of the dashboard, no MIME sniffing, no referrer leakage, and a CSP
// the app satisfies (same-origin scripts, inline styles for the charts,
// same-origin websockets for the console, blob workers for noVNC).
//
// noVNC and voxl are the exceptions, and they are deliberate ones. Both are
// vendored apps we serve, not pages we wrote, and both bootstrap in ways
// `script-src 'self'` refuses: noVNC's vnc.html starts from an inline module
// script, and voxl's page pulls its own bundles and worklets. A refused
// bootstrap is completely silent — the UI never starts, so it never opens the
// websocket, so the daemon has nothing to log and the page sits on its loading
// screen forever. Allowing those scripts by hash would work exactly until the
// next release changed them, and then break the console just as silently, so
// the CSP stops at our own documents.
func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		if !strings.HasPrefix(r.URL.Path, "/vnc/") && !strings.HasPrefix(r.URL.Path, "/voxl/") {
			h.Set("Content-Security-Policy",
				"default-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'self'; "+
					"img-src 'self' data: blob:; style-src 'self' 'unsafe-inline'; "+
					"script-src 'self'; worker-src 'self' blob:; connect-src 'self' ws: wss:")
		}
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "SAMEORIGIN")
		// HSTS only makes sense (and is only safe to send) over TLS: it
		// tells browsers to refuse plaintext for a year. No includeSubDomains:
		// warmbox is often one vhost among many, and we must not upgrade
		// siblings the operator serves plain. Plaintext loopback stays
		// header-free so local HTTP keeps working.
		if r.TLS != nil {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

// withAuth gates every stateful route. The dashboard shell stays public — it
// carries no data, and the client-side setup/login screens are what onboard a
// first-time visitor. Setup and login are public by necessity (rate limited);
// everything else needs an identity, and mutating or membership-changing routes
// additionally need the rank minRoleFor assigns.
func (s *Server) withAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/ready" {
			// A guest has no credentials, so this route stays open — but only
			// to the networks a guest can dial from. Otherwise anything on the
			// LAN could mark a VM ready at an address of its choosing, and the
			// daemon would then dial that address for VNC and agent traffic.
			if !s.guestSource(r) {
				writeErr(w, r, http.StatusForbidden, "forbidden", "forbidden", nil)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if isShellPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/api/setup/status" && r.Method == http.MethodGet {
			s.setupStatus(w, r)
			return
		}
		if r.URL.Path == "/api/setup" && r.Method == http.MethodPost {
			if s.usersExist() {
				http.NotFound(w, r)
				return
			}
			s.setup(w, r)
			return
		}
		if r.URL.Path == "/api/login" && r.Method == http.MethodPost {
			s.login(w, r)
			return
		}
		ac, ok := s.authenticate(r)
		if !ok {
			writeErr(w, r, http.StatusUnauthorized, "unauthorized", "unauthorized", nil)
			return
		}
		if ac.userID != "" && catalog.RoleRank(ac.role) < minRoleFor(r.Method, r.URL.Path) {
			writeErr(w, r, http.StatusForbidden, "forbidden", "forbidden", nil)
			return
		}
		if !checkOrigin(r, ac.via == "session") {
			writeErr(w, r, http.StatusForbidden, "forbidden", "forbidden", nil)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, ac)))
	})
}

// isShellPath reports whether a request may reach the dashboard without an
// identity. That is the bundle itself (index.html, assets, favicon) and every
// client-side route — /snapshots, /settings, … — because the SPA only renders
// chrome there; the data still comes from the authenticated /api. API, WebSocket
// and console routes are pinned explicitly so they can never slip through the
// gate: everything else falls to webui, which serves a real file if one exists
// and the SPA shell otherwise.
func isShellPath(p string) bool {
	for _, prefix := range []string{"/api/", "/internal/", "/websockify/", "/p/", "/d/", "/vnc/", "/voxl/"} {
		if strings.HasPrefix(p, prefix) {
			return false
		}
	}
	return true
}

// failAcquire reports a create the pool could not serve. A VM that died during
// boot gets the same answer a direct boot gives in waitOrFail, reason included,
// so the caller is told why and not left with "could not start a desktop".
func (s *Server) failAcquire(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, desktop.ErrExitedBeforeReady) {
		s.fail(w, r, http.StatusBadGateway, "desktop_boot_failed", "the desktop failed to boot: "+err.Error(), err)
		return
	}
	s.fail(w, r, http.StatusServiceUnavailable, "desktop_start_failed", "could not start a desktop", err)
}

// callerScope returns the request workspace and whether the caller administers
// (admin or owner — admins see every workspace).
func (s *Server) callerScope(r *http.Request) (string, bool) {
	ac := authOf(r)
	if ac == nil {
		return "", false
	}
	return ac.workspaceID, catalog.RoleRank(ac.role) >= catalog.RoleRank(catalog.RoleAdmin)
}

// wsVisible reports whether a tagged resource is visible to the caller.
// Untagged rows predate scoping and stay visible everywhere; tagged rows only
// to their workspace, or to admins. (Desktops are stricter: an untagged one is
// unleased warm-pool capacity and is not listed at all — see Server.list.)
// Callers answer 404 for hidden rows so one workspace cannot probe another's
// inventory.
func wsVisible(rowWS, ws string, admin bool) bool {
	return admin || rowWS == "" || rowWS == ws
}

// create answers a request for a new desktop.
//
// A create is the one call that costs money and cannot be undone by trying
// again, so it takes two extra precautions. An Idempotency-Key makes a retry
// safe: the same key returns the same desktop instead of a second one. And
// ttl_seconds lets a caller say how long the desktop should live, so a
// throwaway desktop cleans itself up instead of being left running.
func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeErr(w, r, http.StatusBadRequest, "invalid_json", "could not read the request", nil)
		return
	}
	var req createRequest
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &req)
	}

	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	hash := bodyHash(raw)
	answer, found, err := s.idempotentAnswer(w, r, key, hash)
	if err != nil {
		return
	}
	if found {
		// The same request, so the same answer: the desktop that already
		// exists, not a second one that bills twice.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(answer))
		return
	}

	rec := &recorder{header: http.Header{}}
	s.createDesktop(rec, r, req)
	for k, vs := range rec.header {
		w.Header()[k] = vs
	}
	if rec.status == 0 {
		rec.status = http.StatusOK
	}
	w.WriteHeader(rec.status)
	_, _ = w.Write(rec.body.Bytes())

	if rec.status < 200 || rec.status >= 300 {
		return
	}
	if key != "" && s.catalog != nil {
		ws, _ := s.callerScope(r)
		_ = s.catalog.PutIdempotency(catalog.IdempotencyRecord{
			Workspace: ws, Key: key, BodyHash: hash, Response: rec.body.String(),
		})
	}
	// A desktop that was asked to stop by itself needs to know when.
	var out struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(rec.body.Bytes(), &out) == nil && out.ID != "" {
		s.applyTTL(out.ID, time.Duration(req.TTLSeconds)*time.Second)
	}
}

// idempotentAnswer returns what a previous create with this key answered. A
// key that was used with a different body is a mistake, and the caller is
// told so rather than being handed the wrong desktop.
func (s *Server) idempotentAnswer(w http.ResponseWriter, r *http.Request, key, hash string) (string, bool, error) {
	if key == "" || s.catalog == nil {
		return "", false, nil
	}
	ws, _ := s.callerScope(r)
	rec, ok := s.catalog.Idempotency(ws, key)
	if !ok {
		return "", false, nil
	}
	if rec.BodyHash != hash {
		writeErr(w, r, http.StatusConflict, "idempotency_key_reused",
			"this idempotency key was used with a different request", nil)
		return "", false, errIdempotencyConflict
	}
	return rec.Response, true, nil
}

// errIdempotencyConflict marks a key that was reused with a different body.
var errIdempotencyConflict = errors.New("idempotency key reused")

// createRequest is what a caller asks for when it wants a desktop.
type createRequest struct {
	Volume     string   `json:"volume"`
	Image      string   `json:"image"`
	CPUs       uint     `json:"cpus"`
	MemMiB     uint     `json:"mem_mib"`
	TTLSeconds int      `json:"ttl_seconds"`
	Allow      []string `json:"allow"`
	Deny       []string `json:"deny"`
}

// bodyHash identifies a request body for the idempotency check: the same key
// with a different body is a mistake worth reporting.
func bodyHash(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// recorder captures a response so a create can be replayed for a repeated
// Idempotency-Key without running it twice.
type recorder struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func (rec *recorder) Header() http.Header { return rec.header }
func (rec *recorder) Write(b []byte) (int, error) {
	return rec.body.Write(b)
}
func (rec *recorder) WriteHeader(code int) {
	if rec.status == 0 {
		rec.status = code
	}
}

func (s *Server) createDesktop(w http.ResponseWriter, r *http.Request, req createRequest) {
	if !validResources(w, r, req.CPUs, req.MemMiB) {
		return
	}
	if !s.desktopQuotaOK(w, r) {
		return
	}
	pol := s.effectivePolicy(req.Allow, req.Deny)
	custom := req.CPUs > 0 || req.MemMiB > 0
	switch {
	case req.Volume != "":
		s.createWithVolume(w, r, req.Volume, req.Image, pol, req.CPUs, req.MemMiB)
	case req.Image != "":
		s.createImage(w, r, req.Image, pol, req.CPUs, req.MemMiB)
	case custom:
		// Default image, explicitly sized: boot it rather than hand out a
		// default-sized warm VM.
		s.createImage(w, r, "", pol, req.CPUs, req.MemMiB)
	default:
		// A raw default image must never be served from the warm pool:
		// boot it on demand through createImage, which also handles the
		// raw egress-policy refusal and skips the readiness wait.
		if s.imageIsRaw(s.canonicalImageName("")) {
			s.createImage(w, r, "", pol, req.CPUs, req.MemMiB)
			return
		}
		vm, err := s.pool.Acquire(r.Context())
		if err != nil {
			s.failAcquire(w, r, err)
			return
		}
		if vmIsRaw(vm) {
			// Defensive: the pool should never hold a raw VM, but if the
			// default image changed under it, release this one and boot
			// the raw image explicitly instead of leasing it.
			_ = s.pool.Release(vm)
			s.deleteVMState(vm.ID)
			s.createImage(w, r, "", pol, req.CPUs, req.MemMiB)
			return
		}
		ws, _ := s.callerScope(r)
		vm.SetWorkspace(ws)
		s.setPolicy(vm.ID, pol)
		s.recordDesktop(vm.ID, "", "ready", "", 0, ws)
		out := map[string]any{"id": vm.ID}
		screenLinks(out, vm)
		writeJSON(w, http.StatusCreated, out)
	}
}

// Resource requests are bounded: a member may size their own desktop, not hand
// the host something absurd.
const (
	maxDesktopCPUs   = 32
	maxDesktopMemMiB = 65536
	minDesktopMemMiB = 256
)

func validResources(w http.ResponseWriter, r *http.Request, cpus, mem uint) bool {
	if cpus > maxDesktopCPUs {
		writeJSON(w, http.StatusBadRequest,
			map[string]string{"error": fmt.Sprintf("cpus must be 1-%d", maxDesktopCPUs)})
		return false
	}
	if mem != 0 && (mem < minDesktopMemMiB || mem > maxDesktopMemMiB) {
		writeJSON(w, http.StatusBadRequest,
			map[string]string{"error": fmt.Sprintf("memory must be %d-%d MiB", minDesktopMemMiB, maxDesktopMemMiB)})
		return false
	}
	return true
}

// desktopQuotaOK enforces the per-workspace desktop limit set in Settings
// (0 means unlimited).
func (s *Server) desktopQuotaOK(w http.ResponseWriter, r *http.Request) bool {
	limit := s.desktopLimit()
	if limit <= 0 {
		return true
	}
	ws, _ := s.callerScope(r)
	n := 0
	for _, info := range s.mgr.List() {
		if info.Workspace != "" && info.Workspace == ws {
			n++
		}
	}
	if n >= limit {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{
			"error": fmt.Sprintf("this workspace already holds %d desktop(s), its limit; destroy one or raise the limit in Settings", limit),
		})
		return false
	}
	return true
}

// desktopLimit reads the configured cap; 0 (the default) is unlimited.
func (s *Server) desktopLimit() int {
	if s.catalog == nil {
		return 0
	}
	v, err := s.catalog.GetSetting(catalog.SettingMaxDesktopsPerWorkspace)
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// createImage provisions a desktop from a named image. If it is the daemon's
// default image and the caller asked for no particular size it can come from
// the warm pool (instant); anything else boots on demand.
func (s *Server) createImage(w http.ResponseWriter, r *http.Request, name string, pol egress.Policy, cpus, mem uint) {
	// An unnamed create — or "default" — asks for the daemon's default image.
	// Resolve it before the pool check below, so "is this the default?" compares
	// like with like and an unnamed create can be served from the warm pool.
	deflt := desktop.DefaultFor(s.cfg.Image)
	name = desktop.CanonicalImage(name, s.cfg.Image)
	raw := s.imageIsRaw(name)
	if raw && egressPolicyNonEmpty(pol) {
		// Unenforceable: a raw ISO runs no guest agent, so there is
		// nothing inside it to honour an egress policy with. Refuse
		// before booting (and before touching the pool).
		writeErr(w, r, http.StatusBadRequest, "raw_egress_unsupported",
			"a raw ISO image cannot enforce an egress policy; create it without allow/deny restrictions", nil)
		return
	}
	if name == deflt && cpus == 0 && mem == 0 && !raw {
		vm, err := s.pool.Acquire(r.Context())
		if err != nil {
			s.failAcquire(w, r, err)
			return
		}
		if vmIsRaw(vm) {
			// The pool must never serve a raw VM. Release this one and
			// fall through to the explicit boot below.
			_ = s.pool.Release(vm)
			s.deleteVMState(vm.ID)
		} else {
			ws, _ := s.callerScope(r)
			vm.SetWorkspace(ws)
			s.setPolicy(vm.ID, pol)
			s.recordDesktop(vm.ID, "", "ready", "", 0, ws)
			out := map[string]any{"id": vm.ID}
			screenLinks(out, vm)
			writeJSON(w, http.StatusCreated, out)
			return
		}
	}

	id := desktop.NewID()
	vm, err := s.mgr.StartDesktop(desktop.StartSpec{
		ID: id, ImageName: name, CPUs: cpus, MemMiB: mem,
	})
	if err != nil {
		// Include the cause: "could not boot that image" alone does not tell a
		// user that they typo'd a name or asked for one that is not installed.
		s.fail(w, r, http.StatusBadRequest, "desktop_boot_failed", "could not boot that image: "+err.Error(), err)
		return
	}
	// vm.Raw is authoritative once the VM exists; keep it even if the
	// pre-boot ImageKind lookup missed the image.
	raw = raw || vmIsRaw(vm)
	if raw && egressPolicyNonEmpty(pol) {
		_ = s.mgr.Destroy(vm.ID)
		s.deleteVMState(vm.ID)
		writeErr(w, r, http.StatusBadRequest, "raw_egress_unsupported",
			"a raw ISO image cannot enforce an egress policy; create it without allow/deny restrictions", nil)
		return
	}
	ws, _ := s.callerScope(r)
	vm.SetWorkspace(ws)
	s.setPolicy(id, pol)
	if raw {
		// A raw ISO guest never reports warmbox readiness (there is no
		// warmbox init in it), so waiting would just burn the whole
		// timeout. The process is alive if it has not already exited —
		// that is the contract for a 201 here.
		select {
		case <-vm.Done():
			_ = s.mgr.Destroy(vm.ID)
			s.deleteVMState(vm.ID)
			s.fail(w, r, http.StatusBadGateway, "desktop_boot_failed", "the desktop failed to boot", vm.ExitError())
			return
		default:
		}
		s.recordDesktop(id, "", "ready", "", 0, ws)
		out := map[string]any{"id": vm.ID, "raw": true}
		screenLinks(out, vm)
		writeJSON(w, http.StatusCreated, out)
		return
	}
	s.recordDesktop(id, "", "booting", "", 0, ws)
	wctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()
	if !s.waitOrFail(w, r, wctx, vm) {
		return
	}
	out := map[string]any{"id": vm.ID}
	screenLinks(out, vm)
	writeJSON(w, http.StatusCreated, out)
}

// screenLinks adds a desktop's streaming endpoints to a create response.
// A headless image has no screen, so the keys are omitted rather than handed
// out as links to a page that can never load.
func screenLinks(out map[string]any, vm *desktop.VM) {
	info := vm.Info()
	if info.Headless {
		return
	}
	out["vnc"] = "/d/" + info.ID
	out["ws"] = "/websockify/" + info.ID
}

// waitOrFail blocks until a freshly booted VM is ready, and on failure says
// which of the three things happened — the client gave up, the boot timed out,
// or the VM died — instead of one vague message for all of them. A VM that
// exits during boot is the common one (a missing kernel, a bad image), and it
// used to take the full timeout to report, which is why a failure looked like
// nothing happening at all.
func (s *Server) waitOrFail(w http.ResponseWriter, r *http.Request, ctx context.Context, vm *desktop.VM) bool {
	if _, err := s.mgr.WaitReady(ctx, vm.ID); err != nil {
		_ = s.mgr.Destroy(vm.ID)
		s.deleteVMState(vm.ID)
		switch {
		case errors.Is(err, context.Canceled):
			s.fail(w, r, http.StatusGatewayTimeout, "desktop_not_ready", "the desktop was still booting when the client disconnected", err)
		case errors.Is(err, context.DeadlineExceeded):
			s.fail(w, r, http.StatusGatewayTimeout, "desktop_not_ready", "the desktop did not become ready in time", err)
		default:
			s.fail(w, r, http.StatusBadGateway, "desktop_boot_failed", "the desktop failed to boot: "+err.Error(), err)
		}
		return false
	}
	return true
}

// ImageStatus is one row of the Images page: an image this build knows about,
// whether it is installed, and what is happening to it.
type ImageStatus struct {
	Name     string `json:"name"`
	Headless bool   `json:"headless"`
	// Installed means the daemon can boot it right now.
	Installed bool `json:"installed"`
	// Pullable is false when there is nothing to download: either the image is
	// not published, or it was built on this machine and this binary has never
	// heard of it.
	Pullable bool `json:"pullable"`
	// State is "installed", "available", "pulling" or "failed".
	State string `json:"state"`
	// Detail explains a failure; Done and Total describe a download in flight.
	Detail string `json:"detail,omitempty"`
	Done   int64  `json:"done,omitempty"`
	Total  int64  `json:"total,omitempty"`
	// Kind is the image's boot kind when the installed meta (or the
	// manager's ImageKind lookup) declares one — "iso" for a raw ISO
	// image, "overlay"/"efi" for the kinds built here. Empty when
	// unknown (older meta.json, or a catalogue image not yet installed).
	Kind string `json:"kind,omitempty"`
	// Arch is the guest architecture when the installed meta declares one.
	Arch string `json:"arch,omitempty"`
	// Raw reports a raw ISO image: it boots with no guest agent.
	Raw bool `json:"raw,omitempty"`
}

// fillStatusKindArch surfaces kind/arch/raw on a status row from the
// installed image's meta, falling back to the manager's ImageKind lookup
// for the kind when the meta does not declare one (an older meta.json
// may carry no kind even though the files on disk resolve to one).
func (s *Server) fillStatusKindArch(st *ImageStatus, meta desktop.ImageMeta) {
	st.Kind = meta.Kind
	if st.Kind == "" {
		if kind, ok := s.imageKindOf(st.Name); ok {
			st.Kind = kind
		}
	}
	st.Arch = meta.Arch
	st.Raw = st.Kind == "iso"
}

// imageStatuses merges the two things that describe an image: whether it is
// installed on this machine, and whether the registry this binary shipped with
// knows about it.
//
// The union is the point. The registry alone would hide an image built here from
// a local config; the installed list alone is why the page had nothing to say
// about an image that exists and could be fetched, but has not been.
func (s *Server) imageStatuses() []ImageStatus {
	return s.imageStatusesFrom(s.mgr.ImageMetas())
}

// imageStatusesFrom is imageStatuses over an already-taken ImageMetas
// snapshot. The images handler needs the same metas for its "image_meta"
// field, so taking the snapshot once there (instead of re-reading every
// image's meta.json a second time) is the efficiency win available from
// this file; a cached snapshot inside the desktop package would be the
// integrator's further half.
func (s *Server) imageStatusesFrom(installed map[string]desktop.ImageMeta) []ImageStatus {
	out := make([]ImageStatus, 0, len(installed))
	known := make(map[string]bool, len(installed))

	for _, c := range imagecfg.Catalogue() {
		known[c.Name] = true
		st := ImageStatus{Name: c.Name, Headless: c.Headless, Pullable: c.Publish}
		if meta, ok := installed[c.Name]; ok {
			// The installed image is the authority on what it is: its meta.json
			// is what the daemon actually acts on.
			st.Installed, st.Headless, st.State = true, meta.Headless, "installed"
			s.fillStatusKindArch(&st, meta)
		} else {
			st.State = "available"
		}
		out = append(out, st)
	}
	for name, meta := range installed {
		if known[name] {
			continue
		}
		st := ImageStatus{
			Name: name, Headless: meta.Headless, Installed: true, State: "installed",
		}
		s.fillStatusKindArch(&st, meta)
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })

	for i := range out {
		st, ok := s.pulls.state(out[i].Name)
		if !ok {
			continue
		}
		if st.active {
			out[i].State, out[i].Done, out[i].Total = "pulling", st.done, st.total
			continue
		}
		if st.err != nil && !out[i].Installed {
			out[i].State, out[i].Detail = "failed", st.err.Error()
		}
	}
	return out
}

// imagePull starts a background download of a published image.
//
// It returns as soon as the job is registered: an image is hundreds of MB, and a
// request that blocks for minutes is a request that looks like nothing happening
// — which is exactly how a failed create read before the wait learned to fail
// fast.
func (s *Server) imagePull(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, admin := s.callerScope(r); !admin {
		writeErr(w, r, http.StatusForbidden, "invalid_request", "installing an image changes the daemon for everyone; ask an admin", nil)
		return
	}
	c, ok := imagecfg.Find(imagecfg.Catalogue(), name)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error": fmt.Sprintf("no image called %q in this build", name),
		})
		return
	}
	if !c.Publish {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": fmt.Sprintf("%q is not published — build it from a checkout with `warmbox image build %s`", name, name),
		})
		return
	}
	if r.URL.Query().Get("force") == "" && slices.Contains(s.mgr.Images(), name) {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": fmt.Sprintf("%q is already installed (add ?force=1 to replace it)", name),
		})
		return
	}
	job, started := s.pulls.start(name)
	if !started {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": fmt.Sprintf("%q is already downloading", name),
		})
		return
	}
	fmt.Fprintf(s.log, "api: pulling image %s for %s\n", name, runtime.GOARCH)
	go s.runImagePull(job, c)
	w.WriteHeader(http.StatusAccepted)
}

// runImagePull is the work behind POST /api/images/{name}/pull: resolve the
// published artifact and its checksum, then download and expand it where the
// daemon will find it.
func (s *Server) runImagePull(job *imagePull, c imagecfg.Config) {
	url := release.ImageURL(c.Name, runtime.GOARCH)
	sha, err := desktop.FetchChecksum(url + ".sha256")
	if err != nil {
		err = fmt.Errorf("no published image %q for %s/%s", c.Name, runtime.GOOS, runtime.GOARCH)
	} else {
		err = desktop.FetchImageProgress(s.cfg.ImageDir, c.Name, url, sha, job.report, nil)
	}
	if err != nil {
		fmt.Fprintf(s.log, "image %s: pull failed: %v\n", c.Name, err)
	} else {
		s.mgr.InvalidateImageCache()
		fmt.Fprintf(s.log, "image %s: installed\n", c.Name)
	}
	job.finish(err)
}

// pullRegistry tracks image downloads: at most one in flight per image, with the
// last outcome kept so the dashboard can show it.
type pullRegistry struct {
	mu   sync.Mutex
	jobs map[string]*imagePull
}

func newPullRegistry() *pullRegistry {
	return &pullRegistry{jobs: map[string]*imagePull{}}
}

// start registers a pull for name, or reports false when one is already running.
func (r *pullRegistry) start(name string) (*imagePull, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p, ok := r.jobs[name]; ok && p.snapshot().active {
		return nil, false
	}
	p := &imagePull{name: name, active: true}
	r.jobs[name] = p
	return p, true
}

// state reports what is known about this image's current or last pull.
func (r *pullRegistry) state(name string) (pullState, bool) {
	r.mu.Lock()
	p, ok := r.jobs[name]
	r.mu.Unlock()
	if !ok {
		return pullState{}, false
	}
	return p.snapshot(), true
}

// imagePull is one download: its progress while it runs, and how it ended.
type imagePull struct {
	name string

	mu     sync.Mutex
	done   int64
	total  int64
	active bool
	err    error
}

// pullState is a snapshot of a pull, safe to hand out.
type pullState struct {
	active bool
	done   int64
	total  int64
	err    error
}

func (p *imagePull) snapshot() pullState {
	p.mu.Lock()
	defer p.mu.Unlock()
	return pullState{active: p.active, done: p.done, total: p.total, err: p.err}
}

// report records download progress (called from the download loop).
func (p *imagePull) report(done, total int64) {
	p.mu.Lock()
	p.done, p.total = done, total
	p.mu.Unlock()
}

// finish ends the job, successfully or not.
func (p *imagePull) finish(err error) {
	p.mu.Lock()
	p.active, p.err = false, err
	p.mu.Unlock()
}

// images lists the guest images the daemon can boot, plus the ones this build
// knows about but that are not installed. images and image_meta are the plain
// shape older clients read; catalogue is what the dashboard renders.
func (s *Server) images(w http.ResponseWriter, r *http.Request) {
	// One ImageMetas snapshot feeds both image_meta and the catalogue:
	// each snapshot re-reads every installed image's meta.json.
	metas := s.mgr.ImageMetas()
	writeJSON(w, http.StatusOK, map[string]any{
		"images":     s.mgr.Images(),
		"image_meta": metas,
		"catalogue":  s.imageStatusesFrom(metas),
	})
}

// createWithVolume boots a VM whose writable layer is a persistent volume.
// Volume-backed VMs cannot come from the warm pool (the disk must be attached
// before boot), so they cold-boot. The volume must be visible to the caller.
//
// imageName is the guest image the caller asked for: attaching a volume does not
// mean "whatever the daemon defaults to", and quietly booting a different image
// than the one on screen is the kind of thing nobody notices until they are
// staring at the wrong desktop.
func (s *Server) createWithVolume(w http.ResponseWriter, r *http.Request, name, imageName string, pol egress.Policy, cpus, mem uint) {
	// Checked before the volume branch does any work: a raw ISO boots its
	// own installer/live environment with no warmbox volume plumbing, so
	// volume+iso can never be honoured. Naming no image still counts —
	// the canonical default may itself be raw.
	if s.imageIsRaw(s.canonicalImageName(imageName)) {
		writeErr(w, r, http.StatusBadRequest, "raw_volume_unsupported",
			"a volume cannot be attached to a raw ISO image", nil)
		return
	}
	if !s.volumesEnabled(w, r) {
		return
	}
	ws, admin := s.callerScope(r)
	if s.catalog != nil {
		if v, err := s.catalog.GetVolume(name); err != nil || !wsVisible(v.WorkspaceID, ws, admin) {
			writeErr(w, r, http.StatusNotFound, "unknown_volume", "unknown volume", nil)
			return
		}
	}
	// Fast path: a hibernated desktop already holds this volume. Wake it
	// from its checkpoint (~1s) instead of preparing the volume and cold
	// booting a new desktop. The hibernated record keeps the volume lease,
	// so this must run before lockVolume below.
	if woken, found, werr := s.mgr.WakeForVolume(s.canonicalImageName(imageName), name, ws); werr != nil && !found {
		writeErr(w, r, http.StatusConflict, "hibernated_image_mismatch", werr.Error(), nil)
		return
	} else if werr != nil {
		s.fail(w, r, http.StatusBadGateway, "wake_failed", "could not wake the hibernated desktop for this volume", werr)
		return
	} else if found {
		s.setPolicy(woken.ID, pol)
		out := map[string]any{"id": woken.ID, "volume": name, "woken": true}
		screenLinks(out, woken)
		writeJSON(w, http.StatusCreated, out)
		return
	}
	ctx := r.Context()
	volumeImage, err := s.volumes.EnsureLocal(ctx, name)
	if err != nil {
		s.fail(w, r, http.StatusBadGateway, "volume_prepare_failed", "could not prepare the volume", err)
		return
	}
	id := desktop.NewID()
	if err := s.lockVolume(name, id); err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	vm, err := s.mgr.StartDesktop(desktop.StartSpec{
		ID: id, VolumeName: name, VolumeImage: volumeImage,
		ImageName: imageName, CPUs: cpus, MemMiB: mem,
	})
	if err != nil {
		s.unlockVolume(name, id)
		s.fail(w, r, http.StatusBadRequest, "desktop_boot_failed", "could not boot that image: "+err.Error(), err)
		return
	}
	if vmIsRaw(vm) {
		// Defensive twin of the pre-boot check above: if the booted VM
		// is raw despite ImageKind saying otherwise, destroy it. The
		// destroy hook commits and releases the volume lease, exactly as
		// on the waitOrFail failure path below.
		_ = s.mgr.Destroy(vm.ID)
		s.deleteVMState(vm.ID)
		writeErr(w, r, http.StatusBadRequest, "raw_volume_unsupported",
			"a volume cannot be attached to a raw ISO image", nil)
		return
	}
	vm.SetWorkspace(ws)
	s.setPolicy(id, pol)
	s.recordDesktop(id, name, "booting", "", 0, ws)
	wctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if !s.waitOrFail(w, r, wctx, vm) {
		// The destroy hook commits and releases the volume.
		return
	}
	out := map[string]any{"id": vm.ID, "volume": name}
	screenLinks(out, vm)
	writeJSON(w, http.StatusCreated, out)
}

// consoleHTML is the short desktop page: the console fills the viewport, and the
// iframe inherits the session cookie, so the URL carries no credential of its
// own. Which console is chosen is the only thing that varies.
const consoleHTML = `<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>warmbox</title>
<style>html,body{margin:0;height:100%%;background:#111}
iframe{border:0;width:100vw;height:100vh;display:block}</style></head>
<body><iframe allow="clipboard-read; clipboard-write; autoplay"
 src="%s"></iframe>
</body></html>`

// headlessHTML is what /d/ shows for a desktop with no screen: the link is
// still honoured rather than 404'd (bookmarks and API clients hold it), but
// there is nothing to stream.
const headlessHTML = `<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>warmbox</title>
<style>html,body{margin:0;height:100%%;background:#111;color:#c9d1d9;font:14px/1.6 -apple-system,BlinkMacSystemFont,"Segoe UI",sans-serif}
main{max-width:34rem;margin:0 auto;padding:14vh 1.5rem 0}
h1{font-size:1.05rem;font-weight:600;color:#fff;margin:0 0 .6rem}
p{margin:0 0 .8rem}
code{font-family:ui-monospace,SFMono-Regular,Menlo,monospace;background:#1c2128;padding:.1rem .35rem;border-radius:.25rem}
a{color:#58a6ff}</style></head>
<body><main>
<h1>This desktop has no screen</h1>
<p><code>%s</code> booted a headless image, so there is no desktop to stream.</p>
<p>It is still fully usable through the agent API: run commands with
<code>POST /api/desktops/%s/exec</code>, move files with <code>/files</code>,
or start something long-lived with <code>/runs</code>.</p>
<p><a href="/desktops">Back to desktops</a></p>
</main></body></html>`

// voxlDownHTML is what /d/ shows for a voxl-capable image whose streamer is
// not answering. The classic console used to be the silent fallback here,
// but on TigerVNC guests its keyboard path is broken (see
// docs/limitations.md), so a silent fallback hands the user a desktop they
// can watch but not drive. Say so instead, and keep the classic console one
// explicit click away for images built before voxl existed.
const voxlDownHTML = `<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>warmbox</title>
<style>html,body{margin:0;height:100%%;background:#111;color:#c9d1d9;font:14px/1.6 -apple-system,BlinkMacSystemFont,"Segoe UI",sans-serif}
main{max-width:34rem;margin:0 auto;padding:14vh 1.5rem 0}
h1{font-size:1.05rem;font-weight:600;color:#fff;margin:0 0 .6rem}
p{margin:0 0 .8rem}
code{font-family:ui-monospace,SFMono-Regular,Menlo,monospace;background:#1c2128;padding:.1rem .35rem;border-radius:.25rem}
a{color:#58a6ff}</style></head>
<body><main>
<h1>The screen streamer is not answering</h1>
<p><code>%s</code> should stream with voxl (H.264), but nothing is
listening on its streaming port. The guest may still be booting, the
streamer may have failed to start, or this image predates voxl. Check the
guest log (<code>/var/log/voxl.log</code>) via the agent API.</p>
<p><a href="/d/%s">Retry</a> &middot;
<a href="/d/%s?classic=1">Open the classic console instead</a></p>
<p>The classic console shows the desktop, but on these images its keyboard
does not reach the guest — typing works over the agent API
(<code>POST /api/desktops/%s/input</code>) or in voxl once it is up.</p>
</main></body></html>`

// dash serves the short desktop URL. Voxl is the default console for
// voxl-capable images. The classic noVNC console is used only when it is
// the sole console that can exist — a raw ISO boot (QEMU host VNC; a stock
// OS runs no streamer), an EFI image such as omarchy (wayvnc, no voxl) —
// or when ?classic=1 asks for it explicitly (older images, browsers
// without WebCodecs). A voxl-capable image whose streamer is down gets an
// explicit streamer-down page rather than a silent fallback to the
// broken-keyboard classic console. A request that still carries ?token=
// is redirected to the bare path only when a login cookie already proves the
// session — otherwise the query token IS the credential (API tokens don't set
// cookies) and stripping it would lock the client out.
func (s *Server) dash(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	vm, ok := s.visibleVM(w, r, id)
	if !ok {
		return
	}
	if vm.Headless {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, headlessHTML, id, id)
		return
	}
	if r.URL.Query().Get("token") != "" && s.hasLoginCookie(r) {
		http.Redirect(w, r, "/d/"+id, http.StatusFound)
		return
	}
	// Both consoles take the per-VM password the guest generated, so neither is
	// open to anything else on the host that can reach the guest's ports.
	pass := vm.VNCPassword()

	src := "/vnc/" + id + "/vnc.html?autoconnect=1&resize=scale&show_dot=1&path=/websockify/" + id
	// A raw ISO runs no voxl streamer (and no agent that could start one):
	// force the noVNC branch and skip the probe entirely. vmIsRaw is
	// first so the short-circuit never evaluates voxlUp for a raw VM.
	raw := vmIsRaw(vm)
	classic := raw || r.URL.Query().Get("classic") != ""
	if !classic && s.voxlUp(r.Context(), vm) {
		src = "/voxl/" + id + "/"
		if pass != "" {
			src += "?token=" + url.QueryEscape(pass)
		}
	} else if !classic && vm.ImageKind != "efi" {
		// Voxl-capable image, streamer down: do not silently fall back to
		// the classic console (broken keyboard on TigerVNC guests). EFI
		// images (omarchy/wayvnc) have no voxl at all, so classic remains
		// their only console and falls through below.
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, voxlDownHTML, id, id, id, id)
		return
	} else if pass != "" {
		src += "&password=" + url.QueryEscape(pass)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, consoleHTML, src)
}

// voxlCacheTTL bounds how long a voxl probe answer is reused per VM. The
// /d/ page is polled and reloaded often, and a guest without voxl paid a
// dial (and up to the probe timeout) on every single load; 20s keeps the
// answer fresh enough that a streamer starting is noticed promptly.
const voxlCacheTTL = 20 * time.Second

type voxlProbeEntry struct {
	up bool
	at time.Time
}

// voxlUp reports whether this desktop's streamer answers. Images built before
// voxl have nothing on the port, so the console falls back to noVNC instead of
// showing a page that can never connect. The probe is cheap and host-local: the
// guest is on the NAT next door, and the timeout only costs the page it is on.
// The result (either way) is cached per VM for voxlCacheTTL.
func (s *Server) voxlUp(ctx context.Context, vm *desktop.VM) bool {
	if s.cfg == nil {
		return false
	}
	port := s.cfg.GuestVoxlPort
	ip := vm.IP()
	if port <= 0 || ip == "" {
		return false
	}
	if vm.ID != "" {
		s.probeMu.Lock()
		if e, ok := s.voxlCache[vm.ID]; ok && time.Since(e.at) < voxlCacheTTL {
			up := e.up
			s.probeMu.Unlock()
			return up
		}
		s.probeMu.Unlock()
	}

	up := false
	pctx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodGet,
		"http://"+net.JoinHostPort(ip, strconv.Itoa(port))+"/healthz", nil)
	if err == nil {
		if resp, rerr := guestTransport.RoundTrip(req); rerr == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			up = resp.StatusCode == http.StatusOK
		}
	}

	if vm.ID != "" {
		s.probeMu.Lock()
		if s.voxlCache == nil {
			s.voxlCache = map[string]voxlProbeEntry{}
		}
		s.voxlCache[vm.ID] = voxlProbeEntry{up: up, at: time.Now()}
		s.probeMu.Unlock()
	}
	return up
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	// Collect per-desktop state left behind by destroys this handler did
	// not see — notably the expiry reaper in lifecycle.go.
	s.pruneStaleVMState()
	ws, admin := s.callerScope(r)
	var infos []desktop.Info
	for _, info := range s.mgr.List() {
		// Unleased VMs are warm-pool capacity, not desktops: they show up in the
		// daemon's pool stats, not in anyone's desktop list.
		if info.Workspace == "" {
			continue
		}
		if !wsVisible(info.Workspace, ws, admin) {
			continue
		}
		p := s.policyFor(info.ID)
		info.Allow, info.Deny = p.Allow, p.Deny
		if vm, ok := s.mgr.Get(info.ID); ok {
			info.SSH = vm.Target(s.cfg.GuestSSHPort)
		}
		infos = append(infos, info)
	}
	if infos == nil {
		infos = []desktop.Info{}
	}
	limit, cursor, ok := readPage(w, r)
	if !ok {
		return
	}
	// Newest first, so a page is a stable walk down the list.
	sort.Slice(infos, func(i, j int) bool { return infos[i].Started.After(infos[j].Started) })
	page, info := paginate(infos, limit, cursor, func(d desktop.Info) string { return d.ID })
	writeJSON(w, http.StatusOK, map[string]any{"desktops": page, "pageInfo": info})
}

// visibleVM fetches a desktop the caller may see. Hidden ones 404 so one
// workspace cannot probe another's inventory.
func (s *Server) visibleVM(w http.ResponseWriter, r *http.Request, id string) (*desktop.VM, bool) {
	ws, admin := s.callerScope(r)
	vm, ok := s.mgr.Get(id)
	if !ok || !wsVisible(vm.Info().Workspace, ws, admin) {
		writeErr(w, r, http.StatusNotFound, "unknown_desktop", "unknown desktop", nil)
		return nil, false
	}
	return vm, true
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	vm, ok := s.visibleVM(w, r, id)
	if !ok {
		return
	}
	info := vm.Info()
	p := s.policyFor(id)
	info.Allow, info.Deny = p.Allow, p.Deny
	info.SSH = vm.Target(s.cfg.GuestSSHPort)
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) destroy(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	vm, ok := s.visibleVM(w, r, id)
	if !ok {
		return
	}
	// Warm-pool capacity is the daemon's, not a user's: tearing it down would
	// just make the pool boot another one.
	if vm.Info().Workspace == "" {
		writeErr(w, r, http.StatusConflict, "warm_pool_capacity", "that vm is warm-pool capacity, not one of your desktops", nil)
		return
	}
	if err := s.mgr.Destroy(id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	s.deleteVMState(id)
	if s.catalog != nil {
		_ = s.catalog.DeleteDesktop(id)
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "destroyed", "id": id})
}

// pause freezes a desktop's vCPUs. Its memory (and running session) survive;
// what is reclaimed is CPU. Destroy is what hands RAM back.
func (s *Server) pause(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	vm, ok := s.visibleVM(w, r, id)
	if !ok {
		return
	}
	// Unleased VMs are warm-pool capacity: the pool hands them out on the next
	// create, so freezing one would deliver a frozen desktop.
	if vm.Info().Workspace == "" {
		writeErr(w, r, http.StatusConflict, "warm_pool_capacity", "that vm is warm-pool capacity, not one of your desktops", nil)
		return
	}
	if err := s.mgr.Pause(id); err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "paused", "id": id})
}

// resume thaws a paused desktop; the guest continues where it left off.
func (s *Server) resume(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.visibleVM(w, r, id); !ok {
		return
	}
	if err := s.mgr.Resume(id); err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "running", "id": id})
}

// leasedVM is visibleVM plus the pool rule: warm-pool capacity is the daemon's
// spare, not a desktop, so state-layer operations refuse it like pause does.
func (s *Server) leasedVM(w http.ResponseWriter, r *http.Request, id string) (*desktop.VM, bool) {
	vm, ok := s.visibleVM(w, r, id)
	if !ok {
		return nil, false
	}
	if vm.Info().Workspace == "" {
		writeErr(w, r, http.StatusConflict, "warm_pool_capacity", "that vm is warm-pool capacity, not one of your desktops", nil)
		return nil, false
	}
	return vm, true
}

// checkpoint live-snapshots a desktop's memory to disk; the guest keeps
// running. Body: {"name": "..."} (optional — the daemon names it by time).
func (s *Server) checkpoint(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.leasedVM(w, r, id); !ok {
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	t0 := time.Now()
	info, err := s.mgr.Checkpoint(id, req.Name)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"name": info.Name, "size": info.Size, "created": info.Created,
		"image": info.Image, "checkpoint_ms": time.Since(t0).Milliseconds(),
	})
}

// checkpoints lists a desktop's memory checkpoints, oldest first.
func (s *Server) checkpoints(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.leasedVM(w, r, id); !ok {
		return
	}
	snaps, err := s.mgr.Snapshots(id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"checkpoints": snaps})
}

// checkpointDelete removes one named checkpoint.
func (s *Server) checkpointDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.leasedVM(w, r, id); !ok {
		return
	}
	if err := s.mgr.DeleteSnapshot(id, r.PathValue("name")); err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted", "id": id})
}

// restore rolls a desktop back to a checkpoint, in place: same id, workspace
// and volume, guest uptime continuing. Body: {"name": "..."} (optional —
// defaults to the most recent checkpoint).
func (s *Server) restore(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.leasedVM(w, r, id); !ok {
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	t0 := time.Now()
	vm, err := s.mgr.Restore(id, req.Name)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "restore_failed", "could not restore that desktop", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "restored", "id": vm.ID, "restore_ms": time.Since(t0).Milliseconds(),
	})
}

// hibernate checkpoints a desktop and stops its process: no RAM, no CPU, with
// the record kept for wake. Destroy is what deletes; hibernate is what sleeps.
func (s *Server) hibernate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	vm, ok := s.leasedVM(w, r, id)
	if !ok {
		return
	}
	if err := s.mgr.Hibernate(id); err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	info := vm.Info()
	if s.catalog != nil {
		s.recordDesktop(id, info.Volume, "hibernated", info.GuestIP, 0, info.Workspace)
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "hibernated", "id": id})
}

// wake restores a hibernated desktop from its hibernate checkpoint.
func (s *Server) wake(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.leasedVM(w, r, id); !ok {
		return
	}
	t0 := time.Now()
	vm, err := s.mgr.Wake(id)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "wake_failed", "could not wake that desktop", err)
		return
	}
	info := vm.Info()
	if s.catalog != nil {
		s.recordDesktop(id, info.Volume, "ready", info.GuestIP, 0, info.Workspace)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "awake", "id": vm.ID, "restore_ms": time.Since(t0).Milliseconds(),
	})
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	ip := r.URL.Query().Get("ip")
	// A guest that was asked for a VNC password reports it here, rather than on
	// a command line every process on the host could read.
	if pass := r.URL.Query().Get("vncpass"); pass != "" {
		if vm, ok := s.mgr.Get(id); ok {
			vm.SetVNCPassword(pass)
		}
	}
	if err := s.mgr.MarkReady(id, ip); err != nil {
		if errors.Is(err, desktop.ErrDuplicateGuestIP) {
			// Two desktops at one address would make the daemon talk to the
			// wrong one: an exec meant for one would run in the other. This
			// boot cannot be trusted, so it is thrown away and another VM
			// takes its place.
			fmt.Fprintf(s.log, "api: desktop %s refused: %v\n", id, err)
			_ = s.mgr.Destroy(id)
			s.deleteVMState(id)
			writeErr(w, r, http.StatusConflict, "guest_address_in_use",
				"this desktop got an address that is already in use", nil)
			return
		}
		writeErr(w, r, http.StatusNotFound, "unknown_vm", "unknown vm", nil)
		return
	}
	if s.catalog != nil && id != "" {
		if x, err := s.catalog.GetDesktop(id); err == nil {
			x.State = "ready"
			x.GuestIP = ip
			_ = s.catalog.UpsertDesktop(x)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) websockify(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	vm, ok := s.visibleVM(w, r, id)
	if !ok {
		return
	}
	// Nothing to proxy — the guest runs no X server, so this will never become
	// ready. 409 rather than 503 so a client can tell the two apart.
	if vm.Headless {
		writeErr(w, r, http.StatusConflict, "internal_error", "this desktop is headless: there is no screen to stream", nil)
		return
	}
	target := vm.Target(s.cfg.GuestVNCPort)
	if target == "" {
		writeErr(w, r, http.StatusServiceUnavailable, "desktop_not_ready", "desktop not ready", nil)
		return
	}
	vnc.Proxy(w, r, target, s.log)
}

// guestTransport is shared by every reverse proxy to a desktop (agent API,
// port exposures). A Transport per request leaks: idle keep-alive
// connections are reaped only after IdleConnTimeout, and the zero value
// never reaps — thousands of ESTABLISHED sockets piled up within hours.
// Transports are safe for concurrent use and the pool is keyed by host;
// streams hold their connection while running and are unaffected.
var guestTransport = &http.Transport{
	DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
		return vnc.Dial(addr)
	},
	IdleConnTimeout: 30 * time.Second,
}

// agentReadyTimeout is how long a call waits for a desktop that is still
// coming up. A desktop that has just been created is on its way: the VM
// announces itself ready a moment before its agent starts listening, so a
// call that arrived in between used to fail with "could not reach the
// agent" even though nothing was wrong.
const agentReadyTimeout = 60 * time.Second

// agentReadyCacheTTL is how long a successful agent probe is trusted
// per VM. Steady-state calls mostly take the ready fast path below and
// never dial at all; the cache records the last confirmed target (and
// covers the brief window where the VM is ready but its target has not
// been recomputed yet).
const agentReadyCacheTTL = 5 * time.Second

type agentReadyEntry struct {
	target  string
	expires time.Time
}

func (s *Server) cachedAgentTarget(id string) (string, bool) {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	e, ok := s.agentReady[id]
	if !ok {
		return "", false
	}
	if time.Now().After(e.expires) {
		delete(s.agentReady, id)
		return "", false
	}
	return e.target, true
}

func (s *Server) noteAgentReady(id, target string) {
	if id == "" || target == "" {
		return
	}
	s.probeMu.Lock()
	if s.agentReady == nil {
		s.agentReady = map[string]agentReadyEntry{}
	}
	s.agentReady[id] = agentReadyEntry{target: target, expires: time.Now().Add(agentReadyCacheTTL)}
	s.probeMu.Unlock()
}

// waitForGuestAgent waits until the guest's agent answers, and returns the
// address to reach it on. A desktop that is already up but whose agent is
// genuinely gone fails sooner than one that is still booting: the difference
// matters to a caller deciding whether to retry.
//
// A desktop that is already ready takes the fast path: no probe dial at
// all. The reverse proxy's own dial is the probe, and its ErrorHandler
// answers agent_unreachable if the agent really is gone — cheaper and
// no slower than dialling twice, once to check and once to proxy. The
// probe loop below is only for a desktop still coming up, where the VM
// announces ready a moment before its agent starts listening.
func (s *Server) waitForGuestAgent(r *http.Request, vm *desktop.VM) (string, bool) {
	if vmIsRaw(vm) {
		// agentProxy answers raw_no_agent before calling this; defensive.
		return "", false
	}
	// One deadline for the whole wait, so a caller waits for the agent for at
	// most agentReadyTimeout in total, not once for the boot and again for
	// the agent.
	deadline := time.Now().Add(agentReadyTimeout)
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()

	booting := vm.Info().State != desktop.StateReady
	if !booting {
		// Steady state: skip the probe dial entirely.
		if t, ok := s.cachedAgentTarget(vm.ID); ok {
			if cur := vm.Target(s.cfg.AgentPort); cur == "" || cur == t {
				return t, true
			}
		}
		if t := vm.Target(s.cfg.AgentPort); t != "" {
			s.noteAgentReady(vm.ID, t)
			return t, true
		}
		// Ready but no target yet: fall through to the wait loop with the
		// short ready budget, as before.
	} else if _, err := s.mgr.WaitReady(ctx, vm.ID); err != nil {
		return "", false
	}
	// The agent comes up around the same time as the VM does; give it a
	// moment past readiness, but not the whole timeout for a desktop that was
	// already up.
	budget := deadline
	if !booting {
		budget = time.Now().Add(10 * time.Second)
	}
	// One ticker for the whole loop, rather than a fresh time.After timer
	// on every iteration.
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		// A concurrent call may have confirmed the agent while we waited.
		if t, ok := s.cachedAgentTarget(vm.ID); ok {
			return t, true
		}
		if t := vm.Target(s.cfg.AgentPort); t != "" {
			if conn, err := vnc.Dial(t); err == nil {
				conn.Close()
				s.noteAgentReady(vm.ID, t)
				return t, true
			}
		}
		if time.Now().After(budget) {
			return "", false
		}
		select {
		case <-ctx.Done():
			return "", false
		case <-tick.C:
		}
	}
}

// agentProxyTarget carries the per-request routing (which VM's agent, and
// the concrete agent path with its run/session id) into the Director of a
// ReverseProxy built once and shared across requests.
type agentProxyTarget struct {
	target string
	path   string
}

type agentProxyCtxKey struct{}

// agentProxyBuffers is the shared 32KiB buffer pool for agent reverse
// proxies: a fresh []byte per request (the ReverseProxy default) churns
// the allocator on every file transfer and exec.
var agentProxyBuffers = &pooledBufferPool{
	pool: sync.Pool{New: func() any { return make([]byte, 32<<10) }},
}

type pooledBufferPool struct {
	pool sync.Pool
}

func (p *pooledBufferPool) Get() []byte { return p.pool.Get().([]byte) }

func (p *pooledBufferPool) Put(b []byte) {
	if cap(b) >= 32<<10 {
		p.pool.Put(b)
	}
}

// agentPathTemplate collapses a concrete agent path to its route template
// ("/runs/<id>/stream" -> "/runs/{run}/stream") so proxies are built once
// per agent path, not once per run id or per request.
func agentPathTemplate(path string) string {
	parts := strings.Split(path, "/")
	if len(parts) >= 3 && parts[2] != "" && (parts[1] == "runs" || parts[1] == "sessions") {
		parts[2] = "{run}"
		return strings.Join(parts, "/")
	}
	return path
}

// isAgentStreamTemplate reports whether a route template is an SSE stream:
// the run stream and the session output feed (the guest serves both from
// the same handler). Only these get FlushInterval -1.
func isAgentStreamTemplate(template string) bool {
	return template == "/runs/{run}/stream" || template == "/sessions/{run}/output"
}

// agentProxyFor returns the shared ReverseProxy for an agent path
// template, building it on first use. ReverseProxy is safe for concurrent
// use; the per-VM target and concrete path ride in the request context
// for the Director, and the ErrorHandler uses the request it is handed
// (which carries the request id) instead of a captured one.
func (s *Server) agentProxyFor(template string) *httputil.ReverseProxy {
	s.agentProxyMu.Lock()
	defer s.agentProxyMu.Unlock()
	if s.agentProxies == nil {
		s.agentProxies = map[string]*httputil.ReverseProxy{}
	}
	if p, ok := s.agentProxies[template]; ok {
		return p
	}
	flush := time.Duration(0)
	if isAgentStreamTemplate(template) {
		// Flush immediately so Server-Sent Events (run/session output)
		// stream instead of being buffered until the response ends.
		// Everywhere else the default buffering applies.
		flush = -1
	}
	p := &httputil.ReverseProxy{
		FlushInterval: flush,
		BufferPool:    agentProxyBuffers,
		Director: func(req *http.Request) {
			tc, _ := req.Context().Value(agentProxyCtxKey{}).(agentProxyTarget)
			if tc.target == "" {
				return
			}
			req.URL = &url.URL{
				Scheme:   "http",
				Host:     tc.target,
				Path:     tc.path,
				RawQuery: req.URL.RawQuery,
			}
			req.Host = tc.target
		},
		Transport: guestTransport,
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			s.fail(w, req, http.StatusBadGateway, "agent_unreachable", "could not reach the desktop's agent", err)
		},
	}
	s.agentProxies[template] = p
	return p
}

// agentProxy forwards a request to warmbox-agent inside the guest, preserving
// the method, body and query (the agent exposes /exec, /files, /file, ...).
func (s *Server) agentProxy(w http.ResponseWriter, r *http.Request, id, agentPath string) {
	vm, ok := s.visibleVM(w, r, id)
	if !ok {
		return
	}
	if vmIsRaw(vm) {
		// A raw ISO runs no guest agent, ever: answer at once instead of
		// waiting out the readiness timeout for an agent that cannot
		// come up. This is the one agentProxy entry, so it covers
		// exec/files/runs/sessions alike.
		writeErr(w, r, http.StatusConflict, "raw_no_agent",
			"this desktop is a raw ISO image and runs no guest agent", nil)
		return
	}
	if vm.Info().State == desktop.StateHibernated {
		writeErr(w, r, http.StatusConflict, "desktop_hibernated", "desktop is hibernated — wake it first", nil)
		return
	}
	target, ready := s.waitForGuestAgent(r, vm)
	if !ready {
		writeErr(w, r, http.StatusConflict, "desktop_not_ready",
			"the desktop is not ready yet", map[string]any{"retryable": true})
		return
	}
	proxy := s.agentProxyFor(agentPathTemplate(agentPath))
	ctx := context.WithValue(r.Context(), agentProxyCtxKey{}, agentProxyTarget{target: target, path: agentPath})
	proxy.ServeHTTP(w, r.WithContext(ctx))
}
func (s *Server) agentExec(w http.ResponseWriter, r *http.Request) {
	s.agentProxy(w, r, r.PathValue("id"), "/exec")
}
func (s *Server) agentFiles(w http.ResponseWriter, r *http.Request) {
	s.agentProxy(w, r, r.PathValue("id"), "/files")
}
func (s *Server) agentFileGet(w http.ResponseWriter, r *http.Request) {
	s.agentProxy(w, r, r.PathValue("id"), "/file")
}
func (s *Server) agentFilePut(w http.ResponseWriter, r *http.Request) {
	s.agentProxy(w, r, r.PathValue("id"), "/file")
}
func (s *Server) agentFileDelete(w http.ResponseWriter, r *http.Request) {
	s.agentProxy(w, r, r.PathValue("id"), "/file")
}
func (s *Server) agentFileMove(w http.ResponseWriter, r *http.Request) {
	s.agentProxy(w, r, r.PathValue("id"), "/file/move")
}

// --- runs / sessions: proxy to the guest agent, workspace-scoped via visibleVM ---

func (s *Server) agentRunCreate(w http.ResponseWriter, r *http.Request) {
	s.agentProxy(w, r, r.PathValue("id"), "/runs")
}
func (s *Server) agentRunList(w http.ResponseWriter, r *http.Request) {
	s.agentProxy(w, r, r.PathValue("id"), "/runs")
}
func (s *Server) agentRunGet(w http.ResponseWriter, r *http.Request) {
	s.agentProxy(w, r, r.PathValue("id"), "/runs/"+r.PathValue("run"))
}
func (s *Server) agentRunKill(w http.ResponseWriter, r *http.Request) {
	s.agentProxy(w, r, r.PathValue("id"), "/runs/"+r.PathValue("run"))
}
func (s *Server) agentRunStdin(w http.ResponseWriter, r *http.Request) {
	s.agentProxy(w, r, r.PathValue("id"), "/runs/"+r.PathValue("run")+"/stdin")
}
func (s *Server) agentRunStream(w http.ResponseWriter, r *http.Request) {
	s.agentProxy(w, r, r.PathValue("id"), "/runs/"+r.PathValue("run")+"/stream")
}
func (s *Server) agentSessionCreate(w http.ResponseWriter, r *http.Request) {
	s.agentProxy(w, r, r.PathValue("id"), "/sessions")
}
func (s *Server) agentSessionInput(w http.ResponseWriter, r *http.Request) {
	s.agentProxy(w, r, r.PathValue("id"), "/sessions/"+r.PathValue("run")+"/input")
}
func (s *Server) agentSessionResize(w http.ResponseWriter, r *http.Request) {
	s.agentProxy(w, r, r.PathValue("id"), "/sessions/"+r.PathValue("run")+"/resize")
}
func (s *Server) agentSessionOutput(w http.ResponseWriter, r *http.Request) {
	s.agentProxy(w, r, r.PathValue("id"), "/sessions/"+r.PathValue("run")+"/output")
}

// expose reverse-proxies an HTTP request to a port inside a guest, so a server
// an agent runs there (a dashboard, an app) can be opened and shared as a URL.
// GET /p/<id>/<port>/... -> http://<guest-ip>:<port>/...
func (s *Server) expose(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	port := r.PathValue("port")
	vm, ok := s.visibleVM(w, r, id)
	if !ok {
		return
	}
	ip := vm.IP()
	if ip == "" {
		writeErr(w, r, http.StatusServiceUnavailable, "desktop_not_ready", "desktop not ready", nil)
		return
	}
	if p, err := strconv.Atoi(port); err != nil || p <= 0 || p > 65535 {
		writeErr(w, r, http.StatusBadRequest, "invalid_port", "invalid port", nil)
		return
	}
	target := net.JoinHostPort(ip, port)
	prefix := "/p/" + id + "/" + port

	proxy := &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			req.URL.Scheme = "http"
			req.URL.Host = target
			req.URL.Path = strings.TrimPrefix(req.URL.Path, prefix)
			if req.URL.Path == "" {
				req.URL.Path = "/"
			}
			req.Host = target
		},
		Transport: guestTransport,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			s.fail(w, r, http.StatusBadGateway, "port_unreachable", "could not reach that port on the desktop", err)
		},
	}
	proxy.ServeHTTP(w, r)
}

// voxlStream proxies the desktop's voxl streamer: the page at the root of
// /voxl/<id>/, its websocket, its screenshots and its /wait endpoint.
//
// voxl refuses any request whose Origin is not the host it was asked for, which
// is what stops another site's page from driving the desktop. Our page is
// served from the dashboard's origin, so every request through here would be
// refused; rewriting Origin to the address we dial (an IP, which cannot be
// rebound) makes it look like voxl's own page. Direct requests, which never
// pass through this handler and keep their real Origin, are still refused.
func (s *Server) voxlStream(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	vm, ok := s.visibleVM(w, r, id)
	if !ok {
		return
	}
	port := s.cfg.GuestVoxlPort
	if port <= 0 {
		http.NotFound(w, r)
		return
	}
	ip := vm.IP()
	if ip == "" {
		writeErr(w, r, http.StatusServiceUnavailable, "desktop_not_ready", "desktop not ready", nil)
		return
	}
	target := net.JoinHostPort(ip, strconv.Itoa(port))
	prefix := "/voxl/" + id

	proxy := &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			req.URL.Scheme = "http"
			req.URL.Host = target
			req.URL.Path = strings.TrimPrefix(req.URL.Path, prefix)
			if req.URL.Path == "" {
				req.URL.Path = "/"
			}
			req.Host = target
			req.Header.Set("Origin", "http://"+target)
		},
		Transport: guestTransport,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			s.fail(w, r, http.StatusBadGateway, "stream_unreachable", "could not reach the desktop's streamer", err)
		},
	}
	proxy.ServeHTTP(w, r)
}

// voxlRequest performs one request against a desktop's streamer, authenticated
// with the same per-VM secret the console uses, and relays the answer.
//
// It returns false without writing anything when the guest has no streamer (an
// image built before voxl), so a caller can fall back to the agent's own
// implementation. Once the guest answers, its status and body are relayed
// verbatim: voxl says why it refused better than a rephrasing would.
func (s *Server) voxlRequest(w http.ResponseWriter, r *http.Request, vm *desktop.VM, path string, query url.Values, timeout time.Duration) bool {
	if s.cfg == nil || s.cfg.GuestVoxlPort <= 0 {
		return false
	}
	ip := vm.IP()
	if ip == "" {
		return false
	}
	target := net.JoinHostPort(ip, strconv.Itoa(s.cfg.GuestVoxlPort))
	q := url.Values{}
	for k, v := range query {
		q[k] = v
	}
	if p := vm.VNCPassword(); p != "" {
		q.Set("token", p)
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+target+path+"?"+q.Encode(), nil)
	if err != nil {
		return false
	}
	resp, err := guestTransport.RoundTrip(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	for _, h := range []string{"Content-Type", "Content-Length", "X-Voxl-Seq"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	// A recording is streamed as it is produced, so this copy is the work.
	_, _ = io.Copy(w, resp.Body)
	return true
}

// noVNCCacheControl is the Cache-Control for noVNC assets. They are
// version-pinned (v1.6.0 ships with this daemon), so browsers may keep
// them for a week instead of re-downloading the JS on every console open.
const noVNCCacheControl = "public, max-age=604800"

// buildNoVNCHandler builds the noVNC file server (once) with its
// long-lived cache header. Called from New and, lazily, for
// struct-literal Servers.
func buildNoVNCHandler(dir string) http.Handler {
	files := http.FileServer(http.Dir(dir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", noVNCCacheControl)
		files.ServeHTTP(w, r)
	})
}

func (s *Server) noVNCFileServer() http.Handler {
	s.novncMu.Lock()
	defer s.novncMu.Unlock()
	if s.noVNCHandler == nil {
		s.noVNCHandler = buildNoVNCHandler(noVNCDirOf(s.cfg))
	}
	return s.noVNCHandler
}

func (s *Server) novnc(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.visibleVM(w, r, id); !ok {
		return
	}
	prefix := "/vnc/" + id + "/"
	http.StripPrefix(prefix, s.noVNCFileServer()).ServeHTTP(w, r)
}

// webui serves the embedded dashboard (React SPA). Unknown non-API paths fall
// back to index.html so the client router can resolve them. When the binary was
// built without the web assets (dist absent), it degrades to a short text page.
func (s *Server) webui(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/internal/") {
		http.NotFound(w, r)
		return
	}
	if s.web == nil {
		idle, pending := s.pool.Stats()
		fmt.Fprintf(w, "warmbox orchestrator\n\nwarm pool: %d idle, %d booting\n", idle, pending)
		fmt.Fprintf(w, "dashboard not built — run `make web` and rebuild\n")
		return
	}
	s.web.ServeHTTP(w, r)
}

// --- volumes ---

// recordDesktop keeps the SQLite catalog in sync with the in-memory manager.
func (s *Server) recordDesktop(id, vol, state, ip string, pid int, ws string) {
	if s.catalog == nil || id == "" {
		return
	}
	_ = s.catalog.UpsertDesktop(&catalog.Desktop{ID: id, Volume: vol, State: state, GuestIP: ip, PID: pid, WorkspaceID: ws})
}

// ReapStaleLeases releases every volume lease. Call once at daemon startup,
// right after Reap: no VM survives a restart (leftovers are killed first),
// so any lease on disk belongs to a dead run — typically a daemon that died
// without cleanup. Without this, crashed runs wedge their volumes forever
// and every later create with one fails 409. Live operation always pairs
// lock/unlock, so nothing held at boot can be legitimate.
func (s *Server) ReapStaleLeases() int {
	if s.catalog == nil {
		return 0
	}
	leases, err := s.catalog.ListLeases()
	if err != nil || len(leases) == 0 {
		return 0
	}
	n := 0
	for vol, owner := range leases {
		if err := s.catalog.ReleaseLease(vol, owner); err == nil {
			n++
			if s.log != nil {
				fmt.Fprintf(s.log, "warmbox: reclaimed stale volume lease %s from %s\n", vol, owner)
			}
		}
	}
	return n
}

// lockVolume takes the single-writer lock for a volume (a catalog lease when
// available, otherwise the in-process store lock).
//
// A destroy that timed out client-side leaves its lease behind while the
// server already tore the desktop down — without reconciliation every later
// create fails with "already leased" until a daemon restart. So a conflict
// against an owner with no live desktop is treated as stale: it is released
// and the acquire retried once, and the theft is logged.
func (s *Server) lockVolume(name, owner string) error {
	if err := s.acquireLease(name, owner); err == nil {
		return nil
	} else if !isLeaseConflict(err) {
		return err
	}
	if s.volumeOwnerLive(name) {
		return fmt.Errorf("volume %q is already leased", name)
	}
	stale := s.volumeOwner(name)
	if s.log != nil {
		fmt.Fprintf(s.log, "warmbox: reclaimed stale volume lease %s from dead desktop %s\n", name, stale)
	}
	s.unlockVolume(name, stale)
	s.volumes.Release(name, stale)
	return s.acquireLease(name, owner)
}

func (s *Server) acquireLease(name, owner string) error {
	if s.catalog != nil {
		return s.catalog.AcquireLease(name, owner)
	}
	return s.volumes.Attach(name, owner)
}

// volumeOwnerLive reports whether a volume's current owner is a live desktop.
// A nil manager means fail-closed: the owner counts as live, so a lease is
// never stolen without something to check liveness against.
func (s *Server) volumeOwnerLive(name string) bool {
	owner := s.volumeOwner(name)
	if owner == "" || s.mgr == nil {
		return owner != ""
	}
	for _, info := range s.mgr.List() {
		if info.ID == owner {
			return true
		}
	}
	return false
}

// isLeaseConflict reports whether err is a "held by someone else" lock
// failure, as opposed to a storage error.
func isLeaseConflict(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "already attached") ||
		strings.Contains(err.Error(), "already leased")
}

func (s *Server) unlockVolume(name, owner string) {
	if s.catalog != nil {
		_ = s.catalog.ReleaseLease(name, owner)
		return
	}
	s.volumes.Release(name, owner)
}

func (s *Server) volumeOwner(name string) string {
	if s.catalog != nil {
		o, _ := s.catalog.LeaseOwner(name)
		return o
	}
	return s.volumes.AttachedTo(name)
}

func (s *Server) volumesEnabled(w http.ResponseWriter, r *http.Request) bool {
	if s.volumes == nil {
		writeErr(w, r, http.StatusServiceUnavailable, "invalid_request", "volumes are not configured", nil)
		return false
	}
	return true
}

func (s *Server) volumeCreate(w http.ResponseWriter, r *http.Request) {
	if !s.volumesEnabled(w, r) {
		return
	}
	var req struct {
		Name         string `json:"name"`
		Size         string `json:"size"`
		From         string `json:"from"`
		FromSnapshot string `json:"from_snapshot"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "invalid json", nil)
		return
	}
	size, err := parseSize(req.Size)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// Cloning copies the source's bytes, so the source has to belong to the
	// caller: without this a member could clone another workspace's volume (or
	// snapshot) into their own and then read the files.
	ws, admin := s.callerScope(r)
	if s.catalog != nil {
		if req.From != "" {
			v, err := s.catalog.GetVolume(req.From)
			if err != nil || !wsVisible(v.WorkspaceID, ws, admin) {
				writeErr(w, r, http.StatusNotFound, "unknown_volume", "unknown volume", nil)
				return
			}
		}
		if req.FromSnapshot != "" {
			sn, err := s.catalog.GetSnapshot(req.FromSnapshot)
			if err != nil || !wsVisible(sn.WorkspaceID, ws, admin) {
				writeErr(w, r, http.StatusNotFound, "invalid_request", "unknown snapshot", nil)
				return
			}
		}
	}
	var m *volume.Meta
	if req.FromSnapshot != "" {
		m, err = s.volumes.CreateFromSnapshot(r.Context(), req.Name, req.FromSnapshot)
	} else {
		m, err = s.volumes.Create(r.Context(), req.Name, size, req.From)
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if s.catalog != nil {
		_ = s.catalog.UpsertVolume(&catalog.Volume{
			Name:        m.Name,
			Size:        m.Size,
			ChunkSize:   m.ChunkSize,
			Remote:      s.cfg.VolumePrefix + "/" + m.Name,
			From:        m.From,
			WorkspaceID: ws,
			CreatedAt:   m.Created,
		})
	}
	writeJSON(w, http.StatusCreated, m)
}

func (s *Server) volumeList(w http.ResponseWriter, r *http.Request) {
	if !s.volumesEnabled(w, r) {
		return
	}
	if s.catalog != nil {
		ws, admin := s.callerScope(r)
		var vs []*catalog.Volume
		var err error
		if admin {
			vs, err = s.catalog.ListVolumes()
		} else {
			vs, err = s.catalog.ListVolumesInWorkspace(ws)
		}
		if err != nil {
			s.fail(w, r, http.StatusInternalServerError, "volume_list_failed", "could not list volumes", err)
			return
		}
		if vs == nil {
			vs = []*catalog.Volume{}
		}
		limit, cursor, ok := readPage(w, r)
		if !ok {
			return
		}
		page, info := paginate(vs, limit, cursor, func(v *catalog.Volume) string { return v.Name })
		writeJSON(w, http.StatusOK, map[string]any{"volumes": page, "pageInfo": info})
		return
	}
	vols, err := s.volumes.List(r.Context())
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "volume_list_failed", "could not list volumes", err)
		return
	}
	if vols == nil {
		vols = []*volume.Meta{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"volumes": vols})
}

func (s *Server) volumeGet(w http.ResponseWriter, r *http.Request) {
	if !s.volumesEnabled(w, r) {
		return
	}
	if s.catalog != nil {
		m, err := s.catalog.GetVolume(r.PathValue("name"))
		ws, admin := s.callerScope(r)
		if err != nil || !wsVisible(m.WorkspaceID, ws, admin) {
			writeErr(w, r, http.StatusNotFound, "unknown_volume", "unknown volume", nil)
			return
		}
		writeJSON(w, http.StatusOK, m)
		return
	}
	m, err := s.volumes.Get(r.Context(), r.PathValue("name"))
	if err != nil {
		writeErr(w, r, http.StatusNotFound, "unknown_volume", "unknown volume", nil)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) volumeDelete(w http.ResponseWriter, r *http.Request) {
	if !s.volumesEnabled(w, r) {
		return
	}
	name := r.PathValue("name")
	if s.catalog != nil {
		ws, admin := s.callerScope(r)
		if v, err := s.catalog.GetVolume(name); err != nil || !wsVisible(v.WorkspaceID, ws, admin) {
			writeErr(w, r, http.StatusNotFound, "unknown_volume", "unknown volume", nil)
			return
		}
	}
	if owner := s.volumeOwner(name); owner != "" {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "volume is attached to " + owner})
		return
	}
	if err := s.volumes.Delete(r.Context(), name); err != nil {
		s.fail(w, r, http.StatusInternalServerError, "volume_delete_failed", "could not delete volume", err)
		return
	}
	if s.catalog != nil {
		_ = s.catalog.DeleteVolume(name)
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted", "name": name})
}

// volumeGC deletes remote chunks no volume or snapshot manifest references.
// Failed commits and prepares leave exactly such orphans behind, and nothing
// else ever cleans them. It only deletes unreferenced chunks, so running it
// while a desktop is attached is safe: the attached volume's manifest keeps
// its chunks referenced. Chunks newer than the grace period are spared, so an
// in-flight commit's not-yet-linked uploads survive.
func (s *Server) volumeGC(w http.ResponseWriter, r *http.Request) {
	if !s.volumesEnabled(w, r) {
		return
	}
	var req struct {
		DryRun bool `json:"dry_run"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	rep, err := s.volumes.GC(r.Context(), req.DryRun)
	if err != nil {
		s.fail(w, r, http.StatusBadGateway, "volume_gc_failed", "garbage collection failed", err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

func (s *Server) volumeClone(w http.ResponseWriter, r *http.Request) {
	if !s.volumesEnabled(w, r) {
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "invalid json", nil)
		return
	}
	ws, admin := s.callerScope(r)
	if s.catalog != nil {
		if v, err := s.catalog.GetVolume(r.PathValue("name")); err != nil || !wsVisible(v.WorkspaceID, ws, admin) {
			writeErr(w, r, http.StatusNotFound, "unknown_volume", "unknown volume", nil)
			return
		}
	}
	m, err := s.volumes.Clone(r.Context(), r.PathValue("name"), req.Name)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if s.catalog != nil {
		_ = s.catalog.UpsertVolume(&catalog.Volume{
			Name:        m.Name,
			Size:        m.Size,
			ChunkSize:   m.ChunkSize,
			Remote:      s.cfg.VolumePrefix + "/" + m.Name,
			From:        m.From,
			WorkspaceID: ws,
			CreatedAt:   m.Created,
		})
	}
	writeJSON(w, http.StatusCreated, m)
}

// --- snapshots ---

func (s *Server) snapshotCreate(w http.ResponseWriter, r *http.Request) {
	if !s.volumesEnabled(w, r) {
		return
	}
	var req struct {
		Volume string `json:"volume"`
		Name   string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "invalid json", nil)
		return
	}
	ws, admin := s.callerScope(r)
	if s.catalog != nil {
		if v, err := s.catalog.GetVolume(req.Volume); err != nil || !wsVisible(v.WorkspaceID, ws, admin) {
			writeErr(w, r, http.StatusNotFound, "unknown_volume", "unknown volume", nil)
			return
		}
	}
	snap, err := s.volumes.Snapshot(r.Context(), req.Volume, req.Name)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if s.catalog != nil {
		_ = s.catalog.UpsertSnapshot(&catalog.Snapshot{
			ID: snap.ID, Volume: snap.Volume, Size: snap.Size,
			ChunkSize: snap.ChunkSize, WorkspaceID: ws, CreatedAt: snap.Created,
		})
	}
	writeJSON(w, http.StatusCreated, snap)
}

func (s *Server) snapshotList(w http.ResponseWriter, r *http.Request) {
	if !s.volumesEnabled(w, r) {
		return
	}
	if s.catalog != nil {
		ws, admin := s.callerScope(r)
		var snaps []*catalog.Snapshot
		var err error
		if admin {
			snaps, err = s.catalog.ListSnapshots(r.URL.Query().Get("volume"))
		} else {
			snaps, err = s.catalog.ListSnapshotsInWorkspace(ws, r.URL.Query().Get("volume"))
		}
		if err != nil {
			s.fail(w, r, http.StatusInternalServerError, "snapshot_list_failed", "could not list snapshots", err)
			return
		}
		if snaps == nil {
			snaps = []*catalog.Snapshot{}
		}
		limit, cursor, ok := readPage(w, r)
		if !ok {
			return
		}
		page, info := paginate(snaps, limit, cursor, func(s *catalog.Snapshot) string { return s.ID })
		writeJSON(w, http.StatusOK, map[string]any{"snapshots": page, "pageInfo": info})
		return
	}
	snaps, err := s.volumes.ListSnapshots(r.Context())
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "snapshot_list_failed", "could not list snapshots", err)
		return
	}
	if snaps == nil {
		snaps = []*volume.Snapshot{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"snapshots": snaps})
}

func (s *Server) snapshotDelete(w http.ResponseWriter, r *http.Request) {
	if !s.volumesEnabled(w, r) {
		return
	}
	id := r.PathValue("id")
	// Deleting is destructive, so prove the snapshot is the caller's before
	// touching it; a hidden one 404s like every other scoped resource.
	if s.catalog != nil {
		ws, admin := s.callerScope(r)
		sn, err := s.catalog.GetSnapshot(id)
		if err != nil || !wsVisible(sn.WorkspaceID, ws, admin) {
			writeErr(w, r, http.StatusNotFound, "invalid_request", "unknown snapshot", nil)
			return
		}
	}
	if err := s.volumes.DeleteSnapshot(r.Context(), id); err != nil {
		s.fail(w, r, http.StatusInternalServerError, "snapshot_delete_failed", "could not delete snapshot", err)
		return
	}
	if s.catalog != nil {
		_ = s.catalog.DeleteSnapshot(id)
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted", "id": id})
}

// parseSize parses "8G", "512M", "1024" (bytes) into a byte count. An empty
// string yields 0 (meaning "use the base image size").
func parseSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	up := strings.ToUpper(s)
	mult := int64(1)
	switch {
	case strings.HasSuffix(up, "T"):
		mult, s = 1<<40, s[:len(s)-1]
	case strings.HasSuffix(up, "G"):
		mult, s = 1<<30, s[:len(s)-1]
	case strings.HasSuffix(up, "M"):
		mult, s = 1<<20, s[:len(s)-1]
	}
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	return n * mult, nil
}
