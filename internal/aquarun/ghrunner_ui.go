package aquarun

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed ui/runner.html
var runnerUIHTML []byte

const (
	runnerUISessionCookie = "aquarun_ui_session"
	runnerUITokenHeader   = "X-Aquarun-Token"
	runnerUICSRFHeader    = "X-Aquarun-CSRF"

	runnerUICSFP           = "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'"
	runnerUIDefaultRefresh = 3
	runnerUIMaxLogLines    = 2000
	runnerUIMaxBodyBytes   = 64 << 10
	runnerUIMaxEvents      = 50
	runnerUIConnectCommand = "aquarun connect --wait 0"
)

// RunnerUIOptions configures the local loopback runner panel server.
type RunnerUIOptions struct {
	Manager        *RunnerManager
	Port           int
	ReadOnly       bool
	RefreshSeconds int
}

// RunnerUIServer is a running loopback-only micro HTTP server for `aquarun runner ui`.
type RunnerUIServer struct {
	Addr         string
	URL          string
	TokenURL     string
	SessionToken string
	CSRFToken    string

	mgr            *RunnerManager
	readOnly       bool
	refreshSeconds int
	page           []byte
	server         *http.Server
	listener       net.Listener
	writeMu        sync.Mutex
	closeOnce      sync.Once
	closeErr       error
}

type runnerUIError struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

type runnerUIAqua struct {
	Configured     bool   `json:"configured"`
	User           string `json:"user,omitempty"`
	Ready          bool   `json:"ready"`
	Detail         string `json:"detail,omitempty"`
	ConnectCommand string `json:"connect_command,omitempty"`
}

type runnerUISummary struct {
	Total               int `json:"total"`
	RunningIdle         int `json:"running_idle"`
	RunningBusy         int `json:"running_busy"`
	PendingAqua         int `json:"pending_aqua"`
	Stopped             int `json:"stopped"`
	Degraded            int `json:"degraded"`
	DiscoveredUnmanaged int `json:"discovered_unmanaged"`
}

type runnerUIOverview struct {
	OK           bool               `json:"ok"`
	Version      string             `json:"version"`
	Platform     string             `json:"platform"`
	ReadOnly     bool               `json:"read_only"`
	GeneratedAt  string             `json:"generated_at"`
	DefaultMode  string             `json:"default_mode"`
	Aqua         runnerUIAqua       `json:"aqua"`
	Summary      runnerUISummary    `json:"summary"`
	Runners      []RunnerView       `json:"runners"`
	Discovered   []DiscoveredRunner `json:"discovered"`
	Events       []RunnerEvent      `json:"events"`
	NextActions  []RunnerAction     `json:"next_actions"`
	Warnings     []string           `json:"warnings"`
	DoctorChecks []DoctorCheck      `json:"doctor_checks,omitempty"`
	Error        string             `json:"error,omitempty"`
}

// StartRunnerUIServer binds a loopback-only HTTP server and returns its handle.
func StartRunnerUIServer(opts RunnerUIOptions) (*RunnerUIServer, error) {
	if opts.Manager == nil {
		return nil, errors.New("runner ui requires a runner manager")
	}
	if opts.Port < 0 || opts.Port > 65535 {
		return nil, fmt.Errorf("invalid port %d (expected 0-65535)", opts.Port)
	}
	refresh := opts.RefreshSeconds
	if refresh <= 0 {
		refresh = runnerUIDefaultRefresh
	}
	if refresh > 3600 {
		refresh = 3600
	}
	sessionToken, err := newRunnerUIToken()
	if err != nil {
		return nil, fmt.Errorf("generate session token: %w", err)
	}
	csrfToken, err := newRunnerUIToken()
	if err != nil {
		return nil, fmt.Errorf("generate csrf token: %w", err)
	}
	if len(runnerUIHTML) == 0 {
		return nil, errors.New("embedded runner ui html is empty")
	}
	page := strings.ReplaceAll(string(runnerUIHTML), "__AQUARUN_CSRF__", csrfToken)
	page = strings.ReplaceAll(page, "__AQUARUN_REFRESH__", strconv.Itoa(refresh))

	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", opts.Port))
	if err != nil {
		return nil, fmt.Errorf("listen on loopback: %w", err)
	}
	addr := listener.Addr().String()
	svr := &RunnerUIServer{
		Addr:           addr,
		URL:            "http://" + addr,
		TokenURL:       "http://" + addr + "/?token=" + sessionToken,
		SessionToken:   sessionToken,
		CSRFToken:      csrfToken,
		mgr:            opts.Manager,
		readOnly:       opts.ReadOnly,
		refreshSeconds: refresh,
		page:           []byte(page),
		listener:       listener,
	}
	svr.server = &http.Server{
		Handler:           svr,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		_ = svr.server.Serve(listener)
	}()
	return svr, nil
}

// Close gracefully shuts down the server, closing the listener immediately when
// the context is already done.
func (s *RunnerUIServer) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.closeOnce.Do(func() {
		if s.server != nil {
			s.closeErr = s.server.Shutdown(ctx)
			if s.closeErr != nil {
				_ = s.server.Close()
			}
		} else if s.listener != nil {
			s.closeErr = s.listener.Close()
		}
	})
	return s.closeErr
}

func newRunnerUIToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func constantTimeTokenEqual(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func writeRunnerUIJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (s *RunnerUIServer) authorized(r *http.Request) bool {
	if token := r.Header.Get(runnerUITokenHeader); token != "" && constantTimeTokenEqual(token, s.SessionToken) {
		return true
	}
	if cookie, err := r.Cookie(runnerUISessionCookie); err == nil && constantTimeTokenEqual(cookie.Value, s.SessionToken) {
		return true
	}
	return false
}

func (s *RunnerUIServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Set("Cache-Control", "no-store")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("X-Frame-Options", "DENY")
	header.Set("Content-Security-Policy", runnerUICSFP)

	if r.Host != s.Addr {
		writeRunnerUIJSON(w, http.StatusForbidden, runnerUIError{OK: false, Error: "invalid host"})
		return
	}

	path := r.URL.Path
	switch {
	case path == "/":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeRunnerUIJSON(w, http.StatusMethodNotAllowed, runnerUIError{OK: false, Error: "method not allowed"})
			return
		}
		if rawToken, ok := r.URL.Query()["token"]; ok {
			token := ""
			if len(rawToken) > 0 {
				token = rawToken[0]
			}
			if !constantTimeTokenEqual(token, s.SessionToken) {
				writeRunnerUIJSON(w, http.StatusUnauthorized, runnerUIError{OK: false, Error: "invalid session token"})
				return
			}
			http.SetCookie(w, &http.Cookie{
				Name:     runnerUISessionCookie,
				Value:    s.SessionToken,
				Path:     "/",
				HttpOnly: true,
				SameSite: http.SameSiteStrictMode,
			})
			header.Set("Location", "/")
			w.WriteHeader(http.StatusFound)
			return
		}
		if !s.authorized(r) {
			writeRunnerUIJSON(w, http.StatusUnauthorized, runnerUIError{OK: false, Error: "unauthorized"})
			return
		}
		header.Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(s.page)
		}
	case path == "/api" || strings.HasPrefix(path, "/api/"):
		if !s.authorized(r) {
			writeRunnerUIJSON(w, http.StatusUnauthorized, runnerUIError{OK: false, Error: "unauthorized"})
			return
		}
		s.serveAPI(w, r)
	default:
		writeRunnerUIJSON(w, http.StatusNotFound, runnerUIError{OK: false, Error: "not found"})
	}
}

func (s *RunnerUIServer) checkWrite(w http.ResponseWriter, r *http.Request) bool {
	if s.readOnly {
		writeRunnerUIJSON(w, http.StatusForbidden, runnerUIError{OK: false, Error: "UI is running in read-only mode"})
		return false
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" && origin != s.URL {
		writeRunnerUIJSON(w, http.StatusForbidden, runnerUIError{OK: false, Error: "invalid origin"})
		return false
	}
	csrf := strings.TrimSpace(r.Header.Get(runnerUICSRFHeader))
	if csrf == "" || !constantTimeTokenEqual(csrf, s.CSRFToken) {
		writeRunnerUIJSON(w, http.StatusForbidden, runnerUIError{OK: false, Error: "invalid csrf token"})
		return false
	}
	return true
}

func decodeRunnerUIBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r.Body == nil {
		return true
	}
	body := http.MaxBytesReader(w, r.Body, runnerUIMaxBodyBytes)
	dec := json.NewDecoder(body)
	if err := dec.Decode(dst); err != nil && !errors.Is(err, io.EOF) {
		writeRunnerUIJSON(w, http.StatusBadRequest, runnerUIError{OK: false, Error: "invalid JSON body"})
		return false
	}
	return true
}

func (s *RunnerUIServer) uiManager() *RunnerManager {
	copyMgr := *s.mgr
	copyMgr.Actor = "ui"
	return &copyMgr
}

func runnerUIReceiptStatus(rec RunnerReceipt, err error) int {
	if rec.Code == "runner_busy" || errors.Is(err, ErrRunnerBusy) {
		return http.StatusConflict
	}
	if err == nil && rec.OK {
		return http.StatusOK
	}
	if rec.ExitCode == 2 {
		return http.StatusBadRequest
	}
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "not found") {
		return http.StatusNotFound
	}
	return http.StatusInternalServerError
}

func (s *RunnerUIServer) writeReceipt(w http.ResponseWriter, rec RunnerReceipt, err error) {
	writeRunnerUIJSON(w, runnerUIReceiptStatus(rec, err), rec)
}

func (s *RunnerUIServer) serveAPI(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch path {
	case "/api/overview":
		if r.Method != http.MethodGet {
			writeRunnerUIJSON(w, http.StatusMethodNotAllowed, runnerUIError{OK: false, Error: "method not allowed"})
			return
		}
		writeRunnerUIJSON(w, http.StatusOK, s.buildOverview())
		return
	case "/api/adopt/preview", "/api/adopt":
		if r.Method != http.MethodPost {
			writeRunnerUIJSON(w, http.StatusMethodNotAllowed, runnerUIError{OK: false, Error: "method not allowed"})
			return
		}
		if !s.checkWrite(w, r) {
			return
		}
		s.handleAdopt(w, r, path == "/api/adopt/preview")
		return
	}
	const runnerPrefix = "/api/runners/"
	if !strings.HasPrefix(path, runnerPrefix) {
		writeRunnerUIJSON(w, http.StatusNotFound, runnerUIError{OK: false, Error: "not found"})
		return
	}
	parts := strings.Split(strings.TrimPrefix(path, runnerPrefix), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		writeRunnerUIJSON(w, http.StatusNotFound, runnerUIError{OK: false, Error: "not found"})
		return
	}
	id, action := parts[0], parts[1]
	if err := ValidateRunnerID(id); err != nil {
		writeRunnerUIJSON(w, http.StatusBadRequest, runnerUIError{OK: false, Error: err.Error()})
		return
	}
	switch action {
	case "logs":
		if r.Method != http.MethodGet {
			writeRunnerUIJSON(w, http.StatusMethodNotAllowed, runnerUIError{OK: false, Error: "method not allowed"})
			return
		}
		s.handleLogs(w, r, id)
	case "start", "stop", "restart", "detach":
		if r.Method != http.MethodPost {
			writeRunnerUIJSON(w, http.StatusMethodNotAllowed, runnerUIError{OK: false, Error: "method not allowed"})
			return
		}
		if !s.checkWrite(w, r) {
			return
		}
		s.handleRunnerAction(w, r, id, action)
	default:
		writeRunnerUIJSON(w, http.StatusNotFound, runnerUIError{OK: false, Error: "not found"})
	}
}

func (s *RunnerUIServer) handleLogs(w http.ResponseWriter, r *http.Request, id string) {
	lines := 120
	if raw := strings.TrimSpace(r.URL.Query().Get("lines")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			lines = n
		}
	}
	if lines > runnerUIMaxLogLines {
		lines = runnerUIMaxLogLines
	}
	diag := false
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get("diag"))) {
	case "1", "true", "yes":
		diag = true
	}
	rec, err := s.mgr.Logs(id, lines, false, diag)
	s.writeReceipt(w, rec, err)
}

func (s *RunnerUIServer) handleRunnerAction(w http.ResponseWriter, r *http.Request, id, action string) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	mgr := s.uiManager()
	switch action {
	case "start":
		rec, err := mgr.Start(id, false, false)
		s.writeReceipt(w, rec, err)
	case "stop":
		var req struct {
			Force bool `json:"force"`
		}
		if !decodeRunnerUIBody(w, r, &req) {
			return
		}
		rec, err := mgr.Stop(id, false, 0, req.Force, false)
		s.writeReceipt(w, rec, err)
	case "restart":
		var req struct {
			Force bool `json:"force"`
		}
		if !decodeRunnerUIBody(w, r, &req) {
			return
		}
		rec, err := mgr.Restart(id, false, 0, req.Force, false)
		s.writeReceipt(w, rec, err)
	case "detach":
		var req struct {
			RestoreLegacy bool `json:"restore_legacy"`
			Force         bool `json:"force"`
		}
		if !decodeRunnerUIBody(w, r, &req) {
			return
		}
		rec, err := mgr.Detach(id, DetachOptions{RestoreLegacy: req.RestoreLegacy, Force: req.Force})
		s.writeReceipt(w, rec, err)
	}
}

func (s *RunnerUIServer) handleAdopt(w http.ResponseWriter, r *http.Request, preview bool) {
	var req struct {
		Dir   string `json:"dir"`
		ID    string `json:"id"`
		Force bool   `json:"force"`
	}
	if !decodeRunnerUIBody(w, r, &req) {
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	rec, err := s.uiManager().Adopt(AdoptOptions{
		Dir:    req.Dir,
		ID:     req.ID,
		Force:  req.Force,
		DryRun: preview,
	})
	s.writeReceipt(w, rec, err)
}

func appendRunnerUIWarning(warnings []string, seen map[string]bool, msg string) []string {
	msg = strings.TrimSpace(msg)
	if msg == "" || seen[msg] {
		return warnings
	}
	seen[msg] = true
	return append(warnings, msg)
}

func (s *RunnerUIServer) buildOverview() runnerUIOverview {
	mgr := s.mgr
	ov := runnerUIOverview{
		OK:          true,
		Version:     Version,
		Platform:    runtime.GOOS + "/" + runtime.GOARCH,
		ReadOnly:    s.readOnly,
		GeneratedAt: mgr.now().UTC().Format(time.RFC3339),
		Runners:     []RunnerView{},
		Discovered:  []DiscoveredRunner{},
		Events:      []RunnerEvent{},
		NextActions: []RunnerAction{},
		Warnings:    []string{},
	}
	seenWarnings := map[string]bool{}
	addWarning := func(msg string) {
		ov.Warnings = appendRunnerUIWarning(ov.Warnings, seenWarnings, msg)
	}

	if mode, host, hostErr := mgr.selectedHost(); hostErr != nil {
		addWarning("select host: " + firstLine(hostErr.Error()))
	} else {
		ov.DefaultMode = mode
		ov.Aqua.Configured = true
		ov.Aqua.User = host.User()
		ready, detail := host.AquaSessionReady()
		ov.Aqua.Ready = ready
		ov.Aqua.Detail = detail
		if !ready {
			ov.Aqua.ConnectCommand = runnerUIConnectCommand
		}
	}
	if ov.DefaultMode == "" {
		if mode, err := mgr.resolveMode(); err == nil {
			ov.DefaultMode = mode
		}
	}

	listRec, listErr := mgr.List(ListOptions{Discover: true, WithSize: true})
	for _, warning := range listRec.Warnings {
		addWarning(warning)
	}
	if listErr != nil {
		ov.OK = false
		ov.Error = listErr.Error()
		addWarning("list runners: " + firstLine(listErr.Error()))
	} else {
		if listRec.Mode != "" {
			ov.DefaultMode = listRec.Mode
		}
		if listRec.Runners != nil {
			ov.Runners = listRec.Runners
		}
		for _, d := range listRec.Discovered {
			if !d.AlreadyManaged {
				ov.Discovered = append(ov.Discovered, d)
			}
		}
	}
	for _, v := range ov.Runners {
		switch v.State {
		case RunnerStateRunningIdle:
			ov.Summary.RunningIdle++
		case RunnerStateRunningBusy:
			ov.Summary.RunningBusy++
		case RunnerStatePendingAqua:
			ov.Summary.PendingAqua++
		case RunnerStateDegraded:
			ov.Summary.Degraded++
		default:
			ov.Summary.Stopped++
		}
	}
	ov.Summary.Total = len(ov.Runners)
	ov.Summary.DiscoveredUnmanaged = len(ov.Discovered)

	if events, err := ReadRunnerEvents(mgr.eventsPath(), runnerUIMaxEvents); err != nil {
		addWarning("read events: " + firstLine(err.Error()))
	} else {
		for i := len(events) - 1; i >= 0; i-- {
			ov.Events = append(ov.Events, events[i])
		}
	}

	planRec, planErr := mgr.Plan(PlanOptions{})
	for _, warning := range planRec.Warnings {
		addWarning(warning)
	}
	if planErr != nil {
		addWarning("plan: " + firstLine(planErr.Error()))
	} else if len(planRec.NextActions) > 0 {
		ov.NextActions = planRec.NextActions
	}
	if report, doctorErr := mgr.Doctor(); doctorErr == nil {
		ov.DoctorChecks = report.Checks
	} else {
		addWarning("doctor: " + firstLine(doctorErr.Error()))
	}
	return ov
}
