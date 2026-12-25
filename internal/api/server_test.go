package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EricBintner/PortAuthority/internal/broker"
	"github.com/EricBintner/PortAuthority/internal/model"
	"github.com/EricBintner/PortAuthority/internal/store"
)

type fakeScanner struct{}

func (fakeScanner) Scan(ctx context.Context) ([]model.LiveListener, error) {
	return []model.LiveListener{}, nil
}

func TestAPILifecycleAndSSE(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "demo-app")
	_ = os.MkdirAll(filepath.Join(repo, ".git"), 0o755)

	st, err := store.Open(filepath.Join(root, "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	b := broker.New(st, fakeScanner{})
	srv := httptest.NewServer(NewServer(b).Handler())
	defer srv.Close()

	// Subscribe SSE stream in background.
	sseCtx, sseCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, srv.URL+"/api/events", nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("SSE connect: %v", err)
	}
	defer sseResp.Body.Close()
	sseLines := make(chan string, 32)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		for sc.Scan() {
			sseLines <- sc.Text()
		}
	}()

	// Claim project via API.
	claimBody, _ := json.Marshal(model.ClaimRequest{ProjectPath: repo, Services: []string{"web", "api"}})
	resp, err := http.Post(srv.URL+"/api/projects/claim", "application/json", bytes.NewReader(claimBody))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("claim failed: err=%v status=%v", err, resp)
	}
	var claim model.ClaimResponse
	if err := json.NewDecoder(resp.Body).Decode(&claim); err != nil {
		t.Fatalf("decode claim: %v", err)
	}
	resp.Body.Close()
	if claim.RangeStart != 4100 || claim.Slots["web"] != 4100 {
		t.Fatalf("unexpected claim: %+v", claim)
	}

	// Verify SSE delivered handshake_event.
	gotHandshake := false
	deadline := time.After(2 * time.Second)
loop:
	for {
		select {
		case line := <-sseLines:
			if strings.Contains(line, "event: handshake_event") {
				gotHandshake = true
				break loop
			}
		case <-deadline:
			break loop
		}
	}
	if !gotHandshake {
		t.Fatalf("expected SSE handshake_event after claim")
	}

	// Inspect port 4100.
	iResp, err := http.Get(srv.URL + "/api/ports/4100")
	if err != nil || iResp.StatusCode != 200 {
		t.Fatalf("inspect failed: %v", err)
	}
	var insp model.InspectResponse
	_ = json.NewDecoder(iResp.Body).Decode(&insp)
	iResp.Body.Close()
	if insp.Status != "reserved" || insp.Owner == nil || insp.Owner.LeaseID != claim.LeaseID {
		t.Fatalf("unexpected inspect: %+v", insp)
	}

	// State endpoint.
	sResp, err := http.Get(srv.URL + "/api/state")
	if err != nil || sResp.StatusCode != 200 {
		t.Fatalf("state failed: %v", err)
	}
	var snap model.StateSnapshot
	_ = json.NewDecoder(sResp.Body).Decode(&snap)
	sResp.Body.Close()
	if len(snap.IdleProjects) != 1 {
		t.Fatalf("expected 1 idle project, got %d", len(snap.IdleProjects))
	}

	// Release project.
	relResp, err := http.Post(srv.URL+"/api/projects/"+claim.LeaseID+"/release", "application/json", bytes.NewReader([]byte(`{}`)))
	if err != nil || relResp.StatusCode != 200 {
		t.Fatalf("release failed: err=%v status=%v", err, relResp)
	}
	relResp.Body.Close()
}

func TestAPISecurityMiddleware(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "sec-app")
	_ = os.MkdirAll(filepath.Join(repo, ".git"), 0o755)

	st, err := store.Open(filepath.Join(root, "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	b := broker.New(st, fakeScanner{})
	srv := httptest.NewServer(NewServer(b).Handler())
	defer srv.Close()

	claimBody, _ := json.Marshal(model.ClaimRequest{ProjectPath: repo, Services: []string{"web"}})

	// 1. Cross-origin Origin rejected on claim and kill.
	for _, path := range []string{"/api/projects/claim", "/api/ports/4100/kill"} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+path, bytes.NewReader(claimBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://evil.example")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s request failed: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for cross-origin POST %s, got %d", path, resp.StatusCode)
		}
	}

	// 2. Wrong-port loopback Origin rejected.
	wrongPortReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/projects/claim", bytes.NewReader(claimBody))
	wrongPortReq.Header.Set("Content-Type", "application/json")
	wrongPortReq.Header.Set("Origin", "http://127.0.0.1:3000")
	wrongPortResp, err := http.DefaultClient.Do(wrongPortReq)
	if err != nil {
		t.Fatalf("wrong-port origin request failed: %v", err)
	}
	wrongPortResp.Body.Close()
	if wrongPortResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for wrong-port loopback Origin, got %d", wrongPortResp.StatusCode)
	}

	// 3. Sec-Fetch-Site: same-site rejected.
	sameSiteReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/state", nil)
	sameSiteReq.Header.Set("Sec-Fetch-Site", "same-site")
	sameSiteResp, err := http.DefaultClient.Do(sameSiteReq)
	if err != nil {
		t.Fatalf("same-site request failed: %v", err)
	}
	sameSiteResp.Body.Close()
	if sameSiteResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for Sec-Fetch-Site: same-site, got %d", sameSiteResp.StatusCode)
	}

	// 4. DNS-rebinding Host rejected.
	rebindReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/state", nil)
	rebindReq.Host = "evil.rebind.attacker.com:4040"
	rebindResp, err := http.DefaultClient.Do(rebindReq)
	if err != nil {
		t.Fatalf("rebind request failed: %v", err)
	}
	rebindResp.Body.Close()
	if rebindResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for DNS-rebinding Host, got %d", rebindResp.StatusCode)
	}

	// 5. Non-JSON Content-Type rejected on mutating requests.
	plainReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/projects/claim", bytes.NewReader(claimBody))
	plainReq.Header.Set("Content-Type", "text/plain")
	plainResp, err := http.DefaultClient.Do(plainReq)
	if err != nil {
		t.Fatalf("plain request failed: %v", err)
	}
	plainResp.Body.Close()
	if plainResp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for text/plain POST, got %d", plainResp.StatusCode)
	}

	// 6. Legitimate CLI request (no Origin) succeeds.
	cliReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/projects/claim", bytes.NewReader(claimBody))
	cliReq.Header.Set("Content-Type", "application/json")
	cliResp, err := http.DefaultClient.Do(cliReq)
	if err != nil {
		t.Fatalf("cli request failed: %v", err)
	}
	cliResp.Body.Close()
	if cliResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for CLI claim, got %d", cliResp.StatusCode)
	}

	// 7. Same-origin loopback UI request succeeds.
	uiReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/projects/claim", bytes.NewReader(claimBody))
	uiReq.Header.Set("Content-Type", "application/json")
	uiReq.Header.Set("Origin", srv.URL)
	uiReq.Header.Set("Sec-Fetch-Site", "same-origin")
	uiResp, err := http.DefaultClient.Do(uiReq)
	if err != nil {
		t.Fatalf("ui request failed: %v", err)
	}
	uiResp.Body.Close()
	if uiResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for same-origin loopback UI claim, got %d", uiResp.StatusCode)
	}
}

func TestAPITokenAuthAndTrustedConn(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "tok-app")
	_ = os.MkdirAll(filepath.Join(repo, ".git"), 0o755)

	st, err := store.Open(filepath.Join(root, "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	b := broker.New(st, fakeScanner{})

	const token = "deadbeefcafebabe0123456789abcdef"
	var shutdownCalled atomic.Bool
	agentsFn := func() []model.AgentInstallStatus {
		return []model.AgentInstallStatus{{
			Agent:           "claude-code",
			Installed:       true,
			MCPConfigured:   true,
			HooksConfigured: true,
			Details:         "MCP server and hooks configured",
		}}
	}

	var srv *httptest.Server
	apiSrv := NewServerWithOptions(b, ServerOptions{
		DashboardToken: token,
		ShutdownFn:     func() { shutdownCalled.Store(true) },
		AgentsStatusFn: agentsFn,
	})
	srv = httptest.NewServer(apiSrv.Handler())
	defer srv.Close()

	// 1. Unauthenticated TCP GET /api/state returns 401.
	stateResp, err := http.Get(srv.URL + "/api/state")
	if err != nil {
		t.Fatalf("GET /api/state: %v", err)
	}
	stateResp.Body.Close()
	if stateResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated /api/state, got %d", stateResp.StatusCode)
	}

	// 2. Unauthenticated TCP GET /api/health returns 200 with omitted storePath and uptimeSeconds.
	healthResp, err := http.Get(srv.URL + "/api/health")
	if err != nil {
		t.Fatalf("GET /api/health: %v", err)
	}
	var rawHealth map[string]any
	if err := json.NewDecoder(healthResp.Body).Decode(&rawHealth); err != nil {
		t.Fatalf("decode health: %v", err)
	}
	healthResp.Body.Close()
	if healthResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for /api/health, got %d", healthResp.StatusCode)
	}
	if sp, exists := rawHealth["storePath"]; exists && sp != "" {
		t.Fatalf("expected storePath omitted for unauthenticated /api/health, got %v", rawHealth)
	}
	if _, exists := rawHealth["uptimeSeconds"]; exists {
		t.Fatalf("expected uptimeSeconds omitted for unauthenticated /api/health, got %v", rawHealth)
	}

	// 3. GET /?token=<valid> sets HttpOnly SameSite=Strict pa_session cookie and redirects (303) to strip token.
	noRedirect := &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	rootResp, err := noRedirect.Get(srv.URL + "/?token=" + token)
	if err != nil {
		t.Fatalf("GET /?token=: %v", err)
	}
	rootResp.Body.Close()
	if rootResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("expected 303 redirect on GET /?token=<valid>, got %d", rootResp.StatusCode)
	}
	if loc := rootResp.Header.Get("Location"); loc != "/" {
		t.Fatalf("expected Location '/', got %q", loc)
	}
	var sessCookie *http.Cookie
	for _, c := range rootResp.Cookies() {
		if c.Name == "pa_session" {
			sessCookie = c
		}
	}
	if sessCookie == nil {
		t.Fatalf("expected pa_session cookie on GET /?token=<valid>")
	}
	if !sessCookie.HttpOnly || sessCookie.SameSite != http.SameSiteStrictMode || sessCookie.Path != "/" {
		t.Fatalf("unexpected cookie attributes: %+v", sessCookie)
	}

	// Verify static dashboard security headers, preserved non-token query params, non-loopback Host block, and no open redirect.
	for name, want := range map[string]string{
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		"Referrer-Policy":         "no-referrer",
		"Content-Security-Policy": "default-src 'self'; frame-ancestors 'none'",
	} {
		if got := rootResp.Header.Get(name); got != want {
			t.Fatalf("expected header %s=%q on static response, got %q", name, want, got)
		}
	}
	paramResp, err := noRedirect.Get(srv.URL + "/?token=" + token + "&surface=popover")
	if err != nil {
		t.Fatalf("GET /?token=&surface=popover: %v", err)
	}
	paramResp.Body.Close()
	if paramResp.StatusCode != http.StatusSeeOther || paramResp.Header.Get("Location") != "/?surface=popover" {
		t.Fatalf("expected 303 to '/?surface=popover', got %d Location=%q", paramResp.StatusCode, paramResp.Header.Get("Location"))
	}
	staticRebindReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/", nil)
	staticRebindReq.Host = "evil.rebind.attacker.com:4040"
	staticRebindResp, err := noRedirect.Do(staticRebindReq)
	if err != nil {
		t.Fatalf("static rebind request: %v", err)
	}
	staticRebindResp.Body.Close()
	if staticRebindResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for DNS-rebinding Host on '/', got %d", staticRebindResp.StatusCode)
	}
	openRedirRec := httptest.NewRecorder()
	openRedirReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:4040//evil.example/?token="+token, nil)
	openRedirReq.Host = "127.0.0.1:4040"
	apiSrv.Handler().ServeHTTP(openRedirRec, openRedirReq)
	if openRedirRec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 for '//evil.example/?token=', got %d", openRedirRec.Code)
	}
	if loc := openRedirRec.Header().Get("Location"); strings.HasPrefix(loc, "//") || strings.Contains(loc, "evil.example") && !strings.HasPrefix(loc, "/evil.example") {
		t.Fatalf("unexpected open redirect Location=%q", loc)
	}

	// 4. Subsequent GET /api/state with pa_session cookie returns 200 and includes Agents.
	authReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/state", nil)
	authReq.AddCookie(sessCookie)
	authResp, err := http.DefaultClient.Do(authReq)
	if err != nil {
		t.Fatalf("authenticated GET /api/state: %v", err)
	}
	var snap model.StateSnapshot
	if err := json.NewDecoder(authResp.Body).Decode(&snap); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	authResp.Body.Close()
	if authResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for cookie-authenticated /api/state, got %d", authResp.StatusCode)
	}
	if len(snap.Agents) != 1 || snap.Agents[0].Agent != "claude-code" {
		t.Fatalf("expected Agents populated from AgentsStatusFn, got %+v", snap.Agents)
	}

	// 5. Bearer and X-PA-Token headers also work.
	bearerReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/agents/status", nil)
	bearerReq.Header.Set("Authorization", "Bearer "+token)
	bearerResp, err := http.DefaultClient.Do(bearerReq)
	if err != nil {
		t.Fatalf("bearer GET /api/agents/status: %v", err)
	}
	bearerResp.Body.Close()
	if bearerResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for Bearer auth, got %d", bearerResp.StatusCode)
	}

	xpaReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/agents/status", nil)
	xpaReq.Header.Set("X-PA-Token", token)
	xpaResp, err := http.DefaultClient.Do(xpaReq)
	if err != nil {
		t.Fatalf("X-PA-Token GET /api/agents/status: %v", err)
	}
	xpaResp.Body.Close()
	if xpaResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for X-PA-Token auth, got %d", xpaResp.StatusCode)
	}

	// 6. Trusted Unix-socket context bypasses token, origin, and Sec-Fetch-Site checks.
	rec := httptest.NewRecorder()
	trustedReq := httptest.NewRequest(http.MethodGet, "http://localhost/api/state", nil)
	trustedReq.Header.Set("Origin", "http://127.0.0.1:3000")
	trustedReq.Header.Set("Sec-Fetch-Site", "same-site")
	trustedReq = trustedReq.WithContext(WithTrustedConn(trustedReq.Context(), true))
	apiSrv.Handler().ServeHTTP(rec, trustedReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for trusted conn bypassing checks, got %d: %s", rec.Code, rec.Body.String())
	}

	// 7. POST /api/projects/claim-v2, register+DELETE run, guard fail-open, and NO install route.
	claimBody, _ := json.Marshal(model.ClaimRequest{ProjectPath: repo, Services: []string{"web", "api"}, Actor: "agent", AgentName: "test-agent"})
	claimRec := httptest.NewRecorder()
	claimReq := httptest.NewRequest(http.MethodPost, "http://localhost/api/projects/claim-v2", bytes.NewReader(claimBody))
	claimReq.Header.Set("Content-Type", "application/json")
	claimReq = claimReq.WithContext(WithTrustedConn(claimReq.Context(), true))
	apiSrv.Handler().ServeHTTP(claimRec, claimReq)
	if claimRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for claim-v2, got %d: %s", claimRec.Code, claimRec.Body.String())
	}
	var c2 model.ClaimV2Response
	if err := json.Unmarshal(claimRec.Body.Bytes(), &c2); err != nil {
		t.Fatalf("decode claim-v2: %v", err)
	}
	if c2.LeaseID == "" || len(c2.Ports) != 2 || c2.Note == "" {
		t.Fatalf("unexpected claim-v2 response: %+v", c2)
	}

	// Register run then DELETE /api/projects/{id}/runs/{runId}.
	runBody, _ := json.Marshal(model.ManagedRun{ID: "run-abc123", SlotName: "web", Port: c2.Ports["web"].Port, PID: os.Getpid(), PGID: os.Getpid()})
	regRec := httptest.NewRecorder()
	regReq := httptest.NewRequest(http.MethodPost, "http://localhost/api/projects/"+c2.LeaseID+"/runs", bytes.NewReader(runBody))
	regReq.Header.Set("Content-Type", "application/json")
	regReq = regReq.WithContext(WithTrustedConn(regReq.Context(), true))
	apiSrv.Handler().ServeHTTP(regRec, regReq)
	if regRec.Code != http.StatusOK {
		t.Fatalf("register run failed: %d %s", regRec.Code, regRec.Body.String())
	}

	runsBefore, _ := st.ListRuns(c2.LeaseID)
	if len(runsBefore) != 1 {
		t.Fatalf("expected 1 registered run, got %d", len(runsBefore))
	}

	delRec := httptest.NewRecorder()
	delReq := httptest.NewRequest(http.MethodDelete, "http://localhost/api/projects/"+c2.LeaseID+"/runs/run-abc123", nil)
	delReq = delReq.WithContext(WithTrustedConn(delReq.Context(), true))
	apiSrv.Handler().ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE run failed: %d %s", delRec.Code, delRec.Body.String())
	}

	runsAfter, _ := st.ListRuns(c2.LeaseID)
	if len(runsAfter) != 0 {
		t.Fatalf("expected 0 runs after DELETE, got %d", len(runsAfter))
	}

	// POST /api/guard/fail-open records GUARD_FAIL_OPEN event.
	foBody := `{"agentName":"claude-code","command":"kill -9 1234","reason":"timeout"}`
	foRec := httptest.NewRecorder()
	foReq := httptest.NewRequest(http.MethodPost, "http://localhost/api/guard/fail-open", strings.NewReader(foBody))
	foReq.Header.Set("Content-Type", "application/json")
	foReq = foReq.WithContext(WithTrustedConn(foReq.Context(), true))
	apiSrv.Handler().ServeHTTP(foRec, foReq)
	if foRec.Code != http.StatusOK {
		t.Fatalf("guard/fail-open failed: %d %s", foRec.Code, foRec.Body.String())
	}
	evs, _ := st.ListEvents(10)
	foundFO := false
	for _, ev := range evs {
		if ev.Kind == model.EventGuardFailOpen {
			foundFO = true
			break
		}
	}
	if !foundFO {
		t.Fatalf("expected GUARD_FAIL_OPEN event recorded, got %+v", evs)
	}

	// Confirm NO /api/agents/install route exists (404 or 405).
	instRec := httptest.NewRecorder()
	instReq := httptest.NewRequest(http.MethodPost, "http://localhost/api/agents/install", strings.NewReader(`{}`))
	instReq.Header.Set("Content-Type", "application/json")
	instReq = instReq.WithContext(WithTrustedConn(instReq.Context(), true))
	apiSrv.Handler().ServeHTTP(instRec, instReq)
	if instRec.Code != http.StatusNotFound && instRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 404/405 for /api/agents/install, got %d", instRec.Code)
	}

	// Shutdown via trusted conn calls ShutdownFn asynchronously.
	shRec := httptest.NewRecorder()
	shReq := httptest.NewRequest(http.MethodPost, "http://localhost/api/daemon/shutdown", strings.NewReader(`{}`))
	shReq.Header.Set("Content-Type", "application/json")
	shReq = shReq.WithContext(WithTrustedConn(shReq.Context(), true))
	apiSrv.Handler().ServeHTTP(shRec, shReq)
	if shRec.Code != http.StatusOK {
		t.Fatalf("shutdown failed: %d %s", shRec.Code, shRec.Body.String())
	}
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) && !shutdownCalled.Load() {
		time.Sleep(10 * time.Millisecond)
	}
	if !shutdownCalled.Load() {
		t.Fatalf("expected ShutdownFn to be invoked")
	}
}

func TestWebEnableAndDynamicOrigin(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	b := broker.New(st, fakeScanner{})

	const token = "web-enable-test-token"
	var calls atomic.Int32
	apiSrv := NewServerWithOptions(b, ServerOptions{
		DashboardToken: token,
		DaemonOrigin:   "http://127.0.0.1:4040",
		EnableWebFn: func(_ context.Context) (string, string, error) {
			calls.Add(1)
			return "http://127.0.0.1:54321/?token=" + token, "127.0.0.1:54321", nil
		},
	})
	srv := httptest.NewServer(apiSrv.Handler())
	defer srv.Close()

	// 1. Over TCP (even with valid token), POST /api/web/enable MUST return 403.
	tcpReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/web/enable", nil)
	tcpReq.Header.Set("Content-Type", "application/json")
	tcpReq.Header.Set("X-PA-Token", token)
	tcpResp, err := http.DefaultClient.Do(tcpReq)
	if err != nil {
		t.Fatalf("TCP POST /api/web/enable: %v", err)
	}
	tcpResp.Body.Close()
	if tcpResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for TCP /api/web/enable, got %d", tcpResp.StatusCode)
	}
	if calls.Load() != 0 {
		t.Fatalf("EnableWebFn must not run on untrusted TCP request")
	}

	// 2. Over trusted UDS with Content-Type: application/json and empty body -> 200 OK.
	rec := httptest.NewRecorder()
	udsReq := httptest.NewRequest(http.MethodPost, "http://localhost/api/web/enable", nil)
	udsReq.Header.Set("Content-Type", "application/json")
	udsReq = udsReq.WithContext(WithTrustedConn(udsReq.Context(), true))
	apiSrv.Handler().ServeHTTP(rec, udsReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for trusted /api/web/enable, got %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK   bool   `json:"ok"`
		URL  string `json:"url"`
		Addr string `json:"addr"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !out.OK || out.Addr != "127.0.0.1:54321" || out.URL != "http://127.0.0.1:54321/?token="+token {
		t.Fatalf("unexpected /api/web/enable response: %+v", out)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 EnableWebFn call, got %d", calls.Load())
	}

	// 3. Dynamic SetDaemonOrigin allows new ephemeral port origin and rejects old/wrong port.
	apiSrv.SetDaemonOrigin("http://127.0.0.1:54321")

	okRec := httptest.NewRecorder()
	okReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:54321/api/state", nil)
	okReq.Host = "127.0.0.1:54321"
	okReq.Header.Set("Origin", "http://127.0.0.1:54321")
	okReq.Header.Set("X-PA-Token", token)
	apiSrv.Handler().ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for dynamically allowed origin, got %d: %s", okRec.Code, okRec.Body.String())
	}

	badRec := httptest.NewRecorder()
	badReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:54321/api/state", nil)
	badReq.Host = "127.0.0.1:54321"
	badReq.Header.Set("Origin", "http://127.0.0.1:4040")
	badReq.Header.Set("X-PA-Token", token)
	apiSrv.Handler().ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for wrong-port origin after SetDaemonOrigin, got %d", badRec.Code)
	}
}
