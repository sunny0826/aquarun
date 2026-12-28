package aquarun

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func startTestUIServer(t *testing.T, mgr *RunnerManager, opts RunnerUIOptions) *RunnerUIServer {
	t.Helper()
	opts.Manager = mgr
	if opts.RefreshSeconds == 0 {
		opts.RefreshSeconds = 3
	}
	srv, err := StartRunnerUIServer(opts)
	if err != nil {
		t.Fatalf("StartRunnerUIServer: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
	})
	return srv
}

func uiNoRedirectClient() *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func uiRequest(t *testing.T, srv *RunnerUIServer, method, path string, body any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, srv.URL+path, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := uiNoRedirectClient().Do(req)
	if err != nil {
		t.Fatalf("request %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response %s %s: %v", method, path, err)
	}
	return resp, raw
}

func uiAuthHeaders(srv *RunnerUIServer) map[string]string {
	return map[string]string{"X-Aquarun-Token": srv.SessionToken}
}

func uiWriteHeaders(srv *RunnerUIServer) map[string]string {
	return map[string]string{
		"X-Aquarun-Token": srv.SessionToken,
		"X-Aquarun-CSRF":  srv.CSRFToken,
		"Origin":          srv.URL,
	}
}

func uiExpectStatus(t *testing.T, resp *http.Response, raw []byte, want int) {
	t.Helper()
	if resp.StatusCode != want {
		t.Fatalf("status=%d want=%d body=%s", resp.StatusCode, want, string(raw))
	}
}

func uiDecode(t *testing.T, raw []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(raw, dst); err != nil {
		t.Fatalf("decode JSON: %v body=%s", err, string(raw))
	}
}

func uiSeedReadyRunner(t *testing.T, host *fakeRunnerHost, home, id string) string {
	t.Helper()
	dir := RunnerInstallDir(home, id)
	seedFakeRunner(t, host, home, RunnerRecord{ID: id, Dir: dir, Mode: RunnerModeHost, User: host.user}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		dotRunner:   dotRunnerFixture(id, "https://github.com/acme/demo"),
	})
	return dir
}

func TestRunnerUIEmbeddedHTMLContract(t *testing.T) {
	size := len(runnerUIHTML)
	if size < 1024 {
		t.Fatalf("embedded runner.html too small: %d bytes", size)
	}
	if size > 40*1024 {
		t.Fatalf("embedded runner.html too large: %d bytes (want < 40 KB)", size)
	}
	html := string(runnerUIHTML)
	for _, want := range []string{"__AQUARUN_CSRF__", "textContent", "prefers-color-scheme:dark", "aquarun-csrf"} {
		if !strings.Contains(html, want) {
			t.Fatalf("embedded runner.html missing %q", want)
		}
	}
	for _, banned := range []string{`<script src="http`, `<link href="http`, "innerHTML", "https://cdn", "http://cdn", "\u00b7"} {
		if strings.Contains(html, banned) {
			t.Fatalf("embedded runner.html must stay offline, DOM-safe, and free of middle-dot separators, found %q", banned)
		}
	}
}

func TestRunnerUILoopbackAndHostValidation(t *testing.T) {
	home := "/Users/xd"
	host := newFakeHost(RunnerModeHost, "xd", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	srv := startTestUIServer(t, mgr, RunnerUIOptions{})

	if !strings.HasPrefix(srv.Addr, "127.0.0.1:") {
		t.Fatalf("server must bind loopback only, got addr %q", srv.Addr)
	}
	if srv.URL != "http://"+srv.Addr {
		t.Fatalf("unexpected URL %q for addr %q", srv.URL, srv.Addr)
	}
	if srv.TokenURL != srv.URL+"/?token="+srv.SessionToken {
		t.Fatalf("unexpected TokenURL %q", srv.TokenURL)
	}
	if len(srv.SessionToken) != 64 || len(srv.CSRFToken) != 64 {
		t.Fatalf("expected 32-byte hex tokens, got session=%d csrf=%d", len(srv.SessionToken), len(srv.CSRFToken))
	}
	if srv.SessionToken == srv.CSRFToken {
		t.Fatal("session and csrf tokens must differ")
	}

	for _, spoof := range []string{"evil.example", "localhost:" + strings.TrimPrefix(srv.Addr, "127.0.0.1:"), "10.0.0.1:8080"} {
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = spoof
		req.Header.Set("X-Aquarun-Token", srv.SessionToken)
		resp, err := uiNoRedirectClient().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		uiExpectStatus(t, resp, raw, http.StatusForbidden)
		var e runnerUIError
		uiDecode(t, raw, &e)
		if e.OK || !strings.Contains(e.Error, "host") {
			t.Fatalf("unexpected host rejection body: %s", string(raw))
		}
	}

	resp, raw := uiRequest(t, srv, http.MethodGet, "/", nil, uiAuthHeaders(srv))
	uiExpectStatus(t, resp, raw, http.StatusOK)
}

func TestRunnerUIUnauthenticatedRequests(t *testing.T) {
	home := "/Users/xd"
	host := newFakeHost(RunnerModeHost, "xd", 501, home)
	uiSeedReadyRunner(t, host, home, "alpha")
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	srv := startTestUIServer(t, mgr, RunnerUIOptions{})

	cases := []struct {
		method string
		path   string
		body   any
		hdrs   map[string]string
	}{
		{http.MethodGet, "/", nil, nil},
		{http.MethodGet, "/api/overview", nil, nil},
		{http.MethodGet, "/api/runners/alpha/logs", nil, nil},
		{http.MethodPost, "/api/runners/alpha/start", map[string]any{}, map[string]string{"X-Aquarun-CSRF": srv.CSRFToken, "Origin": srv.URL}},
		{http.MethodGet, "/api/overview", nil, map[string]string{"X-Aquarun-Token": "wrong-token"}},
		{http.MethodGet, "/", nil, map[string]string{"Cookie": "aquarun_ui_session=wrong"}},
	}
	for _, tc := range cases {
		resp, raw := uiRequest(t, srv, tc.method, tc.path, tc.body, tc.hdrs)
		uiExpectStatus(t, resp, raw, http.StatusUnauthorized)
		if !strings.Contains(string(raw), `"ok":false`) {
			t.Fatalf("expected JSON error body, got %s", string(raw))
		}
	}
	if len(host.bootstrapped) != 0 {
		t.Fatal("unauthenticated POST must not mutate host")
	}
}

func TestRunnerUITokenExchangeCookie(t *testing.T) {
	home := "/Users/xd"
	host := newFakeHost(RunnerModeHost, "xd", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	srv := startTestUIServer(t, mgr, RunnerUIOptions{})

	resp, err := uiNoRedirectClient().Get(srv.TokenURL)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	uiExpectStatus(t, resp, raw, http.StatusFound)
	if loc := resp.Header.Get("Location"); loc != "/" {
		t.Fatalf("token entry must redirect to / without token, got %q", loc)
	}
	cookies := resp.Header.Values("Set-Cookie")
	if len(cookies) == 0 {
		t.Fatal("expected Set-Cookie on token exchange")
	}
	cookie := cookies[0]
	for _, want := range []string{"aquarun_ui_session=" + srv.SessionToken, "Path=/", "HttpOnly", "SameSite=Strict"} {
		if !strings.Contains(cookie, want) {
			t.Fatalf("Set-Cookie %q missing %q", cookie, want)
		}
	}
	if strings.Contains(cookie, "Secure") {
		t.Fatalf("loopback cookie should remain usable over http: %q", cookie)
	}

	// Invalid token is rejected and never sets a cookie.
	badResp, badRaw := uiRequest(t, srv, http.MethodGet, "/?token=deadbeef", nil, nil)
	uiExpectStatus(t, badResp, badRaw, http.StatusUnauthorized)
	if len(badResp.Header.Values("Set-Cookie")) != 0 {
		t.Fatal("invalid token must not set cookie")
	}

	// A cookie-jar client can exchange the token once and then use the cookie.
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	jarClient := &http.Client{Timeout: 5 * time.Second, Jar: jar}
	res, err := jarClient.Get(srv.TokenURL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	uiExpectStatus(t, res, body, http.StatusOK)
	if !strings.Contains(string(body), srv.CSRFToken) {
		t.Fatal("cookie-authenticated index must receive CSRF token")
	}
	ovResp, err := jarClient.Get(srv.URL + "/api/overview")
	if err != nil {
		t.Fatal(err)
	}
	ovBody, _ := io.ReadAll(ovResp.Body)
	ovResp.Body.Close()
	uiExpectStatus(t, ovResp, ovBody, http.StatusOK)
}

func TestRunnerUIIndexHeadersAndCSRFInjection(t *testing.T) {
	home := "/Users/xd"
	host := newFakeHost(RunnerModeHost, "xd", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	srv := startTestUIServer(t, mgr, RunnerUIOptions{RefreshSeconds: 7})

	resp, raw := uiRequest(t, srv, http.MethodGet, "/", nil, uiAuthHeaders(srv))
	uiExpectStatus(t, resp, raw, http.StatusOK)
	html := string(raw)
	if !strings.Contains(html, `<meta name="aquarun-csrf" content="`+srv.CSRFToken+`">`) {
		t.Fatal("index HTML does not inject real CSRF token")
	}
	if strings.Contains(html, "__AQUARUN_CSRF__") || strings.Contains(html, "__AQUARUN_REFRESH__") {
		t.Fatal("index HTML still contains raw placeholders")
	}
	if !strings.Contains(html, `<meta name="aquarun-refresh" content="7">`) {
		t.Fatal("index HTML does not inject refresh interval")
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("unexpected Content-Type %q", ct)
	}
	assertUISecurityHeaders(t, resp)

	apiResp, apiRaw := uiRequest(t, srv, http.MethodGet, "/api/overview", nil, uiAuthHeaders(srv))
	uiExpectStatus(t, apiResp, apiRaw, http.StatusOK)
	assertUISecurityHeaders(t, apiResp)
	if ct := apiResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("unexpected API Content-Type %q", ct)
	}
}

func assertUISecurityHeaders(t *testing.T, resp *http.Response) {
	t.Helper()
	want := map[string]string{
		"Cache-Control":           "no-store",
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		"Content-Security-Policy": "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'",
	}
	for k, v := range want {
		if got := resp.Header.Get(k); got != v {
			t.Fatalf("header %s=%q want %q", k, got, v)
		}
	}
}

func TestRunnerUIWriteProtection(t *testing.T) {
	home := "/Users/xd"
	host := newFakeHost(RunnerModeHost, "xd", 501, home)
	uiSeedReadyRunner(t, host, home, "guard")
	uiSeedReadyRunner(t, host, home, "guard2")
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	srv := startTestUIServer(t, mgr, RunnerUIOptions{})

	startPath := "/api/runners/guard/start"
	noCSRF := map[string]string{"X-Aquarun-Token": srv.SessionToken, "Origin": srv.URL}
	resp, raw := uiRequest(t, srv, http.MethodPost, startPath, map[string]any{}, noCSRF)
	uiExpectStatus(t, resp, raw, http.StatusForbidden)

	wrongCSRF := map[string]string{"X-Aquarun-Token": srv.SessionToken, "Origin": srv.URL, "X-Aquarun-CSRF": "bogus"}
	resp, raw = uiRequest(t, srv, http.MethodPost, startPath, map[string]any{}, wrongCSRF)
	uiExpectStatus(t, resp, raw, http.StatusForbidden)

	badOrigin := map[string]string{"X-Aquarun-Token": srv.SessionToken, "Origin": "http://evil.example", "X-Aquarun-CSRF": srv.CSRFToken}
	resp, raw = uiRequest(t, srv, http.MethodPost, startPath, map[string]any{}, badOrigin)
	uiExpectStatus(t, resp, raw, http.StatusForbidden)
	if len(host.bootstrapped) != 0 {
		t.Fatal("rejected writes must not mutate host")
	}

	resp, raw = uiRequest(t, srv, http.MethodPost, startPath, map[string]any{}, uiWriteHeaders(srv))
	uiExpectStatus(t, resp, raw, http.StatusOK)
	var rec RunnerReceipt
	uiDecode(t, raw, &rec)
	if !rec.OK || rec.Actor != "ui" {
		t.Fatalf("expected OK ui receipt, got %+v", rec)
	}

	// Empty Origin is accepted when the CSRF header is valid.
	noOrigin := map[string]string{"X-Aquarun-Token": srv.SessionToken, "X-Aquarun-CSRF": srv.CSRFToken}
	resp, raw = uiRequest(t, srv, http.MethodPost, "/api/runners/guard2/start", map[string]any{}, noOrigin)
	uiExpectStatus(t, resp, raw, http.StatusOK)

	// GET routes reject wrong methods.
	resp, raw = uiRequest(t, srv, http.MethodPost, "/api/overview", map[string]any{}, uiWriteHeaders(srv))
	uiExpectStatus(t, resp, raw, http.StatusMethodNotAllowed)
	resp, raw = uiRequest(t, srv, http.MethodGet, startPath, nil, uiAuthHeaders(srv))
	uiExpectStatus(t, resp, raw, http.StatusMethodNotAllowed)
}

func TestRunnerUIReadOnlyMode(t *testing.T) {
	home := "/Users/xd"
	host := newFakeHost(RunnerModeHost, "xd", 501, home)
	dir := uiSeedReadyRunner(t, host, home, "ro-run")
	logDir := filepath.Join(dir, "_diag")
	host.files[filepath.Join(logDir, "aquarun-launchd.log")] = []byte("diag line\n")
	host.files[filepath.Join(logDir, "Runner_20260102-000000-utc.log")] = []byte("runner line\n")

	legacyDir := "/Users/xd/actions-runner-ro"
	seedLegacyRunner(t, host, home, legacySeedOptions{Dir: legacyDir, Label: "actions.runner.acme-demo.ro", AgentName: "ro-legacy", RunsvcInBin: true})

	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	srv := startTestUIServer(t, mgr, RunnerUIOptions{ReadOnly: true})
	headers := uiWriteHeaders(srv)

	resp, raw := uiRequest(t, srv, http.MethodGet, "/api/overview", nil, uiAuthHeaders(srv))
	uiExpectStatus(t, resp, raw, http.StatusOK)
	var ov runnerUIOverview
	uiDecode(t, raw, &ov)
	if !ov.OK || !ov.ReadOnly {
		t.Fatalf("expected read_only overview, got %+v", ov)
	}
	for _, path := range []string{"/api/runners/ro-run/logs?lines=10", "/api/runners/ro-run/logs?lines=10&diag=1"} {
		resp, raw = uiRequest(t, srv, http.MethodGet, path, nil, uiAuthHeaders(srv))
		uiExpectStatus(t, resp, raw, http.StatusOK)
	}
	resp, raw = uiRequest(t, srv, http.MethodGet, "/", nil, uiAuthHeaders(srv))
	uiExpectStatus(t, resp, raw, http.StatusOK)

	writes := []struct {
		path string
		body any
	}{
		{"/api/runners/ro-run/start", map[string]any{}},
		{"/api/runners/ro-run/stop", map[string]any{}},
		{"/api/runners/ro-run/restart", map[string]any{}},
		{"/api/runners/ro-run/detach", map[string]any{}},
		{"/api/adopt/preview", map[string]any{"dir": legacyDir, "id": "ro-legacy"}},
		{"/api/adopt", map[string]any{"dir": legacyDir, "id": "ro-legacy"}},
	}
	for _, w := range writes {
		resp, raw = uiRequest(t, srv, http.MethodPost, w.path, w.body, headers)
		uiExpectStatus(t, resp, raw, http.StatusForbidden)
		var e runnerUIError
		uiDecode(t, raw, &e)
		if e.OK || e.Error != "UI is running in read-only mode" {
			t.Fatalf("POST %s unexpected read-only error body: %s", w.path, string(raw))
		}
	}
	if len(host.bootstrapped) != 0 || len(host.bootouts) != 0 || host.hasFile(RunnerDescriptorPath(home, "ro-legacy")) {
		t.Fatal("read-only mode must not mutate host state")
	}
}

func TestRunnerUIOverviewAggregates(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	off := newFakeHost(RunnerModeOffscreen, "e2e", 502, home)
	off.aquaReady = false
	off.aquaDetail = "user e2e has no active GUI session"
	running := LaunchdStatus{Loaded: true, PID: 100, State: "running"}
	busyRunning := LaunchdStatus{Loaded: true, PID: 101, State: "running"}

	seedFakeRunner(t, host, home, RunnerRecord{ID: "idle", Dir: RunnerInstallDir(home, "idle"), Mode: RunnerModeHost}, seedRunnerOptions{
		createDir: true, createPlist: true, launchd: &running, dotRunner: dotRunnerFixture("idle", "https://github.com/acme/demo"),
	})
	busyDir := RunnerInstallDir(home, "busy")
	seedFakeRunner(t, host, home, RunnerRecord{ID: "busy", Dir: busyDir, Mode: RunnerModeHost}, seedRunnerOptions{
		createDir: true, createPlist: true, launchd: &busyRunning, busyPID: 777, dotRunner: dotRunnerFixture("busy", "https://github.com/acme/demo"),
	})
	seedFakeRunner(t, host, home, RunnerRecord{ID: "stopped", Dir: RunnerInstallDir(home, "stopped"), Mode: RunnerModeHost}, seedRunnerOptions{
		createDir: true, createPlist: true, dotRunner: dotRunnerFixture("stopped", "https://github.com/acme/demo"),
	})
	seedFakeRunner(t, host, home, RunnerRecord{ID: "degraded", Dir: RunnerInstallDir(home, "degraded"), Mode: RunnerModeHost}, seedRunnerOptions{})
	seedFakeRunner(t, off, home, RunnerRecord{ID: "pending", Dir: RunnerInstallDir(home, "pending"), Mode: RunnerModeOffscreen, SessionType: RunnerSessionAqua}, seedRunnerOptions{
		createDir: true, createPlist: true,
	})
	legacyDir := "/Users/e2e/actions-runner-legacy"
	seedLegacyRunner(t, host, home, legacySeedOptions{
		Dir: legacyDir, Label: "actions.runner.acme-demo.legacy-app", AgentName: "legacy-app", RunsvcInBin: true,
	})

	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"user":"e2e"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host, RunnerModeOffscreen: off}, nil)
	mgr.ConfigPath = cfgPath
	mgr.FlagMode = RunnerModeHost
	for i, actor := range []string{"agent", "cli", "ui"} {
		if err := AppendRunnerEvent(mgr.EventsPath, RunnerEvent{
			Time:     []string{"2026-01-02T03:04:01Z", "2026-01-02T03:04:02Z", "2026-01-02T03:04:03Z"}[i],
			Actor:    actor,
			Action:   []string{"add", "stop", "start"}[i],
			RunnerID: "busy",
			Status:   []string{"running_idle", "stopped", "running_busy"}[i],
			Message:  "event " + actor,
		}); err != nil {
			t.Fatal(err)
		}
	}
	srv := startTestUIServer(t, mgr, RunnerUIOptions{})

	resp, raw := uiRequest(t, srv, http.MethodGet, "/api/overview", nil, uiAuthHeaders(srv))
	uiExpectStatus(t, resp, raw, http.StatusOK)
	var ov runnerUIOverview
	uiDecode(t, raw, &ov)

	if !ov.OK || ov.ReadOnly || ov.Version == "" || !strings.Contains(ov.Platform, "/") || ov.GeneratedAt == "" {
		t.Fatalf("unexpected overview envelope: %+v", ov)
	}
	if ov.DefaultMode != RunnerModeHost {
		t.Fatalf("default_mode=%q want host", ov.DefaultMode)
	}
	if !ov.Aqua.Configured || ov.Aqua.User != "e2e" || !ov.Aqua.Ready || ov.Aqua.Detail == "" {
		t.Fatalf("unexpected aqua state: %+v", ov.Aqua)
	}
	wantSummary := runnerUISummary{Total: 5, RunningIdle: 1, RunningBusy: 1, PendingAqua: 1, Stopped: 1, Degraded: 1, DiscoveredUnmanaged: 1}
	if ov.Summary != wantSummary {
		t.Fatalf("summary=%+v want %+v", ov.Summary, wantSummary)
	}
	if len(ov.Runners) != 5 {
		t.Fatalf("expected 5 runners, got %d: %+v", len(ov.Runners), ov.Runners)
	}
	byID := map[string]RunnerView{}
	for _, v := range ov.Runners {
		byID[v.ID] = v
	}
	if byID["idle"].State != RunnerStateRunningIdle || byID["busy"].State != RunnerStateRunningBusy || byID["busy"].WorkerPID != 777 {
		t.Fatalf("unexpected state views: idle=%+v busy=%+v", byID["idle"], byID["busy"])
	}
	if byID["pending"].State != RunnerStatePendingAqua || byID["pending"].Mode != RunnerModeOffscreen {
		t.Fatalf("unexpected pending view: %+v", byID["pending"])
	}
	if byID["degraded"].State != RunnerStateDegraded || byID["stopped"].State != RunnerStateStopped {
		t.Fatalf("unexpected degraded/stopped views: %+v %+v", byID["degraded"], byID["stopped"])
	}
	if len(ov.Discovered) != 1 {
		t.Fatalf("expected 1 unmanaged discovered runner, got %+v", ov.Discovered)
	}
	d := ov.Discovered[0]
	if d.Dir != legacyDir || d.SuggestedID != "legacy-app" || d.AlreadyManaged {
		t.Fatalf("unexpected discovered entry: %+v", d)
	}
	if len(ov.Events) != 3 {
		t.Fatalf("expected 3 events, got %+v", ov.Events)
	}
	if ov.Events[0].Time != "2026-01-02T03:04:03Z" || ov.Events[0].Actor != "ui" || ov.Events[0].Action != "start" {
		t.Fatalf("events must be newest-first, got %+v", ov.Events)
	}
	if ov.Events[2].Actor != "agent" {
		t.Fatalf("oldest event mismatch: %+v", ov.Events[2])
	}
	if len(ov.NextActions) == 0 {
		t.Fatal("expected next_actions from Plan")
	}
	if findAction(ov.NextActions, "legacy-app") == nil {
		t.Fatalf("expected adopt next action for legacy runner, got %+v", ov.NextActions)
	}

	// Offscreen primary host with offline Aqua surfaces connect_command.
	mgr.FlagMode = RunnerModeOffscreen
	offSrv := startTestUIServer(t, mgr, RunnerUIOptions{})
	resp, raw = uiRequest(t, offSrv, http.MethodGet, "/api/overview", nil, uiAuthHeaders(offSrv))
	uiExpectStatus(t, resp, raw, http.StatusOK)
	var offOv runnerUIOverview
	uiDecode(t, raw, &offOv)
	if offOv.Aqua.Ready || offOv.Aqua.User != "e2e" || offOv.Aqua.ConnectCommand != "aquarun connect --wait 0" {
		t.Fatalf("unexpected offline aqua state: %+v", offOv.Aqua)
	}
	if offOv.DefaultMode != RunnerModeOffscreen {
		t.Fatalf("expected offscreen default_mode, got %q", offOv.DefaultMode)
	}
}

func TestRunnerUILogsEndpoint(t *testing.T) {
	home := "/Users/xd"
	host := newFakeHost(RunnerModeHost, "xd", 501, home)
	dir := RunnerInstallDir(home, "log-run")
	seedFakeRunner(t, host, home, RunnerRecord{ID: "log-run", Dir: dir, Mode: RunnerModeHost}, seedRunnerOptions{
		createDir: true, createPlist: true,
	})
	logDir := filepath.Join(dir, "_diag")
	host.files[filepath.Join(logDir, "aquarun-launchd.log")] = []byte("launchd line1\nlaunchd line2\n")
	host.files[filepath.Join(logDir, "Runner_20260101-000000-utc.log")] = []byte("old1\nold2\n")
	host.files[filepath.Join(logDir, "Runner_20260102-000000-utc.log")] = []byte("new1\nnew2\n")

	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	srv := startTestUIServer(t, mgr, RunnerUIOptions{})

	resp, raw := uiRequest(t, srv, http.MethodGet, "/api/runners/log-run/logs?lines=1", nil, uiAuthHeaders(srv))
	uiExpectStatus(t, resp, raw, http.StatusOK)
	var rec RunnerReceipt
	uiDecode(t, raw, &rec)
	if !rec.OK || !strings.HasSuffix(rec.LogPath, "aquarun-launchd.log") || len(rec.LogLines) != 1 || rec.LogLines[0] != "launchd line2" {
		t.Fatalf("unexpected launchd log receipt: %+v", rec)
	}

	resp, raw = uiRequest(t, srv, http.MethodGet, "/api/runners/log-run/logs?lines=2&diag=1", nil, uiAuthHeaders(srv))
	uiExpectStatus(t, resp, raw, http.StatusOK)
	var diagRec RunnerReceipt
	uiDecode(t, raw, &diagRec)
	if !diagRec.OK || !strings.HasSuffix(diagRec.LogPath, "Runner_20260102-000000-utc.log") {
		t.Fatalf("unexpected diag log receipt: %+v", diagRec)
	}
	if len(diagRec.LogLines) != 2 || diagRec.LogLines[0] != "new1" || diagRec.LogLines[1] != "new2" {
		t.Fatalf("unexpected diag log tail: %+v", diagRec.LogLines)
	}

	resp, raw = uiRequest(t, srv, http.MethodGet, "/api/runners/missing/logs", nil, uiAuthHeaders(srv))
	uiExpectStatus(t, resp, raw, http.StatusNotFound)
	resp, raw = uiRequest(t, srv, http.MethodGet, "/api/runners/BAD/logs", nil, uiAuthHeaders(srv))
	uiExpectStatus(t, resp, raw, http.StatusBadRequest)
}

func TestRunnerUIActionsStartStopRestart(t *testing.T) {
	home := "/Users/xd"
	host := newFakeHost(RunnerModeHost, "xd", 501, home)
	dir := uiSeedReadyRunner(t, host, home, "op")
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	srv := startTestUIServer(t, mgr, RunnerUIOptions{})
	headers := uiWriteHeaders(srv)

	// Start.
	resp, raw := uiRequest(t, srv, http.MethodPost, "/api/runners/op/start", map[string]any{}, headers)
	uiExpectStatus(t, resp, raw, http.StatusOK)
	var rec RunnerReceipt
	uiDecode(t, raw, &rec)
	if !rec.OK || rec.Action != "start" || rec.Actor != "ui" || rec.Status != RunnerStateRunningIdle {
		t.Fatalf("unexpected start receipt: %+v", rec)
	}
	if len(host.bootstrapped) != 1 || host.bootstrapped[0] != RunnerPlistPath(home, "op") {
		t.Fatalf("expected bootstrap of runner plist, got %+v", host.bootstrapped)
	}

	// Stop normal.
	resp, raw = uiRequest(t, srv, http.MethodPost, "/api/runners/op/stop", map[string]any{}, headers)
	uiExpectStatus(t, resp, raw, http.StatusOK)
	rec = RunnerReceipt{}
	uiDecode(t, raw, &rec)
	if !rec.OK || rec.Action != "stop" || rec.Actor != "ui" {
		t.Fatalf("unexpected stop receipt: %+v", rec)
	}
	if len(host.bootouts) == 0 || host.bootouts[len(host.bootouts)-1] != RunnerLabelForID("op") {
		t.Fatalf("expected bootout for op, got %+v", host.bootouts)
	}

	// Busy stop returns 409 with full receipt including worker_pid.
	label := RunnerLabelForID("op")
	host.launchd[label] = LaunchdStatus{Loaded: true, PID: 200, State: "running"}
	host.busy[filepath.Clean(dir)] = 999
	bootBefore := len(host.bootouts)
	resp, raw = uiRequest(t, srv, http.MethodPost, "/api/runners/op/stop", map[string]any{}, headers)
	uiExpectStatus(t, resp, raw, http.StatusConflict)
	rec = RunnerReceipt{}
	uiDecode(t, raw, &rec)
	if rec.OK || rec.Code != "runner_busy" || rec.WorkerPID != 999 || rec.ExitCode != 3 {
		t.Fatalf("unexpected busy stop receipt: %+v", rec)
	}
	if len(host.bootouts) != bootBefore {
		t.Fatal("busy stop must not mutate host before force")
	}
	resp, raw = uiRequest(t, srv, http.MethodPost, "/api/runners/op/stop", map[string]any{"force": true}, headers)
	uiExpectStatus(t, resp, raw, http.StatusOK)
	rec = RunnerReceipt{}
	uiDecode(t, raw, &rec)
	if !rec.OK || rec.Status != RunnerStateStopped {
		t.Fatalf("unexpected force stop receipt: %+v", rec)
	}

	// Busy restart returns 409, then force succeeds.
	busyDir := RunnerInstallDir(home, "op2")
	busyRunning := LaunchdStatus{Loaded: true, PID: 300, State: "running"}
	seedFakeRunner(t, host, home, RunnerRecord{ID: "op2", Dir: busyDir, Mode: RunnerModeHost, User: "xd"}, seedRunnerOptions{
		createDir: true, createPlist: true, launchd: &busyRunning, busyPID: 888, dotRunner: dotRunnerFixture("op2", "https://github.com/acme/demo"),
	})
	resp, raw = uiRequest(t, srv, http.MethodPost, "/api/runners/op2/restart", map[string]any{}, headers)
	uiExpectStatus(t, resp, raw, http.StatusConflict)
	rec = RunnerReceipt{}
	uiDecode(t, raw, &rec)
	if rec.Code != "runner_busy" || rec.WorkerPID != 888 {
		t.Fatalf("unexpected busy restart receipt: %+v", rec)
	}
	resp, raw = uiRequest(t, srv, http.MethodPost, "/api/runners/op2/restart", map[string]any{"force": true}, headers)
	uiExpectStatus(t, resp, raw, http.StatusOK)
	rec = RunnerReceipt{}
	uiDecode(t, raw, &rec)
	if !rec.OK || rec.Action != "restart" || rec.Actor != "ui" || rec.Status != RunnerStateRunningIdle {
		t.Fatalf("unexpected force restart receipt: %+v", rec)
	}

	// Missing runner maps to 404, and audit events carry actor=ui.
	resp, raw = uiRequest(t, srv, http.MethodPost, "/api/runners/missing/start", map[string]any{}, headers)
	uiExpectStatus(t, resp, raw, http.StatusNotFound)
	events, err := ReadRunnerEvents(mgr.EventsPath, 0)
	if err != nil || len(events) == 0 {
		t.Fatalf("expected audit events, err=%v events=%+v", err, events)
	}
	for _, ev := range events {
		if ev.Actor != "ui" {
			t.Fatalf("UI action event must carry actor=ui, got %+v", ev)
		}
	}
}

func TestRunnerUIAdoptPreviewAndAdopt(t *testing.T) {
	home := "/Users/xd"
	host := newFakeHost(RunnerModeHost, "xd", 501, home)
	legacyDir := "/Users/xd/actions-runner-legacy-ui"
	legacyLabel := "actions.runner.acme-demo.legacy-ui"
	legacyPath, _ := seedLegacyRunner(t, host, home, legacySeedOptions{
		Dir: legacyDir, Label: legacyLabel, AgentName: "legacy-ui", RunsvcInBin: true,
	})
	busyDir := "/Users/xd/actions-runner-legacy-busy"
	seedLegacyRunner(t, host, home, legacySeedOptions{
		Dir: busyDir, Label: "actions.runner.acme-demo.legacy-busy", AgentName: "legacy-busy", RunsvcInBin: true, BusyPID: 456,
	})

	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	srv := startTestUIServer(t, mgr, RunnerUIOptions{})
	headers := uiWriteHeaders(srv)

	// Preview is a true dry-run with zero side effects.
	resp, raw := uiRequest(t, srv, http.MethodPost, "/api/adopt/preview", map[string]any{"dir": legacyDir, "id": "legacy-ui"}, headers)
	uiExpectStatus(t, resp, raw, http.StatusOK)
	var preview RunnerReceipt
	uiDecode(t, raw, &preview)
	if !preview.OK || !preview.DryRun || preview.Actor != "ui" {
		t.Fatalf("unexpected adopt preview receipt: %+v", preview)
	}
	if !hasChange(preview.PlannedChanges, "plist", "backup", "") || !hasChange(preview.PlannedChanges, "plist", "write", RunnerPlistPath(home, "legacy-ui")) {
		t.Fatalf("preview must list legacy plist backup and new plist write: %+v", preview.PlannedChanges)
	}
	if !strings.Contains(preview.RollbackCommand, "aquarun runner detach") || !strings.Contains(preview.RollbackCommand, "legacy-ui") {
		t.Fatalf("unexpected preview rollback command: %q", preview.RollbackCommand)
	}
	if host.hasFile(RunnerDescriptorPath(home, "legacy-ui")) || host.hasFile(RunnerPlistPath(home, "legacy-ui")) {
		t.Fatal("adopt preview must not write descriptor or plist")
	}
	if !host.hasFile(legacyPath) || len(host.bootstrapped) != 0 || len(host.bootouts) != 0 {
		t.Fatal("adopt preview must not mutate launchd or legacy plist")
	}
	if events, err := ReadRunnerEvents(mgr.EventsPath, 0); err != nil || len(events) != 0 {
		t.Fatalf("adopt preview must not append audit events: err=%v events=%+v", err, events)
	}

	// Actual adopt writes actor=ui audit record and keeps the runner directory.
	resp, raw = uiRequest(t, srv, http.MethodPost, "/api/adopt", map[string]any{"dir": legacyDir, "id": "legacy-ui"}, headers)
	uiExpectStatus(t, resp, raw, http.StatusOK)
	var adopted RunnerReceipt
	uiDecode(t, raw, &adopted)
	if !adopted.OK || adopted.Actor != "ui" || adopted.RunnerID != "legacy-ui" {
		t.Fatalf("unexpected adopt receipt: %+v", adopted)
	}
	if !host.hasFile(RunnerDescriptorPath(home, "legacy-ui")) || !host.hasFile(RunnerPlistPath(home, "legacy-ui")) {
		t.Fatal("adopt must write descriptor and aquarun plist")
	}
	if host.hasFile(legacyPath) {
		t.Fatal("adopt must remove legacy plist from LaunchAgents after backup")
	}
	if !host.hasDir(legacyDir) || !host.hasFile(filepath.Join(legacyDir, ".runner")) || !host.hasFile(filepath.Join(legacyDir, ".credentials")) {
		t.Fatal("adopt must retain runner directory and registration files")
	}
	if len(host.removedAll) != 0 {
		t.Fatalf("adopt must never RemoveAll runner directories: %+v", host.removedAll)
	}
	events, err := ReadRunnerEvents(mgr.EventsPath, 0)
	if err != nil || len(events) == 0 {
		t.Fatalf("expected adopt audit event, err=%v events=%+v", err, events)
	}
	last := events[len(events)-1]
	if last.Actor != "ui" || last.Action != "adopt" || last.RunnerID != "legacy-ui" {
		t.Fatalf("unexpected adopt audit event: %+v", last)
	}

	// Adopt busy returns 409 with worker_pid and does not mutate until forced.
	resp, raw = uiRequest(t, srv, http.MethodPost, "/api/adopt", map[string]any{"dir": busyDir, "id": "legacy-busy"}, headers)
	uiExpectStatus(t, resp, raw, http.StatusConflict)
	var busyRec RunnerReceipt
	uiDecode(t, raw, &busyRec)
	if busyRec.Code != "runner_busy" || busyRec.WorkerPID != 456 {
		t.Fatalf("unexpected busy adopt receipt: %+v", busyRec)
	}
	if host.hasFile(RunnerDescriptorPath(home, "legacy-busy")) {
		t.Fatal("busy adopt must not write descriptor")
	}
	resp, raw = uiRequest(t, srv, http.MethodPost, "/api/adopt", map[string]any{"dir": busyDir, "id": "legacy-busy", "force": true}, headers)
	uiExpectStatus(t, resp, raw, http.StatusOK)
}

func TestRunnerUIDetachRestoreLegacy(t *testing.T) {
	home := "/Users/xd"
	host := newFakeHost(RunnerModeHost, "xd", 501, home)
	running := LaunchdStatus{Loaded: true, PID: 100, State: "running"}
	dir := "/Users/xd/actions-runner-detach"
	legacyLabel := "actions.runner.acme-demo.detach"
	legacyPath, legacyRaw := seedLegacyRunner(t, host, home, legacySeedOptions{
		Dir: dir, Label: legacyLabel, AgentName: "detach", RunsvcInBin: true, Launchd: &running,
	})
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	adopted, err := mgr.Adopt(AdoptOptions{Dir: dir, ID: "detach"})
	if err != nil || !adopted.OK {
		t.Fatalf("setup adopt failed: err=%v rec=%+v", err, adopted)
	}
	host.files[filepath.Join(dir, ".credentials")] = []byte(`{"scheme":"OAuth"}`)
	host.files[filepath.Join(dir, "_work", "keep.txt")] = []byte("precious")

	srv := startTestUIServer(t, mgr, RunnerUIOptions{})
	headers := uiWriteHeaders(srv)
	resp, raw := uiRequest(t, srv, http.MethodPost, "/api/runners/detach/detach", map[string]any{"restore_legacy": true}, headers)
	uiExpectStatus(t, resp, raw, http.StatusOK)
	var rec RunnerReceipt
	uiDecode(t, raw, &rec)
	if !rec.OK || rec.Actor != "ui" || rec.Status != "detached" {
		t.Fatalf("unexpected detach receipt: %+v", rec)
	}
	if host.hasFile(RunnerPlistPath(home, "detach")) || host.hasFile(RunnerDescriptorPath(home, "detach")) {
		t.Fatal("detach must remove aquarun plist and descriptor")
	}
	if !host.hasFile(legacyPath) || string(host.files[legacyPath]) != string(legacyRaw) {
		t.Fatal("detach --restore-legacy must restore original legacy plist content")
	}
	if !host.hasDir(dir) || !host.hasFile(filepath.Join(dir, ".runner")) || !host.hasFile(filepath.Join(dir, ".credentials")) || !host.hasFile(filepath.Join(dir, "_work", "keep.txt")) {
		t.Fatal("detach must retain runner directory, registration files and _work")
	}
	if len(host.removedAll) != 0 {
		t.Fatalf("detach must never RemoveAll anything: %+v", host.removedAll)
	}
	events, err := ReadRunnerEvents(mgr.EventsPath, 0)
	if err != nil || len(events) == 0 {
		t.Fatalf("expected detach audit event, err=%v events=%+v", err, events)
	}
	last := events[len(events)-1]
	if last.Actor != "ui" || last.Action != "detach" || last.RunnerID != "detach" {
		t.Fatalf("unexpected detach audit event: %+v", last)
	}

	// Busy detach returns 409 and force succeeds.
	busyDir := "/Users/xd/actions-runner-detach-busy"
	seedFakeRunner(t, host, home, RunnerRecord{ID: "det-busy2", Dir: busyDir, Mode: RunnerModeHost, User: "xd"}, seedRunnerOptions{
		createDir: true, createPlist: true, dotRunner: dotRunnerFixture("det-busy2", "https://github.com/acme/demo"),
	})
	host.busy[filepath.Clean(busyDir)] = 654
	resp, raw = uiRequest(t, srv, http.MethodPost, "/api/runners/det-busy2/detach", map[string]any{}, headers)
	uiExpectStatus(t, resp, raw, http.StatusConflict)
	var busyRec RunnerReceipt
	uiDecode(t, raw, &busyRec)
	if busyRec.Code != "runner_busy" || busyRec.WorkerPID != 654 {
		t.Fatalf("unexpected busy detach receipt: %+v", busyRec)
	}
	resp, raw = uiRequest(t, srv, http.MethodPost, "/api/runners/det-busy2/detach", map[string]any{"force": true}, headers)
	uiExpectStatus(t, resp, raw, http.StatusOK)
}
