package api

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"warmbox/internal/catalog"
)

// Authentication model.
//
//   - Fresh installs have no users. Until the first account is created, the
//     only public routes are the shell, setup status, setup and login —
//     everything else is 401.
//   - Browsers authenticate with an opaque session cookie (the WebSocket and
//     console routes cannot send headers, so they inherit it).
//     CLI and scripts use per-user API tokens as Bearer credentials, which
//     also work as ?token= on console URLs.
//
// Roles rank viewer < member < admin < owner. Reads need viewer, resource
// mutations need member, user management needs admin, and touching owners
// needs owner.
const (
	sessionCookie   = "warmbox_session"
	sessionTTL      = 30 * 24 * time.Hour
	minPasswordLen  = 8
	bcryptCost      = 12
	loginMaxPerMin  = 10
	setupMaxPerHour = 20
)

// authCtx is the identity resolved for a request.
type authCtx struct {
	userID      string
	email       string
	name        string
	role        string
	workspaceID string
	// via is "session" or "token".
	via string
}

type ctxKey struct{}

// authOf returns the identity attached by the middleware, if any.
func authOf(r *http.Request) *authCtx {
	ac, _ := r.Context().Value(ctxKey{}).(*authCtx)
	return ac
}

// usersExist reports whether anyone has completed setup. A lookup failure
// falls back to legacy behaviour rather than bricking the daemon.
func (s *Server) usersExist() bool {
	if s.catalog == nil {
		return false
	}
	n, err := s.catalog.CountUsers()
	if err != nil {
		return false
	}
	return n > 0
}

// authenticate resolves who is calling via session cookie or API token.
// There is no fallback: without users the only public routes are setup,
// login and the shell, and without credentials everything else is 401.
func (s *Server) authenticate(r *http.Request) (*authCtx, bool) {
	if s.catalog == nil {
		return nil, false
	}
	return s.authenticateUsers(r)
}

// authenticateUsers validates session cookies and per-user API tokens.
func (s *Server) authenticateUsers(r *http.Request) (*authCtx, bool) {
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		if ac, ok := s.authSession(r, c.Value); ok {
			ac.via = "session"
			return ac, true
		}
	}
	token := bearerToken(r)
	// A token in the query string is a convenience for console URLs, but URLs
	// leak (logs, history, referrers) — never let one authorize a mutation.
	if token == "" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		token = r.URL.Query().Get("token")
	}
	if token == "" {
		return nil, false
	}
	if ac, ok := s.authAPIToken(r, token); ok {
		ac.via = "token"
		return ac, true
	}
	return nil, false
}

// authSession validates a session cookie and loads its user and role.
func (s *Server) authSession(r *http.Request, raw string) (*authCtx, bool) {
	sum := sha256.Sum256([]byte(raw))
	sess, err := s.catalog.GetSession(hex.EncodeToString(sum[:]))
	if err != nil {
		return nil, false
	}
	return s.ctxForUser(r, sess.UserID, sess.WorkspaceID)
}

// authAPIToken validates a user API token.
func (s *Server) authAPIToken(r *http.Request, raw string) (*authCtx, bool) {
	sum := sha256.Sum256([]byte(raw))
	userID, err := s.catalog.GetAPITokenOwner(hex.EncodeToString(sum[:]))
	if err != nil {
		return nil, false
	}
	s.catalog.TouchAPIToken(hex.EncodeToString(sum[:]))
	ws := r.Header.Get("X-Workspace-ID")
	if ws == "" {
		memberships, err := s.catalog.MembershipsForUser(userID)
		if err != nil || len(memberships) == 0 {
			return nil, false
		}
		ws = memberships[0].ID
	}
	return s.ctxForUser(r, userID, ws)
}

// ctxForUser builds the request identity, honouring an explicit workspace
// switch when the caller belongs to it.
func (s *Server) ctxForUser(r *http.Request, userID, workspaceID string) (*authCtx, bool) {
	u, err := s.catalog.GetUserByID(userID)
	if err != nil {
		return nil, false
	}
	role := ""
	haveRole := false
	if want := r.Header.Get("X-Workspace-ID"); want != "" {
		if got, err := s.catalog.GetMembership(want, userID); err == nil {
			workspaceID = want
			role, haveRole = got, true
		}
	}
	if !haveRole {
		got, err := s.catalog.GetMembership(workspaceID, userID)
		if err != nil {
			return nil, false
		}
		role = got
	}
	return &authCtx{
		userID: u.ID, email: u.Email, name: u.Name,
		role: role, workspaceID: workspaceID,
	}, true
}

func bearerToken(r *http.Request) string {
	if a := r.Header.Get("Authorization"); strings.HasPrefix(a, "Bearer ") {
		return strings.TrimPrefix(a, "Bearer ")
	}
	return ""
}

// hasSessionCookie reports whether the request carries a valid login session.
// The console redirect uses it to decide whether stripping ?token= from the
// URL is safe.
func (s *Server) hasLoginCookie(r *http.Request) bool {
	if s.catalog == nil {
		return false
	}
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		sum := sha256.Sum256([]byte(c.Value))
		if _, err := s.catalog.GetSession(hex.EncodeToString(sum[:])); err == nil {
			return true
		}
	}
	return false
}

// minRoleFor returns the role rank a route needs. Console routes need member
// because opening a guest console is full control of that desktop, not reading.
// Workspace membership endpoints need owner: they create trust boundaries.
func minRoleFor(method, path string) int {
	switch {
	case strings.HasPrefix(path, "/api/users"),
		strings.HasPrefix(path, "/api/settings"):
		return catalog.RoleRank(catalog.RoleAdmin)
	case strings.HasPrefix(path, "/api/cloud"):
		// Node-level storage credentials; the owner sets where bytes live.
		return catalog.RoleRank(catalog.RoleOwner)
	case path == "/api/workspaces" && method == http.MethodPost:
		return catalog.RoleRank(catalog.RoleOwner)
	case strings.HasPrefix(path, "/api/workspaces/"):
		if method == http.MethodGet {
			return catalog.RoleRank(catalog.RoleViewer)
		}
		return catalog.RoleRank(catalog.RoleOwner)
	case strings.HasPrefix(path, "/d/") ||
		strings.HasPrefix(path, "/websockify/") ||
		strings.HasPrefix(path, "/vnc/") ||
		strings.HasPrefix(path, "/voxl/") ||
		strings.HasPrefix(path, "/p/"):
		return catalog.RoleRank(catalog.RoleMember)
	case strings.HasPrefix(path, "/api/"):
		if method == "GET" || method == "HEAD" || method == "OPTIONS" {
			return catalog.RoleRank(catalog.RoleViewer)
		}
		return catalog.RoleRank(catalog.RoleMember)
	}
	return catalog.RoleRank(catalog.RoleViewer)
}

// checkOrigin blocks cross-site form posts against cookie sessions. Bearer and
// query credentials are unaffected (curl and scripts send no Origin), and
// requests without any origin headers pass — browsers always send one on
// credentialed mutations.
func checkOrigin(r *http.Request, viaCookie bool) bool {
	if !viaCookie || r.Method == "GET" || r.Method == "HEAD" || r.Method == "OPTIONS" {
		return true
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		if ref := r.Header.Get("Referer"); ref != "" {
			origin = ref
		} else {
			return true
		}
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if host == "" {
		return false
	}
	reqHost := r.Host
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		reqHost = h
	}
	return strings.EqualFold(host, reqHost)
}

// --- rate limiting (login + setup only) ---

type rateLimiter struct {
	mu     sync.Mutex
	hits   map[string][]time.Time
	max    int
	window time.Duration
}

func newRateLimiter(max int, window time.Duration) *rateLimiter {
	return &rateLimiter{hits: map[string][]time.Time{}, max: max, window: window}
}

func (l *rateLimiter) allow(key string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	// Expired hits are only pruned for the key that comes back, so distinct
	// client IPs would otherwise accumulate forever. Sweep once the map is
	// large.
	if len(l.hits) > 1024 {
		l.sweep(now)
	}
	kept := l.hits[key][:0]
	for _, t := range l.hits[key] {
		if now.Sub(t) < l.window {
			kept = append(kept, t)
		}
	}
	if len(kept) >= l.max {
		l.hits[key] = kept
		return false
	}
	l.hits[key] = append(kept, now)
	return true
}

// sweep drops keys whose hits have all aged out of the window. The caller
// holds l.mu.
func (l *rateLimiter) sweep(now time.Time) {
	for k, ts := range l.hits {
		n := 0
		for _, t := range ts {
			if now.Sub(t) < l.window {
				ts[n] = t
				n++
			}
		}
		if n == 0 {
			delete(l.hits, k)
		} else {
			l.hits[k] = ts[:n]
		}
	}
}

var (
	loginLimiter = newRateLimiter(loginMaxPerMin, time.Minute)
	setupLimiter = newRateLimiter(setupMaxPerHour, time.Hour)
)

func clientIP(r *http.Request) string {
	if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
		if i := strings.Index(fwd, ","); i >= 0 {
			return strings.TrimSpace(fwd[:i])
		}
		return strings.TrimSpace(fwd)
	}
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return h
	}
	return r.RemoteAddr
}

// guestSource reports whether a request came from somewhere a guest could reach
// us: the subnet guests are told to dial (vfkit's vmnet NAT), link-local, or
// loopback (QEMU's user-mode networking appears to come from the host). It
// reads RemoteAddr, never a forwarded header — those are client-supplied.
func (s *Server) guestSource(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return true
	}
	// The guest-facing gateway is configurable, so derive its subnet from the
	// configured address (192.168.64.1 -> 192.168.64.0/24).
	if gw := net.ParseIP(s.cfg.HostAddr); gw != nil {
		if _, subnet, err := net.ParseCIDR(gw.String() + "/24"); err == nil && subnet.Contains(ip) {
			return true
		}
	}
	return false
}

// --- token minting ---

func mintToken(nbytes int) (raw, hash string, err error) {
	b := make([]byte, nbytes)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	raw = hex.EncodeToString(b)
	sum := sha256.Sum256([]byte(raw))
	return raw, hex.EncodeToString(sum[:]), nil
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, raw string) {
	c := &http.Cookie{
		Name:     sessionCookie,
		Value:    raw,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(sessionTTL.Seconds()),
	}
	if r.TLS != nil {
		c.Secure = true
	}
	http.SetCookie(w, c)
}

func clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1,
	})
}

// openSession creates a session for a user and drops the cookie.
func (s *Server) openSession(w http.ResponseWriter, r *http.Request, userID, workspaceID string) error {
	raw, hash, err := mintToken(32)
	if err != nil {
		return err
	}
	if err := s.catalog.CreateSession(hash, userID, workspaceID, time.Now().Add(sessionTTL)); err != nil {
		return err
	}
	setSessionCookie(w, r, raw)
	return nil
}

// --- handlers ---

func decodeJSON(r *http.Request, v any) error {
	defer r.Body.Close()
	return json.NewDecoder(r.Body).Decode(v)
}

func validEmail(email string) bool {
	email = strings.TrimSpace(email)
	at := strings.Index(email, "@")
	return at > 0 && strings.Contains(email[at:], ".")
}

// GET /api/setup/status — public. Reports whether first-run setup is open.
func (s *Server) setupStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"needs_setup": !s.usersExist()})
}

// POST /api/setup — public only while no users exist. Creates the workspace,
// the owner account and a session in one step.
func (s *Server) setup(w http.ResponseWriter, r *http.Request) {
	if s.catalog == nil {
		writeErr(w, r, http.StatusServiceUnavailable, "invalid_request", "account store unavailable", nil)
		return
	}
	if s.usersExist() {
		http.NotFound(w, r)
		return
	}
	if !setupLimiter.allow(clientIP(r)) {
		writeErr(w, r, http.StatusTooManyRequests, "invalid_request", "too many attempts, try again later", nil)
		return
	}
	var req struct {
		Name      string `json:"name"`
		Email     string `json:"email"`
		Password  string `json:"password"`
		Workspace string `json:"workspace"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "invalid request body", nil)
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.Email = strings.TrimSpace(req.Email)
	req.Workspace = strings.TrimSpace(req.Workspace)
	if req.Name == "" {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "name is required", nil)
		return
	}
	if !validEmail(req.Email) {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "a valid email is required", nil)
		return
	}
	if len(req.Password) < minPasswordLen {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "password must be at least 8 characters", nil)
		return
	}
	if req.Workspace == "" {
		req.Workspace = "default"
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcryptCost)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "invalid_request", "could not secure password", nil)
		return
	}
	ws, err := s.catalog.CreateWorkspace(req.Workspace)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "invalid_request", "could not create workspace", nil)
		return
	}
	u, err := s.catalog.CreateUser(req.Name, req.Email, string(hash))
	if err != nil {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "could not create account", nil)
		return
	}
	if err := s.catalog.AddMember(ws.ID, u.ID, catalog.RoleOwner); err != nil {
		writeErr(w, r, http.StatusInternalServerError, "invalid_request", "could not grant ownership", nil)
		return
	}
	if err := s.openSession(w, r, u.ID, ws.ID); err != nil {
		writeErr(w, r, http.StatusInternalServerError, "invalid_request", "could not start session", nil)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"user":      map[string]string{"id": u.ID, "name": u.Name, "email": u.Email},
		"workspace": map[string]string{"id": ws.ID, "name": ws.Name},
		"role":      catalog.RoleOwner,
	})
}

// POST /api/login — public, rate limited. Errors never say which half failed.
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if s.catalog == nil {
		writeErr(w, r, http.StatusServiceUnavailable, "invalid_request", "account store unavailable", nil)
		return
	}
	if !loginLimiter.allow(clientIP(r)) {
		writeErr(w, r, http.StatusTooManyRequests, "invalid_request", "too many attempts, try again later", nil)
		return
	}
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "invalid request body", nil)
		return
	}
	u, hash, err := s.catalog.GetUserByEmail(req.Email)
	if err != nil || bcrypt.CompareHashAndPassword([]byte(hash), []byte(req.Password)) != nil {
		writeErr(w, r, http.StatusUnauthorized, "invalid_request", "invalid email or password", nil)
		return
	}
	memberships, err := s.catalog.MembershipsForUser(u.ID)
	if err != nil || len(memberships) == 0 {
		writeErr(w, r, http.StatusForbidden, "invalid_request", "account has no workspace", nil)
		return
	}
	ws := memberships[0]
	role, err := s.catalog.GetMembership(ws.ID, u.ID)
	if err != nil {
		writeErr(w, r, http.StatusForbidden, "invalid_request", "account has no workspace", nil)
		return
	}
	if err := s.openSession(w, r, u.ID, ws.ID); err != nil {
		writeErr(w, r, http.StatusInternalServerError, "invalid_request", "could not start session", nil)
		return
	}
	writeJSON(w, http.StatusOK, meShape(u, ws, role, memberships))
}

// POST /api/logout — revokes the session.
func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		sum := sha256.Sum256([]byte(c.Value))
		_ = s.catalog.DeleteSession(hex.EncodeToString(sum[:]))
	}
	clearSessionCookie(w)
	writeJSON(w, http.StatusOK, map[string]string{"status": "logged out"})
}

func meShape(u *catalog.User, ws *catalog.Workspace, role string, all []*catalog.Workspace) map[string]any {
	wss := make([]map[string]string, 0, len(all))
	for _, x := range all {
		wss = append(wss, map[string]string{"id": x.ID, "name": x.Name})
	}
	return map[string]any{
		"user":       map[string]string{"id": u.ID, "name": u.Name, "email": u.Email},
		"workspace":  map[string]string{"id": ws.ID, "name": ws.Name},
		"role":       role,
		"workspaces": wss,
	}
}

// GET /api/me — who am I, where, and as what.
func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	ac := authOf(r)
	if ac == nil || ac.userID == "" {
		writeErr(w, r, http.StatusUnauthorized, "invalid_request", "unauthorized", nil)
		return
	}
	// The middleware already loaded this user and their role in the active
	// workspace, so reuse it; only the workspace list (which the identity
	// does not carry, and this response embeds) is fetched here.
	u := &catalog.User{ID: ac.userID, Name: ac.name, Email: ac.email}
	memberships, _ := s.catalog.MembershipsForUser(u.ID)
	var ws *catalog.Workspace
	for _, x := range memberships {
		if x.ID == ac.workspaceID {
			ws = x
		}
	}
	role := ac.role
	if ws == nil && len(memberships) > 0 {
		ws = memberships[0]
		role, _ = s.catalog.GetMembership(ws.ID, u.ID)
	}
	if ws == nil {
		writeErr(w, r, http.StatusForbidden, "invalid_request", "account has no workspace", nil)
		return
	}
	if role == "" {
		role, _ = s.catalog.GetMembership(ws.ID, u.ID)
	}
	writeJSON(w, http.StatusOK, meShape(u, ws, role, memberships))
}

// PATCH /api/me/password — {current, next}.
func (s *Server) changePassword(w http.ResponseWriter, r *http.Request) {
	ac := authOf(r)
	if ac == nil || ac.userID == "" {
		writeErr(w, r, http.StatusUnauthorized, "invalid_request", "unauthorized", nil)
		return
	}
	var req struct {
		Current string `json:"current"`
		Next    string `json:"next"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "invalid request body", nil)
		return
	}
	if len(req.Next) < minPasswordLen {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "password must be at least 8 characters", nil)
		return
	}
	_, hash, err := s.catalog.GetUserByEmail(ac.email)
	if err != nil || bcrypt.CompareHashAndPassword([]byte(hash), []byte(req.Current)) != nil {
		writeErr(w, r, http.StatusUnauthorized, "invalid_request", "current password is incorrect", nil)
		return
	}
	next, err := bcrypt.GenerateFromPassword([]byte(req.Next), bcryptCost)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "invalid_request", "could not secure password", nil)
		return
	}
	if err := s.catalog.SetPasswordHash(ac.userID, string(next)); err != nil {
		s.fail(w, r, http.StatusInternalServerError, "password_change_failed", "could not update password", err)
		return
	}
	// A new password retires every existing session — a stolen cookie must not
	// outlive the password it was taken with — then this browser gets a fresh
	// one so whoever changed it stays signed in.
	if err := s.catalog.DeleteSessionsForUser(ac.userID); err != nil {
		s.fail(w, r, http.StatusInternalServerError, "password_change_failed", "could not update password", err)
		return
	}
	if err := s.openSession(w, r, ac.userID, ac.workspaceID); err != nil {
		writeErr(w, r, http.StatusInternalServerError, "invalid_request", "password updated; sign in again", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "password updated"})
}

// GET /api/users — admin+. Members of the caller's workspace.
func (s *Server) listUsers(w http.ResponseWriter, r *http.Request) {
	ac := authOf(r)
	members, err := s.catalog.ListMembers(ac.workspaceID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "invalid_request", "could not list users", nil)
		return
	}
	out := make([]map[string]string, 0, len(members))
	for _, m := range members {
		out = append(out, map[string]string{
			"id": m.ID, "name": m.Name, "email": m.Email, "role": m.Role,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": out})
}

// POST /api/users — admin+. New users join the caller's workspace with a role
// strictly below the creator's (owners excepted), so admins can grow the team
// but cannot mint peers or owners.
func (s *Server) createUser(w http.ResponseWriter, r *http.Request) {
	ac := authOf(r)
	var req struct {
		Name     string `json:"name"`
		Email    string `json:"email"`
		Password string `json:"password"`
		Role     string `json:"role"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "invalid request body", nil)
		return
	}
	role, err := catalog.ParseRole(req.Role)
	if err != nil {
		role = catalog.RoleMember
	}
	if catalog.RoleRank(role) >= catalog.RoleRank(ac.role) && ac.role != catalog.RoleOwner {
		writeErr(w, r, http.StatusForbidden, "invalid_request", "cannot grant a role at or above your own", nil)
		return
	}
	if !validEmail(req.Email) {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "a valid email is required", nil)
		return
	}
	if len(req.Password) < minPasswordLen {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "password must be at least 8 characters", nil)
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcryptCost)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "invalid_request", "could not secure password", nil)
		return
	}
	u, err := s.catalog.CreateUser(req.Name, req.Email, string(hash))
	if err != nil {
		writeErr(w, r, http.StatusConflict, "invalid_request", "email is already registered", nil)
		return
	}
	if err := s.catalog.AddMember(ac.workspaceID, u.ID, role); err != nil {
		_ = s.catalog.DeleteUser(u.ID)
		writeErr(w, r, http.StatusInternalServerError, "invalid_request", "could not add to workspace", nil)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"user": map[string]string{"id": u.ID, "name": u.Name, "email": u.Email, "role": role},
	})
}

// targetGuard loads the membership being changed and enforces the hierarchy:
// nobody touches a higher rank, only owners touch owners, and the workspace
// always keeps at least one owner.
func (s *Server) targetGuard(w http.ResponseWriter, r *http.Request, ac *authCtx, verb string) (targetID, targetRole string, ok bool) {
	targetID = r.PathValue("id")
	if targetID == "" {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "user id required", nil)
		return "", "", false
	}
	if targetID == ac.userID {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "use your own account settings instead", nil)
		return "", "", false
	}
	var err error
	targetRole, err = s.catalog.GetMembership(ac.workspaceID, targetID)
	if err != nil {
		writeErr(w, r, http.StatusNotFound, "invalid_request", "user not found", nil)
		return "", "", false
	}
	if catalog.RoleRank(targetRole) > catalog.RoleRank(ac.role) ||
		(targetRole == catalog.RoleOwner && ac.role != catalog.RoleOwner) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "cannot " + verb + " a user above your role"})
		return "", "", false
	}
	return targetID, targetRole, true
}

// PATCH /api/users/{id} — {role}. Admin+, owner-only for the owner rank, and
// the last owner cannot be demoted.
func (s *Server) updateUser(w http.ResponseWriter, r *http.Request) {
	ac := authOf(r)
	targetID, targetRole, ok := s.targetGuard(w, r, ac, "change")
	if !ok {
		return
	}
	var req struct {
		Role string `json:"role"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "invalid request body", nil)
		return
	}
	role, err := catalog.ParseRole(req.Role)
	if err != nil {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "unknown role", nil)
		return
	}
	if role == catalog.RoleOwner && ac.role != catalog.RoleOwner {
		writeErr(w, r, http.StatusForbidden, "invalid_request", "only owners can grant ownership", nil)
		return
	}
	if catalog.RoleRank(role) >= catalog.RoleRank(ac.role) && ac.role != catalog.RoleOwner {
		writeErr(w, r, http.StatusForbidden, "invalid_request", "cannot grant a role at or above your own", nil)
		return
	}
	if targetRole == catalog.RoleOwner && role != catalog.RoleOwner {
		if n, _ := s.catalog.CountOwners(ac.workspaceID); n <= 1 {
			writeErr(w, r, http.StatusBadRequest, "invalid_request", "the workspace needs at least one owner", nil)
			return
		}
	}
	if err := s.catalog.SetMemberRole(ac.workspaceID, targetID, role); err != nil {
		writeErr(w, r, http.StatusInternalServerError, "invalid_request", "could not update role", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "role updated", "role": role})
}

// DELETE /api/users/{id} — admin+. Same hierarchy, plus the last owner stays.
func (s *Server) deleteUser(w http.ResponseWriter, r *http.Request) {
	ac := authOf(r)
	targetID, targetRole, ok := s.targetGuard(w, r, ac, "remove")
	if !ok {
		return
	}
	if targetRole == catalog.RoleOwner {
		if n, _ := s.catalog.CountOwners(ac.workspaceID); n <= 1 {
			writeErr(w, r, http.StatusBadRequest, "invalid_request", "the workspace needs at least one owner", nil)
			return
		}
	}
	if err := s.catalog.DeleteUser(targetID); err != nil {
		writeErr(w, r, http.StatusInternalServerError, "invalid_request", "could not remove user", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "user removed"})
}

// GET /api/workspaces — workspaces the caller belongs to.
func (s *Server) listWorkspaces(w http.ResponseWriter, r *http.Request) {
	ac := authOf(r)
	memberships, err := s.catalog.MembershipsForUser(ac.userID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "invalid_request", "could not list workspaces", nil)
		return
	}
	out := make([]map[string]string, 0, len(memberships))
	for _, x := range memberships {
		role, _ := s.catalog.GetMembership(x.ID, ac.userID)
		out = append(out, map[string]string{"id": x.ID, "name": x.Name, "role": role})
	}
	writeJSON(w, http.StatusOK, map[string]any{"workspaces": out})
}

// GET /api/tokens — the caller's own API tokens (hashes never leave).
func (s *Server) listTokens(w http.ResponseWriter, r *http.Request) {
	ac := authOf(r)
	tokens, err := s.catalog.ListAPITokens(ac.userID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "invalid_request", "could not list tokens", nil)
		return
	}
	out := make([]map[string]any, 0, len(tokens))
	for _, t := range tokens {
		out = append(out, map[string]any{
			"id": t.ID, "name": t.Name, "prefix": t.Prefix,
			"created_at": t.CreatedAt, "last_used_at": nullableTime(t.LastUsedAt),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"tokens": out})
}

func nullableTime(t interface{ IsZero() bool }) any {
	if t.IsZero() {
		return nil
	}
	return t
}

// POST /api/tokens — {name}. Returns the plaintext once; it is never shown again.
func (s *Server) createToken(w http.ResponseWriter, r *http.Request) {
	ac := authOf(r)
	var req struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "invalid request body", nil)
		return
	}
	raw, _, err := mintToken(24)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "invalid_request", "could not mint token", nil)
		return
	}
	plaintext := "wb_" + raw
	sum := sha256Sum(plaintext)
	t, err := s.catalog.CreateAPIToken(ac.userID, req.Name, sum, plaintext[:12])
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "invalid_request", "could not store token", nil)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"id": t.ID, "name": t.Name, "prefix": t.Prefix, "token": plaintext,
	})
}

func sha256Sum(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// DELETE /api/tokens/{id} — revoke your own token; admins may revoke anyone's.
func (s *Server) deleteToken(w http.ResponseWriter, r *http.Request) {
	ac := authOf(r)
	id := r.PathValue("id")
	if id == "" {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "token id required", nil)
		return
	}
	scope := ac.userID
	if catalog.RoleRank(ac.role) >= catalog.RoleRank(catalog.RoleAdmin) {
		scope = ""
	}
	if err := s.catalog.DeleteAPIToken(id, scope); err != nil {
		writeErr(w, r, http.StatusInternalServerError, "invalid_request", "could not revoke token", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "token revoked"})
}

// POST /api/workspaces — {name}. Owner only. Trust boundaries are created
// deliberately, never as a side effect. The creator joins as owner so the
// workspace they just made is visible to them.
func (s *Server) createWorkspace(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "invalid request body", nil)
		return
	}
	if req.Name == "" {
		req.Name = "default"
	}
	ws, err := s.catalog.CreateWorkspace(req.Name)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "invalid_request", "could not create workspace", nil)
		return
	}
	ac := authOf(r)
	if ac != nil && ac.userID != "" {
		_ = s.catalog.AddMember(ws.ID, ac.userID, catalog.RoleOwner)
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"workspace": map[string]string{"id": ws.ID, "name": ws.Name},
	})
}

// DELETE /api/workspaces/{id}/members/{userId} — owner only. Removes one
// membership; the account itself survives in its other workspaces. The last
// owner of a workspace cannot be removed.
func (s *Server) removeWorkspaceMember(w http.ResponseWriter, r *http.Request) {
	workspaceID := r.PathValue("id")
	targetID := r.PathValue("userId")
	if workspaceID == "" || targetID == "" {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "workspace and user id required", nil)
		return
	}
	role, err := s.catalog.GetMembership(workspaceID, targetID)
	if err != nil {
		writeErr(w, r, http.StatusNotFound, "invalid_request", "membership not found", nil)
		return
	}
	if role == catalog.RoleOwner {
		if n, _ := s.catalog.CountOwners(workspaceID); n <= 1 {
			writeErr(w, r, http.StatusBadRequest, "invalid_request", "the workspace needs at least one owner", nil)
			return
		}
	}
	if err := s.catalog.RemoveMembership(workspaceID, targetID); err != nil {
		writeErr(w, r, http.StatusInternalServerError, "invalid_request", "could not remove member", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "member removed"})
}

// POST /api/workspaces/{id}/members — {user_id|email, role}. Owner only.
// Adds an existing user to another workspace; use POST /api/users for new
// accounts (they join the caller's workspace).
func (s *Server) addWorkspaceMember(w http.ResponseWriter, r *http.Request) {
	workspaceID := r.PathValue("id")
	if workspaceID == "" {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "workspace id required", nil)
		return
	}
	var req struct {
		UserID string `json:"user_id"`
		Email  string `json:"email"`
		Role   string `json:"role"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "invalid request body", nil)
		return
	}
	role, err := catalog.ParseRole(req.Role)
	if err != nil {
		role = catalog.RoleMember
	}
	var userID string
	if req.UserID != "" {
		if _, err := s.catalog.GetUserByID(req.UserID); err != nil {
			writeErr(w, r, http.StatusNotFound, "invalid_request", "user not found", nil)
			return
		}
		userID = req.UserID
	} else if req.Email != "" {
		u, _, err := s.catalog.GetUserByEmail(req.Email)
		if err != nil {
			writeErr(w, r, http.StatusNotFound, "invalid_request", "user not found", nil)
			return
		}
		userID = u.ID
	} else {
		writeErr(w, r, http.StatusBadRequest, "invalid_request", "user_id or email required", nil)
		return
	}
	if _, err := s.catalog.GetMembership(workspaceID, userID); err == nil {
		if err := s.catalog.SetMemberRole(workspaceID, userID, role); err != nil {
			writeErr(w, r, http.StatusInternalServerError, "invalid_request", "could not update membership", nil)
			return
		}
	} else if err := s.catalog.AddMember(workspaceID, userID, role); err != nil {
		writeErr(w, r, http.StatusInternalServerError, "invalid_request", "could not add member", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "member added", "role": role})
}
