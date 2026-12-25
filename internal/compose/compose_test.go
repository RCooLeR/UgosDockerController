package compose

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/RCooLeR/UgosDockerController/internal/config"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoverAndSelfProtection(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()

	// Project 1: mixed build + image stack.
	appsDir := filepath.Join(root, "10-app")
	appsCompose := filepath.Join(appsDir, "docker-compose.yaml")
	writeFile(t, appsCompose, `
name: ugos-app
services:
  web:
    build:
      context: ./build/web
  redis:
    image: redis:7-alpine
  worker:
    build: ./build/worker
`)

	// Project 2: image-only stack.
	cacheDir := filepath.Join(root, "20-tools")
	cacheCompose := filepath.Join(cacheDir, "docker-compose.yaml")
	writeFile(t, cacheCompose, `
name: ugos-tools
services:
  whoami:
    image: traefik/whoami:latest
`)

	// Project 3: static stopped stack with 0 containers.
	stoppedDir := filepath.Join(root, "30-site")
	stoppedCompose := filepath.Join(stoppedDir, "docker-compose.yaml")
	writeFile(t, stoppedCompose, `
services:
  site:
    build: ./build/site
`)

	// Self stack (proxy): should be auto-blocked by hostname + container prefix.
	proxyDir := filepath.Join(root, "00-proxy")
	proxyCompose := filepath.Join(proxyDir, "docker-compose.yaml")
	writeFile(t, proxyCompose, "services:\n  ctrl:\n    build: .\n")

	// Outside stack: outside projects_root -> must be ignored.
	outCompose := filepath.Join(outside, "docker-compose.yaml")
	writeFile(t, outCompose, "services:\n  rogue:\n    image: alpine\n")

	fakeContainers := []rawContainer{
		{
			ID:     "111111111111aaaa",
			Names:  []string{"/app-web"},
			Image:  "app-web",
			State:  "running",
			Status: "Up 2 hours",
			Labels: map[string]string{
				"com.docker.compose.project":              "app",
				"com.docker.compose.service":              "web",
				"com.docker.compose.project.working_dir":  appsDir,
				"com.docker.compose.project.config_files": appsCompose,
			},
		},
		{
			ID:     "222222222222bbbb",
			Names:  []string{"/app-redis"},
			Image:  "redis:7-alpine",
			State:  "exited",
			Status: "Exited (1) 5 minutes ago",
			Labels: map[string]string{
				"com.docker.compose.project":              "app",
				"com.docker.compose.service":              "redis",
				"com.docker.compose.project.working_dir":  appsDir,
				"com.docker.compose.project.config_files": appsCompose,
			},
		},
		{
			ID:     "333333333333cccc",
			Names:  []string{"/tools-whoami"},
			Image:  "traefik/whoami:latest",
			State:  "running",
			Status: "Up 3 days",
			Labels: map[string]string{
				"com.docker.compose.project":              "tools",
				"com.docker.compose.service":              "whoami",
				"com.docker.compose.project.working_dir":  cacheDir,
				"com.docker.compose.project.config_files": cacheCompose,
			},
		},
		{
			ID:     "deadbeef00001234",
			Names:  []string{"/ugos-docker-controller"},
			Image:  "proxy-ugos-docker-controller",
			State:  "running",
			Status: "Up 1 hour",
			Labels: map[string]string{
				"com.docker.compose.project":              "proxy",
				"com.docker.compose.service":              "ugos-docker-controller",
				"com.docker.compose.project.working_dir":  proxyDir,
				"com.docker.compose.project.config_files": proxyCompose,
			},
		},
		{
			ID:     "444444444444dddd",
			Names:  []string{"/rogue"},
			Image:  "alpine",
			State:  "running",
			Status: "Up 1 minute",
			Labels: map[string]string{
				"com.docker.compose.project":              "rogue",
				"com.docker.compose.service":              "rogue",
				"com.docker.compose.project.working_dir":  outside,
				"com.docker.compose.project.config_files": outCompose,
			},
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_ping":
			_, _ = w.Write([]byte("OK"))
		case "/containers/json":
			_ = json.NewEncoder(w).Encode(fakeContainers)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := config.Config{
		ProjectsRoot:      root,
		OperatorTokenFile: filepath.Join(root, "op.key"),
		Projects: []config.ProjectConfig{
			{Alias: "site", Name: "site", Path: stoppedDir, ComposeFile: "docker-compose.yaml"},
		},
	}
	cfg.ApplyDefaults()

	d := NewDiscoverer(cfg, NewClientWithHTTP(srv.URL, srv.Client()))
	d.hostname = func() (string, error) { return "deadbeef0000", nil }

	if err := d.Ping(t.Context()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	list, err := d.List(t.Context())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("expected 3 projects (app, site, tools), got %d: %+v", len(list), list)
	}
	if list[0].Alias != "app" || list[1].Alias != "site" || list[2].Alias != "tools" {
		t.Fatalf("unexpected project order/names: %s, %s, %s", list[0].Alias, list[1].Alias, list[2].Alias)
	}

	app := list[0]
	if !app.HasBuild || !app.HasPullable || app.Running != 1 || app.Total != 2 || len(app.Services) != 3 {
		t.Fatalf("unexpected app summary: %+v", app)
	}
	// worker is declared in YAML with build: but has 0 containers yet -> still discovered.
	if app.Services[2].Name != "worker" || !app.Services[2].HasBuild || app.Services[2].Total != 0 {
		t.Fatalf("worker service not parsed from YAML: %+v", app.Services[2])
	}

	if _, err := d.Get(t.Context(), "proxy"); err != ErrNotFound {
		t.Fatalf("self stack 'proxy' was not blocked: %v", err)
	}
	if _, err := d.Get(t.Context(), "rogue"); err != ErrNotFound {
		t.Fatalf("outside stack 'rogue' was not excluded: %v", err)
	}
}

func TestPlanSteps(t *testing.T) {
	p := Project{
		Name:         "app",
		Alias:        "app",
		WorkingDir:   "/volume1/docker/10-app",
		ComposeFiles: []string{"/volume1/docker/10-app/docker-compose.yaml"},
		HasBuild:     true,
		HasPullable:  true,
		Services: []Service{
			{Name: "web", HasBuild: true},
			{Name: "redis", Image: "redis:7-alpine", HasBuild: false},
		},
	}

	base := []string{"compose", "--project-name", "app", "--project-directory", "/volume1/docker/10-app", "--file", "/volume1/docker/10-app/docker-compose.yaml"}
	with := func(extra ...string) []string { return append(slices.Clone(base), extra...) }

	// 1. Rebuild single buildable service: build --pull --no-cache + up --detach --force-recreate --no-build --no-deps.
	steps, err := PlanSteps(p, ActionRebuild, "web")
	if err != nil || len(steps) != 2 {
		t.Fatalf("rebuild buildable service: %+v %v", steps, err)
	}
	if !slices.Equal(steps[0].Args, with("build", "--pull", "--no-cache", "web")) ||
		!slices.Equal(steps[1].Args, with("up", "--detach", "--force-recreate", "--no-build", "--no-deps", "web")) {
		t.Fatalf("unexpected buildable service steps: %+v", steps)
	}

	// 2. Rebuild single image-only service: pull + up --detach --force-recreate --no-build --no-deps.
	steps, err = PlanSteps(p, ActionRebuild, "redis")
	if err != nil || len(steps) != 2 {
		t.Fatalf("rebuild image service: %+v %v", steps, err)
	}
	if !slices.Equal(steps[0].Args, with("pull", "redis")) ||
		!slices.Equal(steps[1].Args, with("up", "--detach", "--force-recreate", "--no-build", "--no-deps", "redis")) {
		t.Fatalf("unexpected image service steps: %+v", steps)
	}

	// 3. Rebuild whole mixed project: pull --ignore-buildable + build --pull --no-cache + up --detach --force-recreate --no-build.
	steps, err = PlanSteps(p, ActionRebuild, "")
	if err != nil || len(steps) != 3 {
		t.Fatalf("rebuild project: %+v %v", steps, err)
	}
	if !slices.Equal(steps[0].Args, with("pull", "--ignore-buildable")) ||
		!slices.Equal(steps[1].Args, with("build", "--pull", "--no-cache")) ||
		!slices.Equal(steps[2].Args, with("up", "--detach", "--force-recreate", "--no-build")) {
		t.Fatalf("unexpected project steps: %+v", steps)
	}

	// 4. Restart single service and whole project.
	steps, err = PlanSteps(p, ActionRestart, "web")
	if err != nil || len(steps) != 1 || !slices.Equal(steps[0].Args, with("restart", "web")) {
		t.Fatalf("restart service: %+v %v", steps, err)
	}
	steps, err = PlanSteps(p, ActionRestart, "")
	if err != nil || len(steps) != 1 || !slices.Equal(steps[0].Args, with("restart")) {
		t.Fatalf("restart project: %+v %v", steps, err)
	}

	// 5. Unknown service refused.
	if _, err := PlanSteps(p, ActionRebuild, "missing"); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound for unknown service, got %v", err)
	}
}
