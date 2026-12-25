package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RCooLeR/UgosDockerController/internal/config"
)

func TestLocalServiceLifecycle(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	projectsDir := filepath.Join(root, "projects")
	if err := os.MkdirAll(projectsDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Start a fake Docker Engine on a local Unix socket.
	dockerSock := filepath.Join(root, "docker.sock")
	dockerListener, err := net.Listen("unix", dockerSock)
	if err != nil {
		t.Fatal(err)
	}
	dockerSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_ping":
			_, _ = w.Write([]byte("OK"))
		case "/containers/json":
			_, _ = w.Write([]byte("[]"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	go func() { _ = dockerSrv.Serve(dockerListener) }()
	t.Cleanup(func() { _ = dockerSrv.Close() })

	opFile := filepath.Join(root, "operator.key")
	devFile := filepath.Join(root, "developer.key")
	if err := os.WriteFile(opFile, []byte("operator-token-for-test"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(devFile, []byte(strings.Repeat("x", 40)), 0600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{
		DockerSocket:      dockerSock,
		ProjectsRoot:      projectsDir,
		StateDir:          stateDir,
		OperatorTokenFile: opFile,
		BlockedProjects:   []string{"proxy"},
		Agents: []config.Agent{
			{Name: "developer", KeyFile: devFile},
		},
	}
	cfgPath := filepath.Join(root, "config.json")
	raw, _ := json.Marshal(cfg)
	if err := os.WriteFile(cfgPath, raw, 0600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("UGOS_DOCKER_CONTROLLER_CONFIG", cfgPath)
	avail, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("UGOS_DOCKER_CONTROLLER_LISTEN", avail.Addr().String())
	_ = avail.Close()

	if err := Run(t.Context(), []string{"check"}, io.Discard); err != nil {
		t.Fatalf("check failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, []string{"serve"}, io.Discard) }()

	tick := time.NewTicker(15 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			t.Fatalf("serve stopped early: %v", err)
		case <-ctx.Done():
			t.Fatal("service did not become ready")
		case <-tick.C:
			if Run(ctx, []string{"healthcheck"}, io.Discard) == nil {
				goto ready
			}
		}
	}
ready:
	var out bytes.Buffer
	if err := Run(ctx, []string{"projects"}, &out); err != nil {
		t.Fatalf("projects CLI failed: %v", err)
	}
	if !strings.Contains(out.String(), "PROJECT") {
		t.Fatalf("unexpected projects output: %s", out.String())
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("shutdown error: %v", err)
	}
}

func TestInvalidAddress(t *testing.T) {
	for _, addr := range []string{"nas.example:53", "127.0.0.1:0", "127.0.0.1:99000", "0.0.0.0:abc"} {
		t.Setenv("UGOS_DOCKER_CONTROLLER_LISTEN", addr)
		if _, _, err := listenAddress(); err == nil {
			t.Fatalf("accepted invalid address %q", addr)
		}
	}
}
