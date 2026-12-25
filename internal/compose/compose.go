// Package compose discovers Docker Compose projects directly from the Docker
// Engine API and their read-only Compose files under projects_root, and builds
// safe, fixed docker compose command sequences for rebuilding or restarting
// either an entire project or a single service.
package compose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/RCooLeR/UgosDockerController/internal/config"
)

// Action names a supported Compose operation.
type Action string

const (
	ActionRebuild Action = "rebuild"
	ActionRestart Action = "restart"
)

// ErrNotFound reports an unknown or blocked project or service.
var ErrNotFound = errors.New("project or service not found")

// ErrInvalidAction reports an unsupported action or invalid target.
var ErrInvalidAction = errors.New("invalid action or target")

const (
	maxDockerBody  = 32 << 20
	maxComposeFile = 1 << 20
)

var (
	validIdent = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,95}$")
	hexPrefix  = regexp.MustCompile("^[a-f0-9]{12,64}$")
)

// Container is the sanitized runtime view of one container in a service.
type Container struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Service string `json:"service"`
	Image   string `json:"image"`
	State   string `json:"state"`
	Status  string `json:"status"`
	Created int64  `json:"created"`
}

// Service is one Compose service and its current containers.
type Service struct {
	Name       string      `json:"name"`
	Image      string      `json:"image,omitempty"`
	HasBuild   bool        `json:"has_build"`
	Containers []Container `json:"containers"`
	Running    int         `json:"running"`
	Total      int         `json:"total"`
}

// Project is one discovered or configured Compose project.
type Project struct {
	Name         string    `json:"name"`
	Alias        string    `json:"alias"`
	WorkingDir   string    `json:"working_dir"`
	ComposeFiles []string  `json:"compose_files"`
	Services     []Service `json:"services"`
	Running      int       `json:"running"`
	Total        int       `json:"total"`
	HasBuild     bool      `json:"has_build"`
	HasPullable  bool      `json:"has_pullable"`
}

// Step is one docker CLI invocation in a planned operation.
type Step struct {
	Name string   `json:"name"`
	Args []string `json:"args"`
}

// CommandLine formats one step for operator display.
func (s Step) CommandLine() string {
	return "docker " + strings.Join(s.Args, " ")
}

// rawContainer mirrors the relevant fields of Docker GET /containers/json?all=1.
type rawContainer struct {
	ID      string            `json:"Id"`
	Names   []string          `json:"Names"`
	Image   string            `json:"Image"`
	State   string            `json:"State"`
	Status  string            `json:"Status"`
	Created int64             `json:"Created"`
	Labels  map[string]string `json:"Labels"`
}

// Client is a minimal read-only Docker Engine HTTP client over a Unix socket.
type Client struct {
	http *http.Client
	base string
}

// NewClient connects to the Docker Engine over a local Unix socket.
func NewClient(socket string) *Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		MaxIdleConns:       4,
		IdleConnTimeout:    30 * time.Second,
		DisableCompression: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socket)
		},
	}
	return &Client{
		http: &http.Client{
			Transport:     transport,
			Timeout:       15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		base: "http://docker",
	}
}

// NewClientWithHTTP builds a Client against a custom HTTP endpoint, for tests.
func NewClientWithHTTP(baseURL string, hc *http.Client) *Client {
	return &Client{
		http: hc,
		base: strings.TrimRight(baseURL, "/"),
	}
}

// Ping verifies that the Docker Engine answers on GET /_ping.
func (c *Client) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/_ping", nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("docker ping: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("docker ping: HTTP %d", resp.StatusCode)
	}
	return nil
}

func (c *Client) containers(ctx context.Context) ([]rawContainer, error) {
	u := c.base + "/containers/json?" + url.Values{"all": {"1"}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker list containers: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("docker list containers: HTTP %d", resp.StatusCode)
	}
	var list []rawContainer
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxDockerBody)).Decode(&list); err != nil {
		return nil, fmt.Errorf("docker list containers: decode: %w", err)
	}
	return list, nil
}

// Discoverer resolves allowed Compose projects from Docker Engine + Compose files.
type Discoverer struct {
	cfg      config.Config
	docker   *Client
	hostname func() (string, error)
}

// NewDiscoverer creates a Discoverer backed by cfg and docker.
func NewDiscoverer(cfg config.Config, docker *Client) *Discoverer {
	return &Discoverer{
		cfg:      cfg,
		docker:   docker,
		hostname: os.Hostname,
	}
}

// Ping checks Docker Engine connectivity.
func (d *Discoverer) Ping(ctx context.Context) error {
	return d.docker.Ping(ctx)
}

// List discovers all non-blocked Compose projects confined to ProjectsRoot.
func (d *Discoverer) List(ctx context.Context) ([]Project, error) {
	containers, err := d.docker.containers(ctx)
	if err != nil {
		return nil, err
	}
	rootReal, err := filepath.EvalSymlinks(d.cfg.ProjectsRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve projects_root: %w", err)
	}
	info, err := os.Stat(rootReal)
	if err != nil || !info.IsDir() {
		return nil, errors.New("projects_root is not an accessible directory")
	}

	// Build self-blocked project set from config, own container hostname, and reserved container prefix.
	blocked := map[string]bool{strings.ToLower(config.Name): true}
	for _, b := range d.cfg.BlockedProjects {
		blocked[strings.ToLower(b)] = true
	}
	host := ""
	if d.hostname != nil {
		if h, err := d.hostname(); err == nil {
			host = strings.ToLower(strings.TrimSpace(h))
		}
	}
	for _, rc := range containers {
		proj := rc.Labels["com.docker.compose.project"]
		if proj == "" {
			continue
		}
		if hexPrefix.MatchString(host) && strings.HasPrefix(strings.ToLower(rc.ID), host) {
			blocked[strings.ToLower(proj)] = true
		}
		for _, n := range rc.Names {
			clean := strings.ToLower(strings.TrimPrefix(n, "/"))
			if clean == config.Name || strings.HasPrefix(clean, config.Name+"-") || strings.HasPrefix(clean, config.Name+"_") {
				blocked[strings.ToLower(proj)] = true
			}
		}
	}

	type grouped struct {
		name         string
		alias        string
		workingDir   string
		composeFiles []string
		containers   []Container
	}
	byName := map[string]*grouped{}

	// Seed static projects from config first so aliases and stopped projects always exist.
	for _, sp := range d.cfg.Projects {
		if blocked[strings.ToLower(sp.Name)] || blocked[strings.ToLower(sp.Alias)] {
			continue
		}
		file := filepath.Join(sp.Path, sp.ComposeFile)
		if !confinedFile(rootReal, sp.Path, file) {
			continue
		}
		alias := sp.Alias
		if alias == "" {
			alias = sp.Name
		}
		byName[sp.Name] = &grouped{
			name:         sp.Name,
			alias:        alias,
			workingDir:   sp.Path,
			composeFiles: []string{file},
		}
	}

	// Merge containers discovered from Docker Engine.
	for _, rc := range containers {
		proj := rc.Labels["com.docker.compose.project"]
		if proj == "" || !validIdent.MatchString(proj) || blocked[strings.ToLower(proj)] {
			continue
		}
		g := byName[proj]
		if g == nil {
			dir := filepath.Clean(rc.Labels["com.docker.compose.project.working_dir"])
			files := parseConfigFiles(dir, rc.Labels["com.docker.compose.project.config_files"])
			if !confinedProject(rootReal, dir, files) {
				continue
			}
			g = &grouped{
				name:         proj,
				alias:        proj,
				workingDir:   dir,
				composeFiles: files,
			}
			byName[proj] = g
		}
		cname := rc.ID
		if len(rc.Names) > 0 {
			cname = strings.TrimPrefix(rc.Names[0], "/")
		}
		shortID := rc.ID
		if len(shortID) > 12 {
			shortID = shortID[:12]
		}
		g.containers = append(g.containers, Container{
			ID:      shortID,
			Name:    cname,
			Service: rc.Labels["com.docker.compose.service"],
			Image:   rc.Image,
			State:   rc.State,
			Status:  rc.Status,
			Created: rc.Created,
		})
	}

	projects := make([]Project, 0, len(byName))
	for _, g := range byName {
		p := assembleProject(g.name, g.alias, g.workingDir, g.composeFiles, g.containers)
		projects = append(projects, p)
	}
	slices.SortFunc(projects, func(a, b Project) int {
		return strings.Compare(a.Alias, b.Alias)
	})
	return projects, nil
}

// Get resolves one project by exact alias or Compose project name.
func (d *Discoverer) Get(ctx context.Context, target string) (Project, error) {
	if !validIdent.MatchString(target) {
		return Project{}, ErrNotFound
	}
	list, err := d.List(ctx)
	if err != nil {
		return Project{}, err
	}
	for _, p := range list {
		if p.Alias == target || p.Name == target {
			return p, nil
		}
	}
	return Project{}, ErrNotFound
}

func parseConfigFiles(workingDir, raw string) []string {
	var out []string
	if strings.TrimSpace(raw) != "" {
		for _, part := range strings.Split(raw, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			if !filepath.IsAbs(part) {
				part = filepath.Join(workingDir, part)
			}
			out = append(out, filepath.Clean(part))
		}
		return out
	}
	for _, candidate := range []string{"docker-compose.yaml", "docker-compose.yml", "compose.yaml", "compose.yml"} {
		full := filepath.Join(workingDir, candidate)
		if st, err := os.Stat(full); err == nil && st.Mode().IsRegular() {
			return []string{full}
		}
	}
	return nil
}

func confinedProject(rootReal, workingDir string, files []string) bool {
	if workingDir == "" || len(files) == 0 {
		return false
	}
	for _, f := range files {
		if !confinedFile(rootReal, workingDir, f) {
			return false
		}
	}
	return true
}

func confinedFile(rootReal, workingDir, file string) bool {
	dirReal, err := filepath.EvalSymlinks(workingDir)
	if err != nil || !isSubPath(rootReal, dirReal) {
		return false
	}
	dirInfo, err := os.Stat(dirReal)
	if err != nil || !dirInfo.IsDir() {
		return false
	}
	fileReal, err := filepath.EvalSymlinks(file)
	if err != nil || !isSubPath(rootReal, fileReal) {
		return false
	}
	fileInfo, err := os.Stat(fileReal)
	return err == nil && fileInfo.Mode().IsRegular()
}

func isSubPath(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

type composeSpec struct {
	Services map[string]struct {
		Image string `yaml:"image"`
		Build any    `yaml:"build"`
	} `yaml:"services"`
}

func assembleProject(name, alias, workingDir string, composeFiles []string, containers []Container) Project {
	svcMap := map[string]*Service{}
	for _, file := range composeFiles {
		spec, err := readComposeSpec(file)
		if err != nil {
			continue
		}
		for svcName, def := range spec.Services {
			if !validIdent.MatchString(svcName) {
				continue
			}
			svc := svcMap[svcName]
			if svc == nil {
				svc = &Service{Name: svcName, Containers: []Container{}}
				svcMap[svcName] = svc
			}
			if def.Image != "" {
				svc.Image = def.Image
			}
			if def.Build != nil {
				svc.HasBuild = true
			}
		}
	}

	for _, c := range containers {
		svcName := c.Service
		if svcName == "" {
			svcName = c.Name
		}
		svc := svcMap[svcName]
		if svc == nil {
			svc = &Service{Name: svcName, Image: c.Image, Containers: []Container{}}
			svcMap[svcName] = svc
		}
		if svc.Image == "" {
			svc.Image = c.Image
		}
		svc.Containers = append(svc.Containers, c)
		svc.Total++
		if strings.EqualFold(c.State, "running") {
			svc.Running++
		}
	}

	services := make([]Service, 0, len(svcMap))
	p := Project{
		Name:         name,
		Alias:        alias,
		WorkingDir:   workingDir,
		ComposeFiles: slices.Clone(composeFiles),
	}
	for _, svc := range svcMap {
		slices.SortFunc(svc.Containers, func(a, b Container) int {
			return strings.Compare(a.Name, b.Name)
		})
		services = append(services, *svc)
		p.Running += svc.Running
		p.Total += svc.Total
		if svc.HasBuild {
			p.HasBuild = true
		} else if svc.Image != "" {
			p.HasPullable = true
		}
	}
	slices.SortFunc(services, func(a, b Service) int {
		return strings.Compare(a.Name, b.Name)
	})
	p.Services = services
	return p
}

func readComposeSpec(filename string) (composeSpec, error) {
	f, err := os.Open(filename)
	if err != nil {
		return composeSpec{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxComposeFile+1))
	if err != nil || len(data) > maxComposeFile {
		return composeSpec{}, errors.New("compose file unreadable or too large")
	}
	var spec composeSpec
	if err := yaml.Unmarshal(data, &spec); err != nil {
		return composeSpec{}, err
	}
	return spec, nil
}

// PlanSteps constructs the exact, fixed docker compose commands for an action.
// No arbitrary flags or shell interpolation are ever used.
func PlanSteps(p Project, action Action, service string) ([]Step, error) {
	if !validIdent.MatchString(p.Name) || p.WorkingDir == "" || len(p.ComposeFiles) == 0 {
		return nil, ErrInvalidAction
	}
	var target *Service
	if service != "" {
		if !validIdent.MatchString(service) {
			return nil, ErrNotFound
		}
		for i := range p.Services {
			if p.Services[i].Name == service {
				target = &p.Services[i]
				break
			}
		}
		if target == nil {
			return nil, ErrNotFound
		}
	}

	base := []string{"compose", "--project-name", p.Name, "--project-directory", p.WorkingDir}
	for _, f := range p.ComposeFiles {
		base = append(base, "--file", f)
	}
	with := func(extra ...string) []string {
		return append(slices.Clone(base), extra...)
	}

	switch action {
	case ActionRestart:
		if target != nil {
			return []Step{{Name: "restart", Args: with("restart", target.Name)}}, nil
		}
		return []Step{{Name: "restart", Args: with("restart")}}, nil

	case ActionRebuild:
		if target != nil {
			if target.HasBuild {
				return []Step{
					{Name: "build", Args: with("build", "--pull", "--no-cache", target.Name)},
					{Name: "up", Args: with("up", "--detach", "--force-recreate", "--no-build", "--no-deps", target.Name)},
				}, nil
			}
			return []Step{
				{Name: "pull", Args: with("pull", target.Name)},
				{Name: "up", Args: with("up", "--detach", "--force-recreate", "--no-build", "--no-deps", target.Name)},
			}, nil
		}
		var steps []Step
		if p.HasPullable || !p.HasBuild {
			steps = append(steps, Step{Name: "pull", Args: with("pull", "--ignore-buildable")})
		}
		if p.HasBuild {
			steps = append(steps, Step{Name: "build", Args: with("build", "--pull", "--no-cache")})
		}
		steps = append(steps, Step{Name: "up", Args: with("up", "--detach", "--force-recreate", "--no-build")})
		return steps, nil

	default:
		return nil, ErrInvalidAction
	}
}
