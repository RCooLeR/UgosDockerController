package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sampleConfig() Config {
	c := Config{
		ProjectsRoot:      "/volume1/docker",
		OperatorTokenFile: "/secrets/operator.key",
		BlockedProjects:   []string{"proxy", "system"},
		Projects: []ProjectConfig{
			{Name: "demo", Path: "/volume1/docker/demo"},
		},
		Agents: []Agent{
			{Name: "developer", KeyFile: "/secrets/developer.key"},
		},
	}
	c.ApplyDefaults()
	return c
}

func TestValidate(t *testing.T) {
	c := sampleConfig()
	if err := c.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if c.DockerSocket != DefaultDockerSocket || c.StateDir != DefaultStateDir || c.Projects[0].Alias != "demo" || c.Projects[0].ComposeFile != DefaultComposeFile {
		t.Fatalf("defaults not applied: %+v", c)
	}
	if !c.IsBlocked("proxy") || !c.IsBlocked("PROXY") || !c.IsBlocked(Name) || c.IsBlocked("demo") {
		t.Fatal("blocklist check failed")
	}
	if !c.Agents[0].AllowsProject("demo", "demo") {
		t.Fatal("empty project list should allow all projects")
	}
	scoped := Agent{Name: "narrow", Projects: []string{"demo"}}
	if !scoped.AllowsProject("demo", "demo") || scoped.AllowsProject("other", "other") {
		t.Fatal("scoped agent project allowlist failed")
	}

	cases := map[string]func(*Config){
		"root slash":        func(c *Config) { c.ProjectsRoot = "/" },
		"relative root":     func(c *Config) { c.ProjectsRoot = "docker" },
		"traversal root":    func(c *Config) { c.ProjectsRoot = "/volume1/../etc" },
		"missing token":     func(c *Config) { c.OperatorTokenFile = "" },
		"project outside":   func(c *Config) { c.Projects[0].Path = "/etc/demo" },
		"project is root":   func(c *Config) { c.Projects[0].Path = "/volume1/docker" },
		"project blocked":   func(c *Config) { c.Projects[0].Name = "proxy"; c.Projects[0].Alias = "proxy" },
		"project self":      func(c *Config) { c.Projects[0].Name = Name; c.Projects[0].Alias = Name },
		"bad compose file":  func(c *Config) { c.Projects[0].ComposeFile = "evil.yaml" },
		"duplicate blocked": func(c *Config) { c.BlockedProjects = []string{"proxy", "PROXY"} },
		"shared keyfile":    func(c *Config) { c.Agents[0].KeyFile = c.OperatorTokenFile },
		"duplicate agent":   func(c *Config) { c.Agents = append(c.Agents, c.Agents[0]) },
		"bad agent project": func(c *Config) { c.Agents[0].Projects = []string{"../bad"} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := sampleConfig()
			mutate(&cfg)
			if cfg.Validate() == nil {
				t.Fatalf("unsafe config %q accepted", name)
			}
		})
	}
}

func TestAmbiguousFields(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.json")
	for _, input := range []string{
		`{"projects_root":"/a","projects_root":"/b"}`,
		`{"projects_root":"/a","PROJECTS_ROOT":"/b"}`,
		"{\"projects_root\":\"/a\",\"agent\u017f\":[]}",
		`{"unknown_field":true}`,
		`{} {}`,
		`null`,
	} {
		if err := os.WriteFile(file, []byte(input), 0600); err != nil {
			t.Fatal(err)
		}
		var c Config
		if ReadJSON(file, &c) == nil {
			t.Fatalf("ambiguous or invalid JSON accepted: %s", input)
		}
	}
}

func TestSecrets(t *testing.T) {
	dir := t.TempDir()
	opFile := filepath.Join(dir, "operator.key")
	devFile := filepath.Join(dir, "dev.key")
	if err := os.WriteFile(opFile, []byte("operator-passphrase-1234\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(devFile, []byte(strings.Repeat("a", 40)+"\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	c := sampleConfig()
	c.OperatorTokenFile = opFile
	c.Agents[0].KeyFile = devFile

	tok, err := c.OperatorToken()
	if err != nil || tok != "operator-passphrase-1234" {
		t.Fatalf("OperatorToken = %q, %v", tok, err)
	}
	keys, err := c.AgentKeys()
	if err != nil || keys["developer"] != strings.Repeat("a", 40) {
		t.Fatalf("AgentKeys = %v, %v", keys, err)
	}

	// Reusing operator token as agent key must fail.
	if err := os.WriteFile(devFile, []byte("operator-passphrase-1234-extra-1234"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(opFile, []byte("operator-passphrase-1234-extra-1234"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.AgentKeys(); err == nil {
		t.Fatal("accepted agent key identical to operator token")
	}

	// Short operator token must fail.
	if err := os.WriteFile(opFile, []byte("short"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.OperatorToken(); err == nil {
		t.Fatal("accepted short operator token")
	}
}
