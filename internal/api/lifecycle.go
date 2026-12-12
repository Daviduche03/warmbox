package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// A desktop can be asked to stop by itself. The deadline lives in the
// catalog, not in memory, so it survives the daemon restarting and a
// desktop that was given a lifetime keeps it.

// applyTTL remembers when a desktop should stop by itself. A lifetime of
// zero means it never does.
func (s *Server) applyTTL(id string, ttl time.Duration) {
	if s.catalog == nil || id == "" {
		return
	}
	if ttl <= 0 {
		_ = s.catalog.ClearDesktopDeadline(id)
		return
	}
	_ = s.catalog.SetDesktopDeadline(id, time.Now().Add(ttl))
}

// extendDesktop pushes a desktop's auto-stop deadline back, or clears it so
// the desktop never stops by itself.
func (s *Server) extendDesktop(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	vm, ok := s.visibleVM(w, r, id)
	if !ok {
		return
	}
	var req struct {
		TTLSeconds int `json:"ttl_seconds"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	if req.TTLSeconds < 0 {
		writeErr(w, r, http.StatusBadRequest, "invalid_ttl",
			"ttl_seconds must be 0 or more", nil)
		return
	}
	ttl := time.Duration(req.TTLSeconds) * time.Second
	s.applyTTL(vm.ID, ttl)
	out := map[string]any{"id": vm.ID, "ttlSeconds": req.TTLSeconds}
	if ttl > 0 {
		out["expiresAt"] = time.Now().Add(ttl).UTC().Format(time.RFC3339Nano)
	}
	writeJSON(w, http.StatusOK, out)
}

// StartExpiryReaper stops the desktops whose lifetime has run out. It runs
// until the context is cancelled, so the daemon owns its lifetime.
func (s *Server) StartExpiryReaper(ctx context.Context) {
	if s.catalog == nil {
		return
	}
	go func() {
		tick := time.NewTicker(30 * time.Second)
		defer tick.Stop()
		// Idempotency answers older than a day are history, but a DELETE scan
		// every 30s tick is wasted work; hourly is plenty. One pass at startup
		// catches up after downtime.
		s.pruneIdempotency()
		prune := time.NewTicker(time.Hour)
		defer prune.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				s.expireDesktops()
			case <-prune.C:
				s.pruneIdempotency()
			}
		}
	}()
}

// pruneIdempotency drops idempotency answers older than a day.
func (s *Server) pruneIdempotency() {
	_, _ = s.catalog.PruneIdempotency(time.Now().Add(-24 * time.Hour))
}

// expireDesktops stops the desktops whose deadline has passed. A desktop that
// is already gone is not an error: the deadline outlived it.
func (s *Server) expireDesktops() {
	ids, err := s.catalog.ExpiredDesktops(time.Now())
	if err != nil {
		return
	}
	for _, id := range ids {
		vm, ok := s.mgr.Get(id)
		if !ok {
			_ = s.catalog.ClearDesktopDeadline(id)
			continue
		}
		if vm.Info().Workspace == "" {
			// Warm-pool capacity is the daemon's, not a user's: it is
			// replaced by the pool, not stopped.
			_ = s.catalog.ClearDesktopDeadline(id)
			continue
		}
		if err := s.mgr.Destroy(id); err == nil {
			_ = s.catalog.DeleteDesktop(id)
			_ = s.catalog.ClearDesktopDeadline(id)
			s.deletePolicy(id)
			if s.log != nil {
				s.log.Write([]byte("api: desktop " + id + " reached its time limit and was stopped\n"))
			}
		}
	}
}

// --- guest-side state, proxied ---

// agentHistory lists the commands the guest has run. The agent keeps the
// record on the guest's own disk, so it outlives the host's process.
func (s *Server) agentHistory(w http.ResponseWriter, r *http.Request) {
	s.agentProxy(w, r, r.PathValue("id"), "/history")
}

// agentProcesses lists what is running in the guest right now.
func (s *Server) agentProcesses(w http.ResponseWriter, r *http.Request) {
	s.agentProxy(w, r, r.PathValue("id"), "/processes")
}

// agentScreenshot returns a PNG of the guest's screen.
//
// The streamer already holds the last frame, so asking it costs a copy instead
// of spawning ImageMagick inside the guest. An image without voxl falls back to
// the agent, which captures the root window itself.
func (s *Server) agentScreenshot(w http.ResponseWriter, r *http.Request) {
	vm, ok := s.visibleVM(w, r, r.PathValue("id"))
	if !ok {
		return
	}
	if s.voxlRequest(w, r, vm, "/screenshot", nil, 10*time.Second) {
		return
	}
	s.agentProxy(w, r, vm.ID, "/screenshot")
}

// agentScreen returns the guest's screen size.
func (s *Server) agentScreen(w http.ResponseWriter, r *http.Request) {
	s.agentProxy(w, r, r.PathValue("id"), "/screen")
}

// agentWait blocks until the desktop's screen settles (or, with ?change=1,
// until it changes at all) and answers with voxl's own JSON: changed, timed_out,
// seq and waited_ms.
//
// This is the difference between an agent that sleeps after every click and one
// that reacts to what actually happened. It is damage-driven inside the guest —
// no polling, no screenshots — so waiting costs nothing while the screen is
// still.
func (s *Server) agentWait(w http.ResponseWriter, r *http.Request) {
	vm, ok := s.visibleVM(w, r, r.PathValue("id"))
	if !ok {
		return
	}
	q := url.Values{}
	for _, k := range []string{"idle", "change", "region", "since", "timeout"} {
		if v := r.URL.Query().Get(k); v != "" {
			q.Set(k, v)
		}
	}
	// voxl's own default timeout is 10s; give the request room above it.
	if !s.voxlRequest(w, r, vm, "/wait", q, 60*time.Second) {
		writeErr(w, r, http.StatusNotImplemented, "stream_unavailable",
			"this desktop has no voxl streamer, so it cannot report when the screen settles", nil)
	}
}

// agentRecord records the screen for a few seconds and answers with an MP4.
//
// voxl saves the H.264 it is already encoding, so there is no second encoder
// and no extra CPU. It does not include the cursor (viewers draw it), and a
// resize ends it.
func (s *Server) agentRecord(w http.ResponseWriter, r *http.Request) {
	vm, ok := s.visibleVM(w, r, r.PathValue("id"))
	if !ok {
		return
	}
	seconds := recordSeconds(r.URL.Query().Get("seconds"))
	w.Header().Set("Content-Disposition", `attachment; filename="`+vm.ID+`.mp4"`)
	if !s.voxlRequest(w, r, vm, "/record", url.Values{"seconds": {strconv.Itoa(seconds)}},
		time.Duration(seconds+30)*time.Second) {
		w.Header().Del("Content-Disposition")
		writeErr(w, r, http.StatusNotImplemented, "stream_unavailable",
			"this desktop has no voxl streamer, so it cannot record", nil)
	}
}

// recordSeconds bounds a recording request. 10s is long enough to show a short
// interaction; 300s is voxl's own default ceiling.
func recordSeconds(v string) int {
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 10
	}
	if n > 300 {
		return 300
	}
	return n
}

// agentInput injects a keystroke, a click or a pointer move into the guest's
// desktop. The guest does it with XTEST, so it works whether or not anyone is
// watching the screen.
func (s *Server) agentInput(w http.ResponseWriter, r *http.Request) {
	s.agentProxy(w, r, r.PathValue("id"), "/input")
}
