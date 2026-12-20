package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"runtime"
	"sync"
	"time"

	"github.com/Autumn-27/artex/selfupdate"
)

// HTTP surface for the in-app one-click update. The download/verify/swap logic
// lives in package selfupdate; this file owns the auth boundary, concurrency
// mutex, progress fan-out, and telling main "time to exit".
//
// Restarting is not done by this process: once the new version is staged the
// process exits with selfupdate.ExitRestart and the supervisor script (start.sh
// / start.bat, ENTRYPOINT under Docker) relaunches it.

// restartCh is closed once an update is ready or a rollback completed; main
// watches it and exits with ExitRestart.
var (
	restartOnce sync.Once
	restartCh   = make(chan struct{})
)

// RestartRequested returns a channel that closes when the process should exit
// so the supervisor relaunches it.
func RestartRequested() <-chan struct{} { return restartCh }

func requestRestart() { restartOnce.Do(func() { close(restartCh) }) }

// bootState is the result of selfupdate.Bootstrap on this start (upgrade
// succeeded / just rolled back / staged file discarded), injected by main so
// /api/update/check can tell the frontend what happened last time.
var (
	bootStateMu sync.Mutex
	bootState   selfupdate.State
)

// SetBootUpdateState is called once by main at startup.
func SetBootUpdateState(st selfupdate.State) {
	bootStateMu.Lock()
	defer bootStateMu.Unlock()
	bootState = st
}

func bootUpdateState() selfupdate.State {
	bootStateMu.Lock()
	defer bootStateMu.Unlock()
	return bootState
}

// releaseCache caches GitHub's latest release lookup.
//
// The top-bar "update available" hint runs on every page load, and the
// unauthenticated GitHub API allows 60 requests per hour per IP: without a
// cache, a few tabs or refreshes would exhaust the quota and break the real
// update check. An explicit "Check for updates" sets force to bypass the cache.
type releaseCache struct {
	mu  sync.Mutex
	rel *selfupdate.Release
	err error
	at  time.Time
	// fetch is the data source, an injection point for tests only; nil uses the
	// real GitHub query.
	fetch func(context.Context, *http.Client) (*selfupdate.Release, error)
}

const (
	releaseTTL = 30 * time.Minute
	// Failure results are cached briefly too, otherwise every page load would
	// wait out a full timeout when GitHub is unreachable; the TTL is short so
	// it recovers quickly once the network does.
	releaseErrTTL = 2 * time.Minute
	// Lookup timeout. NewClient's 30-minute timeout is for downloading the whole
	// archive; checking a version must not wait that long.
	releaseTimeout = 20 * time.Second
)

var relCache = &releaseCache{}

// get returns the latest Release, serving from cache without touching the
// network when possible.
//
// The lock is held during the fetch, so concurrent requests queue up for one
// lookup instead of each hitting GitHub (several tabs loading at once is
// exactly when rate limiting is easiest to trigger).
func (c *releaseCache) get(ctx context.Context, client *http.Client, force bool) (*selfupdate.Release, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !force {
		ttl := releaseTTL
		if c.err != nil {
			ttl = releaseErrTTL
		}
		if !c.at.IsZero() && time.Since(c.at) < ttl {
			return c.rel, c.err
		}
	}

	fetch := c.fetch
	if fetch == nil {
		fetch = selfupdate.FetchLatest
	}
	ctx, cancel := context.WithTimeout(ctx, releaseTimeout)
	defer cancel()
	rel, err := fetch(ctx, client)
	// A cancelled request (user closed the tab) does not mean GitHub is down;
	// do not cache it, or the next visitor would get a mysterious "cancelled"
	// error.
	if err != nil && ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled) {
		return c.rel, err
	}
	c.rel, c.err, c.at = rel, err, time.Now()
	return rel, err
}

// updateProgress is one progress entry pushed to the frontend.
type updateProgress struct {
	Phase   selfupdate.Phase `json:"phase"`
	Percent int              `json:"percent"` // only meaningful while downloading; -1 otherwise
	Message string           `json:"message"`
	Version string           `json:"version,omitempty"`
	Error   string           `json:"error,omitempty"`
}

// updateHub holds the progress of one update and fans it out to SSE
// subscribers.
//
// running doubles as the mutex: a second POST /api/update/apply while an update
// is running gets 409, so two goroutines cannot write the same artex.new.
type updateHub struct {
	mu      sync.Mutex
	running bool
	cur     updateProgress
	subs    map[chan updateProgress]struct{}
}

var updHub = &updateHub{
	cur:  updateProgress{Phase: selfupdate.PhaseIdle, Percent: -1},
	subs: map[chan updateProgress]struct{}{},
}

// begin claims the update lock; returns false if an update is already running.
func (h *updateHub) begin(version string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.running {
		return false
	}
	h.running = true
	h.cur = updateProgress{Phase: selfupdate.PhaseDownload, Percent: 0, Message: "Preparing…", Version: version}
	h.fanout(h.cur)
	return true
}

// finish ends an update. err == nil means staging succeeded and a restart is
// pending.
func (h *updateHub) finish(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.running = false
	if err != nil {
		h.cur = updateProgress{Phase: selfupdate.PhaseFailed, Percent: -1, Message: "Update failed", Error: err.Error(), Version: h.cur.Version}
	} else {
		h.cur = updateProgress{Phase: selfupdate.PhaseStaged, Percent: 100, Message: "New version ready, restarting…", Version: h.cur.Version}
	}
	h.fanout(h.cur)
}

func (h *updateHub) publish(ph selfupdate.Phase, pct int, msg string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cur = updateProgress{Phase: ph, Percent: pct, Message: msg, Version: h.cur.Version}
	h.fanout(h.cur)
}

// fanout must be called with h.mu held. Subscriber channels are buffered and
// drop when full: progress is transient and must never let a stuck SSE
// connection block the update itself.
func (h *updateHub) fanout(p updateProgress) {
	for ch := range h.subs {
		select {
		case ch <- p:
		default:
		}
	}
}

func (h *updateHub) snapshot() (updateProgress, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cur, h.running
}

func (h *updateHub) subscribe() (<-chan updateProgress, func()) {
	ch := make(chan updateProgress, 64)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.subs, ch)
			h.mu.Unlock()
			close(ch)
		})
	}
}

// selfUpdateCheck queries GitHub for the latest stable release and compares it
// with the running version.
//
// The frontend could call api.github.com directly (GitHub's CORS is *), but
// this endpoint is authoritative: the download is performed by the backend, so
// an update is only possible if the backend can reach GitHub. Cases where the
// browser can connect but the server cannot (intranet server, or a proxy
// configured only in the browser) are common; reporting that at check time is
// more honest than failing later when the update button is clicked.
func (s *Server) selfUpdateCheck(w http.ResponseWriter, r *http.Request) {
	current := BuildVersion
	mode := "binary"
	if selfupdate.InDocker() {
		mode = "docker"
	}
	boot := bootUpdateState()
	out := map[string]any{
		"current":     current,
		"mode":        mode,
		"os":          runtime.GOOS,
		"arch":        runtime.GOARCH,
		"has_backup":  selfupdate.HasBackup(),
		"repo":        selfupdate.Repo,
		"boot_notice": boot.Detail,
		"rolled_back": boot.RolledBack,
	}

	// Background checks use the cache by default; an explicit user "Check for
	// updates" passes force=1 to go back to GitHub.
	force := r.URL.Query().Get("force") != ""
	client := selfupdate.NewClient(s.m.GlobalProxy())
	rel, err := relCache.get(r.Context(), client, force)
	if err != nil {
		out["error"] = err.Error()
		writeJSON(w, http.StatusOK, out)
		return
	}

	latest := rel.TagName
	out["latest"] = latest
	out["notes"] = rel.Body
	out["html_url"] = rel.HTMLURL
	if !rel.PublishedAt.IsZero() {
		out["published_at"] = rel.PublishedAt.Format(time.RFC3339)
	}

	asset := selfupdate.AssetName(latest, runtime.GOOS, runtime.GOARCH)
	out["asset"] = asset
	if a, ok := rel.FindAsset(asset); ok {
		out["asset_available"] = true
		out["size"] = a.Size
	} else {
		out["asset_available"] = false
	}

	cmp, comparable := selfupdate.CompareVersions(current, latest)
	out["comparable"] = comparable
	out["has_update"] = comparable && cmp < 0
	if !comparable {
		// Development builds (dev / git describe with suffix) have no
		// comparable version. Allowing updates would overwrite the binary
		// currently being debugged with a release, so disable one-click update.
		out["reason"] = fmt.Sprintf("Current version %q is not a release version; one-click update is disabled", current)
	}
	writeJSON(w, http.StatusOK, out)
}

// selfUpdateApply downloads and stages the new version, then lets the process
// exit so the supervisor relaunches it.
//
// Returns 202 immediately; the actual work runs in a background goroutine
// because downloading the archive may take minutes and would be cut off by a
// reverse proxy timeout if tied to the request. Progress goes to
// /api/update/stream.
func (s *Server) selfUpdateApply(w http.ResponseWriter, r *http.Request) {
	current := BuildVersion

	// Use the cache so the version installed is the exact one shown and
	// confirmed in the UI.
	client := selfupdate.NewClient(s.m.GlobalProxy())
	rel, err := relCache.get(r.Context(), client, false)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	cmp, comparable := selfupdate.CompareVersions(current, rel.TagName)
	if !comparable {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("Current version %q is not a release version; one-click update is disabled", current))
		return
	}
	if cmp >= 0 {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("Already on the latest version %s", current))
		return
	}
	if !updHub.begin(rel.TagName) {
		writeErr(w, http.StatusConflict, "An update is already in progress")
		return
	}

	go func() {
		// Deliberately use s.ctx rather than the request context: once the HTTP
		// response returns, the request context is cancelled and the download
		// would be aborted immediately.
		err := selfupdate.Stage(s.ctx, client, rel, current, func(ph selfupdate.Phase, pct int, msg string) {
			updHub.publish(ph, pct, msg)
		})
		updHub.finish(err)
		if err != nil {
			log.Printf("[update] update failed: %v", err)
			return
		}
		log.Printf("[update] %s -> %s staged; exiting shortly to complete the swap", current, rel.TagName)
		// Give the frontend a moment to receive the final progress event before
		// triggering the exit.
		time.Sleep(1500 * time.Millisecond)
		requestRestart()
	}()

	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "target": rel.TagName})
}

// selfUpdateRollback actively reverts to the previous version (the artex.old
// backup made before the last swap).
func (s *Server) selfUpdateRollback(w http.ResponseWriter, r *http.Request) {
	if _, running := updHub.snapshot(); running {
		writeErr(w, http.StatusConflict, "An update is in progress; cannot roll back")
		return
	}
	if err := selfupdate.Rollback(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	log.Printf("[update] manually rolled back to the previous version; exiting shortly to switch")
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true})
	go func() {
		time.Sleep(500 * time.Millisecond)
		requestRestart()
	}()
}

// selfUpdateStream pushes update progress over SSE.
func (s *Server) selfUpdateStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch, unsub := updHub.subscribe()
	defer unsub()

	send := func(p updateProgress) {
		b, _ := json.Marshal(p)
		fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	}
	// Send the current state first so a refreshed page immediately sees an
	// update in progress.
	cur, _ := updHub.snapshot()
	send(cur)

	ctx := r.Context()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case p, ok := <-ch:
			if !ok {
				return
			}
			send(p)
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}
