// Package httpapi serves the operator Web UI, operator JSON/SSE API, MCP
// endpoint and local Unix-socket CLI API on top of runner.Manager.
package httpapi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/RCooLeR/kit/mcpx"

	"github.com/RCooLeR/UgosDockerController/internal/buildinfo"
	"github.com/RCooLeR/UgosDockerController/internal/compose"
	"github.com/RCooLeR/UgosDockerController/internal/config"
	"github.com/RCooLeR/UgosDockerController/internal/runner"
)

//go:embed ui/index.html ui/app.css ui/app.js
var uiFS embed.FS

var (
	indexTmpl = template.Must(template.ParseFS(uiFS, "ui/index.html"))
	appCSS    = mustReadEmbed("ui/app.css")
	appJS     = mustReadEmbed("ui/app.js")
)

func mustReadEmbed(name string) []byte {
	data, err := uiFS.ReadFile(name)
	if err != nil {
		panic(err)
	}
	return data
}

const (
	sessionCookieName = "ugos_dc_session"
	sessionLifetime   = 12 * time.Hour
)

type apiService struct {
	compose.Service
	RebuildCommands []string `json:"rebuild_commands"`
	RestartCommands []string `json:"restart_commands"`
}

type apiProject struct {
	Name            string       `json:"name"`
	Alias           string       `json:"alias"`
	Running         int          `json:"running"`
	Total           int          `json:"total"`
	HasBuild        bool         `json:"has_build"`
	HasPullable     bool         `json:"has_pullable"`
	RebuildCommands []string     `json:"rebuild_commands"`
	RestartCommands []string     `json:"restart_commands"`
	Services        []apiService `json:"services"`
}

type webServer struct {
	manager       *runner.Manager
	opTokenDigest [sha256.Size]byte
	sessionSecret [32]byte
	loginLimit    *rate.Limiter
	now           func() time.Time
}

// Public builds the HTTP handler serving the Web UI, operator API, MCP
// endpoint and health probes.
func Public(cfg config.Config, manager *runner.Manager) (http.Handler, error) {
	opToken, err := cfg.OperatorToken()
	if err != nil {
		return nil, err
	}
	agentKeys, err := cfg.AgentKeys()
	if err != nil {
		return nil, err
	}

	ws := &webServer{
		manager:       manager,
		opTokenDigest: sha256.Sum256([]byte(opToken)),
		loginLimit:    rate.NewLimiter(rate.Every(3*time.Second), 10),
		now:           func() time.Time { return time.Now().UTC() },
	}
	_, _ = rand.Read(ws.sessionSecret[:])

	mcpHandler := newMCPHandler(cfg, agentKeys, manager)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if err := manager.Ping(ctx); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	// MCP endpoint keeps its own bearer auth and Streamable HTTP contract.
	mux.Handle(mcpx.Path, mcpHandler)

	// Embedded Web UI.
	mux.HandleFunc("GET /{$}", ws.handleIndex)
	mux.HandleFunc("GET /assets/app.css", ws.handleStatic(appCSS, "text/css; charset=utf-8"))
	mux.HandleFunc("GET /assets/app.js", ws.handleStatic(appJS, "application/javascript; charset=utf-8"))

	// Session endpoints.
	mux.Handle("GET /api/session", ws.withFetchGuard(http.HandlerFunc(ws.handleSession)))
	mux.Handle("POST /api/login", ws.withFetchGuard(http.HandlerFunc(ws.handleLogin)))
	mux.Handle("POST /api/logout", ws.withFetchGuard(ws.requireOperator(http.HandlerFunc(ws.handleLogout))))

	// Authenticated operator API.
	opAPI := operatorRoutes(manager, "web")
	mux.Handle("/api/", ws.withFetchGuard(ws.requireOperator(opAPI)))

	return mux, nil
}

// LocalOperator serves the operator API over the private mode-0600 Unix socket
// for container CLI commands.
func LocalOperator(manager *runner.Manager) http.Handler {
	return operatorRoutes(manager, "cli")
}

func operatorRoutes(manager *runner.Manager, source string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/projects", func(w http.ResponseWriter, r *http.Request) {
		list, err := manager.Projects(r.Context())
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, "cannot read Compose projects from Docker Engine")
			return
		}
		out := make([]apiProject, 0, len(list))
		for _, p := range list {
			out = append(out, buildAPIProject(p))
		}
		writeJSON(w, http.StatusOK, map[string]any{"projects": out})
	})

	mux.HandleFunc("POST /api/jobs", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Project string         `json:"project"`
			Service string         `json:"service"`
			Action  compose.Action `json:"action"`
		}
		if !decodeJSONBody(w, r, &in) {
			return
		}
		job, err := manager.Start(r.Context(), source, in.Project, in.Service, in.Action)
		if err != nil {
			writeRunnerError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, job)
	})

	mux.HandleFunc("GET /api/jobs", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"jobs": manager.Jobs()})
	})

	mux.HandleFunc("GET /api/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		detail, err := manager.Job(r.PathValue("id"))
		if err != nil {
			writeRunnerError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, detail)
	})

	mux.HandleFunc("GET /api/jobs/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		handleJobStream(w, r, manager, r.PathValue("id"))
	})

	mux.HandleFunc("POST /api/jobs/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		job, err := manager.CancelJob(r.PathValue("id"))
		if err != nil {
			writeRunnerError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, job)
	})

	mux.HandleFunc("GET /api/requests", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"requests": manager.Requests()})
	})

	mux.HandleFunc("POST /api/requests/{id}/approve", func(w http.ResponseWriter, r *http.Request) {
		req, job, err := manager.ApproveRequest(r.Context(), r.PathValue("id"))
		if err != nil {
			writeRunnerError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"request": req, "job": job})
	})

	mux.HandleFunc("POST /api/requests/{id}/reject", func(w http.ResponseWriter, r *http.Request) {
		req, err := manager.RejectRequest(r.PathValue("id"))
		if err != nil {
			writeRunnerError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, req)
	})

	return mux
}

func buildAPIProject(p compose.Project) apiProject {
	ap := apiProject{
		Name:            p.Name,
		Alias:           p.Alias,
		Running:         p.Running,
		Total:           p.Total,
		HasBuild:        p.HasBuild,
		HasPullable:     p.HasPullable,
		RebuildCommands: stepLines(p, compose.ActionRebuild, ""),
		RestartCommands: stepLines(p, compose.ActionRestart, ""),
		Services:        make([]apiService, 0, len(p.Services)),
	}
	for _, s := range p.Services {
		ap.Services = append(ap.Services, apiService{
			Service:         s,
			RebuildCommands: stepLines(p, compose.ActionRebuild, s.Name),
			RestartCommands: stepLines(p, compose.ActionRestart, s.Name),
		})
	}
	return ap
}

func stepLines(p compose.Project, action compose.Action, service string) []string {
	steps, err := compose.PlanSteps(p, action, service)
	if err != nil {
		return nil
	}
	out := make([]string, len(steps))
	for i, s := range steps {
		out[i] = s.CommandLine()
	}
	return out
}

func handleJobStream(w http.ResponseWriter, r *http.Request, manager *runner.Manager, id string) {
	if _, err := manager.Job(id); err != nil {
		writeRunnerError(w, err)
		return
	}
	// Clear the HTTP server write deadline so long Docker builds can stream uninterrupted.
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()

	var writeMu sync.Mutex
	writeEvent := func(event string, payload any) error {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, raw); err != nil {
			return err
		}
		return rc.Flush()
	}

	stopKeepAlive := make(chan struct{})
	var keepWG sync.WaitGroup
	keepWG.Go(func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stopKeepAlive:
				return
			case <-r.Context().Done():
				return
			case <-ticker.C:
				writeMu.Lock()
				_, _ = io.WriteString(w, ": keepalive\n\n")
				_ = rc.Flush()
				writeMu.Unlock()
			}
		}
	})

	err := manager.StreamJob(
		r.Context(),
		id,
		func(chunk []byte) error {
			return writeEvent("log", map[string]string{"chunk": string(chunk)})
		},
		func(j runner.Job) error {
			return writeEvent("state", j)
		},
	)

	close(stopKeepAlive)
	keepWG.Wait()

	if err == nil {
		if final, getErr := manager.Job(id); getErr == nil {
			_ = writeEvent("done", final.Job)
		}
	}
}

func (ws *webServer) handleIndex(w http.ResponseWriter, _ *http.Request) {
	nonce := randomBase64(16)
	setCommonHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", strings.Join([]string{
		"default-src 'self'",
		"script-src 'nonce-" + nonce + "' 'strict-dynamic'",
		"style-src 'self'",
		"img-src 'self' data:",
		"connect-src 'self'",
		"object-src 'none'",
		"base-uri 'none'",
		"frame-ancestors 'none'",
		"form-action 'self'",
		"require-trusted-types-for 'script'",
	}, "; "))

	var buf bytes.Buffer
	if err := indexTmpl.Execute(&buf, struct{ Nonce string }{Nonce: nonce}); err != nil {
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (ws *webServer) handleStatic(data []byte, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		setCommonHeaders(w)
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}
}

// withFetchGuard enforces companion security headers and Fetch Metadata
// isolation before authentication so cross-site API requests fail early.
func (ws *webServer) withFetchGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setCommonHeaders(w)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Vary", "Sec-Fetch-Dest, Sec-Fetch-Mode, Sec-Fetch-Site")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
			writeJSONError(w, http.StatusForbidden, "cross-site request rejected")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func setCommonHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
	w.Header().Set("Permissions-Policy", "camera=(), geolocation=(), microphone=()")
	w.Header().Set("Cross-Origin-Opener-Policy", "same-origin-allow-popups")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
}

func (ws *webServer) handleSession(w http.ResponseWriter, r *http.Request) {
	resp := map[string]any{
		"authenticated": false,
		"version":       buildinfo.Version,
		"revision":      buildinfo.Revision,
	}
	if sid, ok := ws.verifySessionCookie(r); ok {
		resp["authenticated"] = true
		resp["csrf_token"] = ws.csrfFor(sid)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (ws *webServer) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !ws.loginLimit.Allow() {
		writeJSONError(w, http.StatusTooManyRequests, "too many sign-in attempts, wait a moment")
		return
	}
	var in struct {
		Token string `json:"token"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	given := sha256.Sum256([]byte(in.Token))
	if subtle.ConstantTimeCompare(given[:], ws.opTokenDigest[:]) != 1 {
		writeJSONError(w, http.StatusUnauthorized, "invalid operator token")
		return
	}
	sid := randomHex(16)
	cookieVal := ws.signSession(sid, ws.now().Add(sessionLifetime))
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    cookieVal,
		Path:     "/",
		MaxAge:   int(sessionLifetime.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   isHTTPS(r),
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"csrf_token":    ws.csrfFor(sid),
	})
}

func (ws *webServer) handleLogout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Clear-Site-Data", `"cookies", "storage", "cache"`)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   isHTTPS(r),
	})
	writeJSON(w, http.StatusOK, map[string]bool{"authenticated": false})
}

func (ws *webServer) requireOperator(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Accept direct Bearer operator token for scripted LAN calls.
		if auth := r.Header.Get("Authorization"); auth != "" {
			scheme, tok, ok := strings.Cut(auth, " ")
			given := sha256.Sum256([]byte(tok))
			if ok && strings.EqualFold(scheme, "Bearer") && len(r.Header.Values("Authorization")) == 1 &&
				subtle.ConstantTimeCompare(given[:], ws.opTokenDigest[:]) == 1 {
				next.ServeHTTP(w, r)
				return
			}
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}

		sid, ok := ws.verifySessionCookie(r)
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "sign in required")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			want := ws.csrfFor(sid)
			got := r.Header.Get("X-CSRF-Token")
			if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
				writeJSONError(w, http.StatusForbidden, "missing or invalid CSRF token")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (ws *webServer) signSession(sid string, expires time.Time) string {
	payload := sid + ":" + strconv.FormatInt(expires.Unix(), 10)
	encoded := base64.RawURLEncoding.EncodeToString([]byte(payload))
	mac := hmac.New(sha256.New, ws.sessionSecret[:])
	_, _ = mac.Write([]byte("session:" + encoded))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return encoded + "." + sig
}

func (ws *webServer) verifySessionCookie(r *http.Request) (string, bool) {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil || cookie.Value == "" {
		return "", false
	}
	encoded, sig, ok := strings.Cut(cookie.Value, ".")
	if !ok || encoded == "" || sig == "" {
		return "", false
	}
	mac := hmac.New(sha256.New, ws.sessionSecret[:])
	_, _ = mac.Write([]byte("session:" + encoded))
	wantSig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(sig), []byte(wantSig)) != 1 {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", false
	}
	sid, expStr, ok := strings.Cut(string(raw), ":")
	if !ok || len(sid) != 32 {
		return "", false
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || ws.now().Unix() >= exp {
		return "", false
	}
	return sid, true
}

func (ws *webServer) csrfFor(sid string) string {
	mac := hmac.New(sha256.New, ws.sessionSecret[:])
	_, _ = mac.Write([]byte("csrf:" + sid))
	return hex.EncodeToString(mac.Sum(nil))
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, out any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON request body")
		return false
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "unexpected trailing data in JSON body")
		return false
	}
	return true
}

func writeRunnerError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, compose.ErrNotFound), errors.Is(err, runner.ErrNotFound):
		writeJSONError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, compose.ErrInvalidAction):
		writeJSONError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, runner.ErrBusy), errors.Is(err, runner.ErrNotPending), errors.Is(err, runner.ErrNotRunning):
		writeJSONError(w, http.StatusConflict, err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "operation failed")
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func randomBase64(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawStdEncoding.EncodeToString(b)
}
