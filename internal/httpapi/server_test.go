package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/RCooLeR/UgosDockerController/internal/compose"
	"github.com/RCooLeR/UgosDockerController/internal/config"
	"github.com/RCooLeR/UgosDockerController/internal/runner"
)

type stubDiscovery struct {
	projects []compose.Project
	pingErr  error
}

func (s *stubDiscovery) Ping(context.Context) error { return s.pingErr }
func (s *stubDiscovery) List(context.Context) ([]compose.Project, error) {
	return slices.Clone(s.projects), nil
}
func (s *stubDiscovery) Get(_ context.Context, name string) (compose.Project, error) {
	for _, p := range s.projects {
		if p.Alias == name || p.Name == name {
			return p, nil
		}
	}
	return compose.Project{}, compose.ErrNotFound
}

func testHarness(t *testing.T, allowRequests bool) (config.Config, *runner.Manager, string, string) {
	t.Helper()
	dir := t.TempDir()
	opToken := "operator-secret-token-2026"
	agentKey := strings.Repeat("k", 40)
	opFile := filepath.Join(dir, "operator.key")
	devFile := filepath.Join(dir, "developer.key")
	if err := os.WriteFile(opFile, []byte(opToken+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(devFile, []byte(agentKey+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		ProjectsRoot:      dir,
		StateDir:          dir,
		OperatorTokenFile: opFile,
		Agents: []config.Agent{
			{Name: "developer", KeyFile: devFile, AllowRequests: allowRequests},
		},
	}
	cfg.ApplyDefaults()

	disc := &stubDiscovery{
		projects: []compose.Project{
			{
				Name:         "apps",
				Alias:        "apps",
				WorkingDir:   filepath.Join(dir, "10-apps"),
				ComposeFiles: []string{filepath.Join(dir, "10-apps", "docker-compose.yaml")},
				Running:      2,
				Total:        2,
				HasBuild:     true,
				HasPullable:  true,
				Services: []compose.Service{
					{
						Name:     "web",
						HasBuild: true,
						Running:  1,
						Total:    1,
						Containers: []compose.Container{
							{ID: "aaa111222333", Name: "apps-web", Service: "web", State: "running", Status: "Up 2h"},
						},
					},
					{
						Name:     "redis",
						Image:    "redis:7-alpine",
						HasBuild: false,
						Running:  1,
						Total:    1,
						Containers: []compose.Container{
							{ID: "bbb111222333", Name: "apps-redis", Service: "redis", State: "running", Status: "Up 2h"},
						},
					},
				},
			},
		},
	}

	execFn := func(_ context.Context, _ string, args []string, out io.Writer) error {
		_, _ = io.WriteString(out, "ran: "+strings.Join(args, " ")+"\n")
		return nil
	}
	mgr := runner.New(disc, execFn)
	t.Cleanup(mgr.Close)
	return cfg, mgr, opToken, agentKey
}

func TestWebUIAuthCSRFAndRebuildFlow(t *testing.T) {
	cfg, mgr, opToken, _ := testHarness(t, true)
	handler, err := Public(cfg, mgr)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	// Index serves strict CSP nonce + security headers.
	resp, err := client.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "require-trusted-types-for 'script'") ||
		resp.Header.Get("X-Frame-Options") != "DENY" || !strings.Contains(string(body), `nonce="`) {
		t.Fatalf("unexpected index response: status=%d csp=%q", resp.StatusCode, resp.Header.Get("Content-Security-Policy"))
	}

	// Unauthenticated API calls are refused.
	resp, _ = client.Get(srv.URL + "/api/projects")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 before login, got %d", resp.StatusCode)
	}

	// Cross-site Fetch Metadata is rejected before auth.
	crossReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/api/projects", nil)
	crossReq.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, _ = client.Do(crossReq)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-site request, got %d", resp.StatusCode)
	}

	// Login with operator token succeeds and returns CSRF token.
	resp, err = client.Post(srv.URL+"/api/login", "application/json", strings.NewReader(`{"token":"`+opToken+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	var loginRes struct {
		Authenticated bool   `json:"authenticated"`
		CSRFToken     string `json:"csrf_token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&loginRes)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !loginRes.Authenticated || loginRes.CSRFToken == "" {
		t.Fatalf("login failed: status=%d res=%+v", resp.StatusCode, loginRes)
	}

	// POST without CSRF token is rejected.
	resp, _ = client.Post(srv.URL+"/api/jobs", "application/json", strings.NewReader(`{"project":"apps","service":"web","action":"rebuild"}`))
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 without CSRF token, got %d", resp.StatusCode)
	}

	// POST with CSRF token starts rebuild job.
	jobReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/api/jobs", strings.NewReader(`{"project":"apps","service":"web","action":"rebuild"}`))
	jobReq.Header.Set("Content-Type", "application/json")
	jobReq.Header.Set("X-CSRF-Token", loginRes.CSRFToken)
	resp, err = client.Do(jobReq)
	if err != nil {
		t.Fatal(err)
	}
	var job runner.Job
	_ = json.NewDecoder(resp.Body).Decode(&job)
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted || job.ID == "" {
		t.Fatalf("start job failed: status=%d job=%+v", resp.StatusCode, job)
	}

	// Stream job output via SSE until done.
	resp, err = client.Get(srv.URL + "/api/jobs/" + job.ID + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	sseBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	sseText := string(sseBytes)
	if resp.StatusCode != http.StatusOK || !strings.Contains(sseText, "event: log") || !strings.Contains(sseText, "event: done") || !strings.Contains(sseText, "build --pull --no-cache web") {
		t.Fatalf("unexpected SSE stream: %s", sseText)
	}

	// Logout clears session and sends Clear-Site-Data.
	logoutReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/api/logout", strings.NewReader(`{}`))
	logoutReq.Header.Set("X-CSRF-Token", loginRes.CSRFToken)
	resp, _ = client.Do(logoutReq)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Clear-Site-Data"), "cookies") {
		t.Fatalf("logout failed: status=%d header=%q", resp.StatusCode, resp.Header.Get("Clear-Site-Data"))
	}
}

func TestCLIUnixSocketFlow(t *testing.T) {
	cfg, mgr, _, _ := testHarness(t, true)
	listener, err := net.Listen("unix", Socket(cfg.StateDir))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: LocalOperator(mgr)}
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(func() { _ = srv.Close() })

	var out bytes.Buffer
	if err := RunCLI(t.Context(), cfg.StateDir, []string{"projects"}, &out); err != nil {
		t.Fatalf("cli projects: %v", err)
	}
	if !strings.Contains(out.String(), "apps") || !strings.Contains(out.String(), "web(build 1/1)") {
		t.Fatalf("unexpected projects output:\n%s", out.String())
	}

	out.Reset()
	if err := RunCLI(t.Context(), cfg.StateDir, []string{"rebuild", "apps", "web"}, &out); err != nil {
		t.Fatalf("cli rebuild: %v", err)
	}
	if !strings.Contains(out.String(), "build --pull --no-cache web") || !strings.Contains(out.String(), "up --detach --force-recreate --no-build --no-deps web") {
		t.Fatalf("unexpected rebuild output:\n%s", out.String())
	}

	// Queue an MCP request and approve it via CLI.
	req, err := mgr.CreateRequest(t.Context(), "developer", "apps", "redis", compose.ActionRestart)
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := RunCLI(t.Context(), cfg.StateDir, []string{"approve", req.ID}, &out); err != nil {
		t.Fatalf("cli approve: %v", err)
	}
	if !strings.Contains(out.String(), "restart redis") {
		t.Fatalf("unexpected approve output:\n%s", out.String())
	}
}
