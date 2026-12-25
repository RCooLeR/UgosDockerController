package httpapi

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMCPReadOnlyAndRequestFlow(t *testing.T) {
	cfg, mgr, opToken, agentKey := testHarness(t, true)
	handler, err := Public(cfg, mgr)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()

	callMCP := func(key, path, method, params string, wantStatus int) string {
		t.Helper()
		payload := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"%s","params":%s}`, method, params)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+path, strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/json")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != wantStatus {
			t.Fatalf("MCP %s status=%d want=%d body=%s", method, resp.StatusCode, wantStatus, string(raw))
		}
		text := string(raw)
		for _, forbidden := range []string{opToken, agentKey, "10-apps/docker-compose.yaml"} {
			if strings.Contains(text, forbidden) {
				t.Fatalf("private value leaked into MCP response: %s", text)
			}
		}
		return text
	}

	callMCP("wrong", "/mcp", "tools/list", "{}", http.StatusUnauthorized)
	callMCP(agentKey, "/mcp?x=1", "tools/list", "{}", http.StatusForbidden)

	tools := callMCP(agentKey, "/mcp", "tools/list", "{}", http.StatusOK)
	for _, name := range []string{"list_projects", "get_project", "list_jobs", "get_job", "request_action", "get_request"} {
		if !strings.Contains(tools, name) {
			t.Fatalf("missing tool %q in %s", name, tools)
		}
	}

	listed := callMCP(agentKey, "/mcp", "tools/call", `{"name":"list_projects","arguments":{}}`, http.StatusOK)
	if !strings.Contains(listed, `"project":"apps"`) || !strings.Contains(listed, `"has_build":true`) {
		t.Fatalf("unexpected list_projects: %s", listed)
	}

	got := callMCP(agentKey, "/mcp", "tools/call", `{"name":"get_project","arguments":{"project":"apps"}}`, http.StatusOK)
	if !strings.Contains(got, `"apps-web"`) || !strings.Contains(got, `"running":2`) {
		t.Fatalf("unexpected get_project: %s", got)
	}

	// Request queues without running any job.
	queued := callMCP(agentKey, "/mcp", "tools/call", `{"name":"request_action","arguments":{"project":"apps","service":"web","action":"rebuild"}}`, http.StatusOK)
	if !strings.Contains(queued, `"state":"pending"`) || len(mgr.Jobs()) != 0 {
		t.Fatalf("request_action should queue only: %s jobs=%d", queued, len(mgr.Jobs()))
	}
}

func TestMCPReadOnlyHidesRequestTools(t *testing.T) {
	cfg, mgr, _, agentKey := testHarness(t, false)
	handler, err := Public(cfg, mgr)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	req.Header.Set("Authorization", "Bearer "+agentKey)
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || strings.Contains(string(raw), "request_action") {
		t.Fatalf("read-only agent saw request_action: %s", string(raw))
	}
}
