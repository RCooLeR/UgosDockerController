// Package config defines the operator-owned configuration for UgosDockerController.
// All paths, blocked projects and secret files come strictly from this file,
// never from an HTTP or MCP caller.
package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Name is the reserved service name and default blocked project/container prefix.
const Name = "ugos-docker-controller"

const (
	DefaultDockerSocket = "/var/run/docker.sock"
	DefaultStateDir     = "/tmp/ugos-docker-controller"
	DefaultComposeFile  = "docker-compose.yaml"
)

// ProjectConfig optionally declares a Compose project explicitly so it remains
// visible even when all of its containers are removed, or assigns a custom alias.
type ProjectConfig struct {
	Alias       string `json:"alias,omitempty"`
	Name        string `json:"name"`
	Path        string `json:"path"`
	ComposeFile string `json:"compose_file,omitempty"`
}

// Agent configures one MCP bearer principal. Projects restricts visibility when
// non-empty; empty permits all discovered non-blocked projects. AllowRequests
// defaults to false (read-only).
type Agent struct {
	Name          string   `json:"name"`
	KeyFile       string   `json:"key_file"`
	Projects      []string `json:"projects,omitempty"`
	AllowRequests bool     `json:"allow_requests,omitempty"`
}

// Config is immutable after startup.
type Config struct {
	DockerSocket      string          `json:"docker_socket,omitempty"`
	ProjectsRoot      string          `json:"projects_root"`
	StateDir          string          `json:"state_dir,omitempty"`
	OperatorTokenFile string          `json:"operator_token_file"`
	BlockedProjects   []string        `json:"blocked_projects,omitempty"`
	Projects          []ProjectConfig `json:"projects,omitempty"`
	Agents            []Agent         `json:"agents,omitempty"`
}

var (
	identifier  = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,95}$")
	fieldName   = regexp.MustCompile("^[a-z0-9_]+$")
	errInvalid  = errors.New("invalid configuration or duplicate identity")
	composeExts = []string{"docker-compose.yaml", "docker-compose.yml", "compose.yaml", "compose.yml"}
)

// ReadJSON loads a bounded JSON object and rejects duplicate or folded field names.
func ReadJSON(name string, out any) error {
	f, err := os.Open(name)
	if err != nil {
		return errors.New("cannot open required configuration file")
	}
	defer f.Close()
	const maxBytes = 128 << 10
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || len(data) > maxBytes || !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		return errInvalid
	}
	// encoding/json merges duplicate fields and matches names by Unicode case
	// folding, so require exact lowercase ASCII snake_case keys with no repeats.
	if !uniqueFields(json.NewDecoder(bytes.NewReader(data))) {
		return errInvalid
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(out) != nil || dec.Decode(new(any)) != io.EOF {
		return errInvalid
	}
	return nil
}

func uniqueFields(dec *json.Decoder) bool {
	token, err := dec.Token()
	if err != nil {
		return false
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return true
	}
	seen := map[string]bool{}
	for dec.More() {
		if delim == '{' {
			key, err := dec.Token()
			name, ok := key.(string)
			if err != nil || !ok || !fieldName.MatchString(name) || seen[name] {
				return false
			}
			seen[name] = true
		}
		if !uniqueFields(dec) {
			return false
		}
	}
	_, err = dec.Token()
	return err == nil
}

// Load reads, applies defaults to, and validates a configuration file.
func Load(filename string) (Config, error) {
	var c Config
	if err := ReadJSON(filename, &c); err != nil {
		return Config{}, err
	}
	c.ApplyDefaults()
	return c, c.Validate()
}

// ApplyDefaults fills optional paths and project fields in place.
func (c *Config) ApplyDefaults() {
	if c.DockerSocket == "" {
		c.DockerSocket = DefaultDockerSocket
	}
	if c.StateDir == "" {
		c.StateDir = DefaultStateDir
	}
	for i := range c.Projects {
		if c.Projects[i].Alias == "" {
			c.Projects[i].Alias = c.Projects[i].Name
		}
		if c.Projects[i].ComposeFile == "" {
			c.Projects[i].ComposeFile = DefaultComposeFile
		}
	}
}

func absolute(s string) bool {
	return strings.HasPrefix(s, "/") && s != "/" && path.Clean(s) == s && !strings.ContainsAny(s, "\r\n\\\x00")
}

func withinRoot(root, target string) bool {
	return target != root && strings.HasPrefix(target, root+"/")
}

// Validate checks paths, identities, blocklist overlap and agent settings.
func (c Config) Validate() error {
	if !absolute(c.DockerSocket) || !absolute(c.ProjectsRoot) || !absolute(c.StateDir) || !absolute(c.OperatorTokenFile) {
		return errInvalid
	}
	if len(c.BlockedProjects) > 128 || len(c.Projects) > 128 || len(c.Agents) > 32 {
		return errInvalid
	}
	seen := map[string]bool{}
	add := func(kind, s string) bool {
		key := kind + ":" + strings.ToLower(s)
		if s == "" || seen[key] {
			return false
		}
		seen[key] = true
		return true
	}
	for _, blocked := range c.BlockedProjects {
		if !identifier.MatchString(blocked) || !add("blocked", blocked) {
			return errInvalid
		}
	}
	for _, p := range c.Projects {
		alias := p.Alias
		if alias == "" {
			alias = p.Name
		}
		file := p.ComposeFile
		if file == "" {
			file = DefaultComposeFile
		}
		if !identifier.MatchString(alias) || !identifier.MatchString(p.Name) ||
			c.IsBlocked(p.Name) || c.IsBlocked(alias) ||
			!add("alias", alias) || !add("project", p.Name) ||
			!absolute(p.Path) || !withinRoot(c.ProjectsRoot, p.Path) || !add("path", p.Path) ||
			!slices.Contains(composeExts, file) {
			return errInvalid
		}
	}
	for _, a := range c.Agents {
		if !identifier.MatchString(a.Name) || !add("agent", a.Name) ||
			!absolute(a.KeyFile) || a.KeyFile == c.OperatorTokenFile || !add("keyfile", a.KeyFile) {
			return errInvalid
		}
		if len(a.Projects) > 128 {
			return errInvalid
		}
		for _, proj := range a.Projects {
			if !identifier.MatchString(proj) || !add("agent-proj:"+a.Name, proj) {
				return errInvalid
			}
		}
	}
	return nil
}

// IsBlocked reports whether projectName is reserved or listed in BlockedProjects.
func (c Config) IsBlocked(projectName string) bool {
	if strings.EqualFold(projectName, Name) {
		return true
	}
	for _, b := range c.BlockedProjects {
		if strings.EqualFold(b, projectName) {
			return true
		}
	}
	return false
}

// AllowsProject reports whether the agent may access alias or name.
func (a Agent) AllowsProject(alias, name string) bool {
	if len(a.Projects) == 0 {
		return true
	}
	return slices.Contains(a.Projects, alias) || slices.Contains(a.Projects, name)
}

// OperatorToken loads the single-line operator password/token for Web UI and API auth.
func (c Config) OperatorToken() (string, error) {
	return readSecret(c.OperatorTokenFile, 16, 256, "operator token")
}

// AgentKeys loads unique bearer keys for all configured MCP principals and ensures
// none matches the operator token.
func (c Config) AgentKeys() (map[string]string, error) {
	opToken, err := c.OperatorToken()
	if err != nil {
		return nil, err
	}
	seen := map[[32]byte]bool{sha256.Sum256([]byte(opToken)): true}
	keys := make(map[string]string, len(c.Agents))
	for _, a := range c.Agents {
		key, err := readSecret(a.KeyFile, 32, 256, "agent key")
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256([]byte(key))
		if seen[sum] {
			return nil, errors.New("repeated agent key or key matches operator token")
		}
		seen[sum] = true
		keys[a.Name] = key
	}
	return keys, nil
}

func readSecret(filename string, minLen, maxLen int, label string) (string, error) {
	f, err := os.Open(filename)
	if err != nil {
		return "", errors.New(label + " file unavailable")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, int64(maxLen+3)))
	if err != nil {
		return "", errors.New("cannot read " + label)
	}
	secret := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	if len(secret) < minLen || len(secret) > maxLen || strings.IndexFunc(secret, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
		return "", errors.New("invalid " + label + " format or length")
	}
	return secret, nil
}
