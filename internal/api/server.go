package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/EricBintner/PortAuthority/internal/broker"
	"github.com/EricBintner/PortAuthority/internal/guard"
	"github.com/EricBintner/PortAuthority/internal/installer"
	"github.com/EricBintner/PortAuthority/internal/model"
	"github.com/EricBintner/PortAuthority/internal/web"
)

const sessionCookieName = "pa_session"

type trustedConnKey struct{}

// WithTrustedConn marks a request context as arriving over a trusted local transport
// (such as a mode-0600 Unix domain socket), bypassing TCP token and Origin checks.
func WithTrustedConn(ctx context.Context, trusted bool) context.Context {
	return context.WithValue(ctx, trustedConnKey{}, trusted)
}

// IsTrustedConn reports whether r arrived over a trusted local transport.
func IsTrustedConn(r *http.Request) bool {
	if r == nil {
		return false
	}
	v, _ := r.Context().Value(trustedConnKey{}).(bool)
	return v
}

// ServerOptions configures optional security and lifecycle hooks for Server.
type ServerOptions struct {
	DashboardToken string
	DaemonOrigin   string
	ShutdownFn     func()
	EnableWebFn    func(ctx context.Context) (string, string, error)
	AgentsStatusFn func() []model.AgentInstallStatus
}

type Server struct {
	broker       *broker.Broker
	opts         ServerOptions
	mux          *http.ServeMux
	originMu     sync.RWMutex
	daemonOrigin string
}

func NewServer(b *broker.Broker) *Server {
	return NewServerWithOptions(b, ServerOptions{})
}

func NewServerWithOptions(b *broker.Broker, opts ServerOptions) *Server {
	s := &Server{
		broker:       b,
		opts:         opts,
		mux:          http.NewServeMux(),
		daemonOrigin: opts.DaemonOrigin,
	}
	s.routes()
	return s
}

// SetDaemonOrigin updates the allowed HTTP origin dynamically (e.g. after lazy ephemeral TCP bind).
func (s *Server) SetDaemonOrigin(origin string) {
	s.originMu.Lock()
	s.daemonOrigin = origin
	s.originMu.Unlock()
}

func (s *Server) getDaemonOrigin() string {
	s.originMu.RLock()
	defer s.originMu.RUnlock()
	return s.daemonOrigin
}

func (s *Server) Handler() http.Handler {
	return s.securityMiddleware(s.mux)
}

func (s *Server) securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		trusted := IsTrustedConn(r)

		if !trusted {
			// 1. DNS-rebinding defense on all TCP routes: Host must be empty or loopback.
			if r.Host != "" && !isLoopbackHost(r.Host) {
				writeErr(w, http.StatusForbidden, errors.New("forbidden host"))
				return
			}
		}

		if !strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("X-Frame-Options", "DENY")
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'")
			if !trusted && s.opts.DashboardToken != "" && r.Method == http.MethodGet {
				if tok := r.URL.Query().Get("token"); tok != "" && tokensEqual(tok, s.opts.DashboardToken) {
					http.SetCookie(w, &http.Cookie{
						Name:     sessionCookieName,
						Value:    s.opts.DashboardToken,
						Path:     "/",
						HttpOnly: true,
						SameSite: http.SameSiteStrictMode,
					})
					q := r.URL.Query()
					q.Del("token")
					cleanPath := path.Clean("/" + strings.ReplaceAll(r.URL.Path, "\\", "/"))
					if !strings.HasPrefix(cleanPath, "/") || strings.HasPrefix(cleanPath, "//") {
						cleanPath = "/"
					}
					if encoded := q.Encode(); encoded != "" {
						cleanPath += "?" + encoded
					}
					http.Redirect(w, r, cleanPath, http.StatusSeeOther)
					return
				}
			}
			next.ServeHTTP(w, r)
			return
		}

		if !trusted {
			// 2. Cross-origin / same-site CSRF defense.
			sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
			if sfs != "" && sfs != "same-origin" && sfs != "none" {
				writeErr(w, http.StatusForbidden, errors.New("cross-site or same-site requests are forbidden"))
				return
			}
			if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
				if !isAllowedOrigin(origin, r.Host, s.getDaemonOrigin()) {
					writeErr(w, http.StatusForbidden, errors.New("forbidden origin"))
					return
				}
			}

			// 3. Per-launch dashboard token enforcement over TCP.
			if s.opts.DashboardToken != "" && r.URL.Path != "/api/health" {
				if !s.hasValidToken(r) {
					writeErr(w, http.StatusUnauthorized, errors.New("unauthorized"))
					return
				}
			}
		}

		// 4. Enforce JSON content type on mutating requests so simple cross-site forms/fetch cannot trigger actions.
		switch r.Method {
		case http.MethodPost, http.MethodPatch, http.MethodPut:
			ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
			if !strings.HasPrefix(ct, "application/json") {
				writeErr(w, http.StatusUnsupportedMediaType, errors.New("Content-Type must be application/json"))
				return
			}
		case http.MethodDelete:
			if r.ContentLength != 0 {
				ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
				if !strings.HasPrefix(ct, "application/json") {
					writeErr(w, http.StatusUnsupportedMediaType, errors.New("Content-Type must be application/json"))
					return
				}
			}
		}

		next.ServeHTTP(w, r)
	})
}

func (s *Server) hasValidToken(r *http.Request) bool {
	if s.opts.DashboardToken == "" {
		return false
	}
	if c, err := r.Cookie(sessionCookieName); err == nil && tokensEqual(c.Value, s.opts.DashboardToken) {
		return true
	}
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		if tokensEqual(strings.TrimSpace(auth[7:]), s.opts.DashboardToken) {
			return true
		}
	}
	if tok := strings.TrimSpace(r.Header.Get("X-PA-Token")); tok != "" && tokensEqual(tok, s.opts.DashboardToken) {
		return true
	}
	return false
}

func tokensEqual(a, b string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func isLoopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func normalizeOriginAuthority(hostport string) string {
	hostport = strings.TrimSpace(strings.ToLower(hostport))
	h, p, err := net.SplitHostPort(hostport)
	if err != nil {
		return strings.Trim(hostport, "[]") + ":80"
	}
	return net.JoinHostPort(strings.Trim(h, "[]"), p)
}

func isAllowedOrigin(origin, reqHost, daemonOrigin string) bool {
	if strings.EqualFold(origin, "null") {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "http" || u.Host == "" || u.User != nil {
		return false
	}
	if !isLoopbackHost(u.Host) {
		return false
	}
	originAuth := normalizeOriginAuthority(u.Host)
	if daemonOrigin != "" {
		du, derr := url.Parse(daemonOrigin)
		if derr != nil || du.Scheme != "http" || du.Host == "" {
			return false
		}
		if originAuth != normalizeOriginAuthority(du.Host) {
			return false
		}
	}
	if reqHost != "" {
		if originAuth != normalizeOriginAuthority(reqHost) {
			return false
		}
	}
	return daemonOrigin != "" || reqHost != ""
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /api/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/state", s.handleState)
	s.mux.HandleFunc("GET /api/events", s.handleEvents)
	s.mux.HandleFunc("POST /api/projects/claim", s.handleClaim)
	s.mux.HandleFunc("POST /api/projects/claim-v2", s.handleClaimV2)
	s.mux.HandleFunc("POST /api/projects/stop", s.handleStopByBody)
	s.mux.HandleFunc("POST /api/projects/release", s.handleReleaseByBody)
	s.mux.HandleFunc("POST /api/projects/{id}/stop", s.handleStopByID)
	s.mux.HandleFunc("POST /api/projects/{id}/release", s.handleReleaseByID)
	s.mux.HandleFunc("POST /api/projects/{id}/lock", s.handleLock)
	s.mux.HandleFunc("POST /api/projects/{id}/runs", s.handleRegisterRun)
	s.mux.HandleFunc("DELETE /api/projects/{id}/runs/{runId}", s.handleUnregisterRun)
	s.mux.HandleFunc("GET /api/ports/{port}", s.handleInspectPort)
	s.mux.HandleFunc("POST /api/ports/{port}/adopt", s.handleAdoptPort)
	s.mux.HandleFunc("POST /api/ports/{port}/kill", s.handleKillPort)
	s.mux.HandleFunc("POST /api/guard/check", s.handleGuardCheck)
	s.mux.HandleFunc("POST /api/guard/fail-open", s.handleGuardFailOpen)
	s.mux.HandleFunc("GET /api/agents/status", s.handleAgentsStatus)
	s.mux.HandleFunc("POST /api/web/enable", s.handleWebEnable)
	s.mux.HandleFunc("POST /api/daemon/shutdown", s.handleDaemonShutdown)
	s.mux.HandleFunc("GET /api/config", s.handleGetConfig)
	s.mux.HandleFunc("PATCH /api/config", s.handlePatchConfig)
	s.mux.HandleFunc("GET /api/export", s.handleExport)
	s.mux.Handle("GET /", web.Handler())
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	health := s.broker.Health(r.Context())
	if !IsTrustedConn(r) && s.opts.DashboardToken != "" && !s.hasValidToken(r) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":           health.OK,
			"version":      health.Version,
			"activeCount":  health.ActiveCount,
			"warningCount": health.WarningCount,
			"leaseCount":   health.LeaseCount,
			"daemonPid":    health.DaemonPID,
		})
		return
	}
	writeJSON(w, http.StatusOK, health)
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	showSystem := r.URL.Query().Get("show_system") == "1" || r.URL.Query().Get("show_system") == "true"
	refresh := r.URL.Query().Get("refresh") == "1" || r.URL.Query().Get("refresh") == "true"
	snap, err := s.broker.Snapshot(r.Context(), showSystem, refresh)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if s.opts.AgentsStatusFn != nil {
		snap.Agents = s.opts.AgentsStatusFn()
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleAgentsStatus(w http.ResponseWriter, _ *http.Request) {
	if s.opts.AgentsStatusFn != nil {
		writeJSON(w, http.StatusOK, s.opts.AgentsStatusFn())
		return
	}
	st, err := installer.ClaudeStatus(installer.DefaultClaudeOptions())
	if err != nil {
		writeJSON(w, http.StatusOK, []model.AgentInstallStatus{})
		return
	}
	writeJSON(w, http.StatusOK, []model.AgentInstallStatus{{
		Agent:           st.Agent,
		Installed:       st.Installed,
		MCPConfigured:   st.MCPConfigured,
		HooksConfigured: st.HooksConfigured,
		BinaryPath:      st.BinaryPath,
		Details:         st.Details,
	}})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, errors.New("streaming unsupported"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch, unsub := s.broker.Subscribe()
	defer unsub()

	// Send initial connected event.
	fmt.Fprintf(w, "event: connected\ndata: {\"ok\":true}\n\n")
	flusher.Flush()

	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			fmt.Fprintf(w, ": ping\n\n")
			flusher.Flush()
		case ev, open := <-ch:
			if !open {
				return
			}
			b, err := json.Marshal(ev.Data)
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, string(b))
			flusher.Flush()
		}
	}
}

func (s *Server) handleClaim(w http.ResponseWriter, r *http.Request) {
	var req model.ClaimRequest
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	resp, err := s.broker.Claim(r.Context(), req)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, broker.ErrPoolExhausted) {
			status = http.StatusConflict
		}
		writeErr(w, status, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleClaimV2(w http.ResponseWriter, r *http.Request) {
	var req model.ClaimRequest
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	resp, err := s.broker.ClaimV2(r.Context(), req)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, broker.ErrPoolExhausted) {
			status = http.StatusConflict
		}
		writeErr(w, status, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleInspectPort(w http.ResponseWriter, r *http.Request) {
	port, err := parsePort(r.PathValue("port"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	resp, err := s.broker.InspectPort(r.Context(), port)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleStopByBody(w http.ResponseWriter, r *http.Request) {
	var req model.StopRequest
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	s.doStop(w, r, req)
}

func (s *Server) handleStopByID(w http.ResponseWriter, r *http.Request) {
	var req model.StopRequest
	if r.Body != nil {
		_ = readJSONOptional(r, &req)
	}
	req.LeaseID = r.PathValue("id")
	s.doStop(w, r, req)
}

func (s *Server) doStop(w http.ResponseWriter, r *http.Request, req model.StopRequest) {
	resp, err := s.broker.StopProject(r.Context(), req)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, broker.ErrLeaseNotFound) {
			status = http.StatusNotFound
		}
		writeErr(w, status, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleReleaseByBody(w http.ResponseWriter, r *http.Request) {
	var req model.ReleaseRequest
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	s.doRelease(w, r, req)
}

func (s *Server) handleReleaseByID(w http.ResponseWriter, r *http.Request) {
	var req model.ReleaseRequest
	if r.Body != nil {
		_ = readJSONOptional(r, &req)
	}
	req.LeaseID = r.PathValue("id")
	s.doRelease(w, r, req)
}

func (s *Server) doRelease(w http.ResponseWriter, r *http.Request, req model.ReleaseRequest) {
	resp, err := s.broker.ReleaseProject(r.Context(), req)
	if err != nil {
		status := http.StatusBadRequest
		switch {
		case errors.Is(err, broker.ErrLeaseNotFound):
			status = http.StatusNotFound
		case errors.Is(err, broker.ErrLeaseLocked), errors.Is(err, broker.ErrLeaseHasLive):
			status = http.StatusConflict
		}
		writeErr(w, status, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleLock(w http.ResponseWriter, r *http.Request) {
	var req model.LockRequest
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	lease, err := s.broker.SetLocked(r.PathValue("id"), req.Locked)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, broker.ErrLeaseNotFound) {
			status = http.StatusNotFound
		}
		writeErr(w, status, err)
		return
	}
	writeJSON(w, http.StatusOK, lease)
}

func (s *Server) handleRegisterRun(w http.ResponseWriter, r *http.Request) {
	var run model.ManagedRun
	if err := readJSON(r, &run); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	run.LeaseID = r.PathValue("id")
	if err := s.broker.RegisterRun(run); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": run.ID})
}

func (s *Server) handleUnregisterRun(w http.ResponseWriter, r *http.Request) {
	runID := strings.TrimSpace(r.PathValue("runId"))
	if runID == "" {
		writeErr(w, http.StatusBadRequest, errors.New("runId is required"))
		return
	}
	if err := s.broker.UnregisterRun(runID); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdoptPort(w http.ResponseWriter, r *http.Request) {
	port, err := parsePort(r.PathValue("port"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	var req model.AdoptRequest
	_ = readJSONOptional(r, &req)
	resp, err := s.broker.AdoptPort(r.Context(), port, req)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, broker.ErrPortNotLive) {
			status = http.StatusNotFound
		}
		writeErr(w, status, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleKillPort(w http.ResponseWriter, r *http.Request) {
	port, err := parsePort(r.PathValue("port"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	var req model.KillRequest
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := s.broker.KillPort(r.Context(), port, req); err != nil {
		status := http.StatusBadRequest
		switch {
		case errors.Is(err, broker.ErrPortNotLive):
			status = http.StatusNotFound
		case errors.Is(err, broker.ErrPIDMismatch):
			status = http.StatusConflict
		}
		writeErr(w, status, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "port": port, "pid": req.PID})
}

func (s *Server) handleGuardCheck(w http.ResponseWriter, r *http.Request) {
	var req model.GuardCheckRequest
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	resp, err := guard.Evaluate(r.Context(), s.broker, req)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleGuardFailOpen(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AgentName string `json:"agentName"`
		Command   string `json:"command"`
		Reason    string `json:"reason"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	s.broker.RecordGuardFailOpen(req.AgentName, req.Command, req.Reason)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleWebEnable(w http.ResponseWriter, r *http.Request) {
	if !IsTrustedConn(r) {
		writeErr(w, http.StatusForbidden, errors.New("web enable requires trusted local socket"))
		return
	}
	if s.opts.EnableWebFn == nil {
		writeErr(w, http.StatusNotImplemented, errors.New("web dashboard listener is not configured"))
		return
	}
	if r.Body != nil {
		_ = readJSONOptional(r, &struct{}{})
	}
	urlStr, addr, err := s.opts.EnableWebFn(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"url":  urlStr,
		"addr": addr,
	})
}

func (s *Server) handleDaemonShutdown(w http.ResponseWriter, r *http.Request) {
	if !IsTrustedConn(r) && !s.hasValidToken(r) {
		writeErr(w, http.StatusUnauthorized, errors.New("shutdown requires trusted socket or valid token"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	if s.opts.ShutdownFn != nil {
		go s.opts.ShutdownFn()
	}
}

func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.broker.Store().GetConfig()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, cfg)
}

func (s *Server) handlePatchConfig(w http.ResponseWriter, r *http.Request) {
	var patch model.ConfigPatch
	if err := readJSON(r, &patch); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	cfg, err := s.broker.UpdateConfig(patch)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, cfg)
}

func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	data, err := s.broker.Store().ExportJSON()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func parsePort(raw string) (int, error) {
	p, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("invalid port %q", raw)
	}
	return p, nil
}

func readJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	return dec.Decode(dst)
}

func readJSONOptional(r *http.Request, dst any) error {
	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || len(strings.TrimSpace(string(body))) == 0 {
		return nil
	}
	return json.Unmarshal(body, dst)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}
