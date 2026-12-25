// Package app wires the CLI commands, HTTP listener (Web UI, API, MCP) and
// local operator Unix socket for UgosDockerController.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/RCooLeR/UgosDockerController/internal/buildinfo"
	"github.com/RCooLeR/UgosDockerController/internal/compose"
	"github.com/RCooLeR/UgosDockerController/internal/config"
	"github.com/RCooLeR/UgosDockerController/internal/httpapi"
	"github.com/RCooLeR/UgosDockerController/internal/runner"
)

const usage = `usage: ugos-docker-controller <command>

Commands:
  serve                         Run Web UI, API, MCP and local CLI socket
  check [--offline]             Validate config, secrets, projects_root and Docker Engine
  healthcheck                   Probe local /readyz
  version                       Print build version and revision
  projects                      List discovered Compose projects and services
  rebuild <project> [service]   Pull/build --no-cache --pull and force-recreate
  restart <project> [service]   Restart a project or single service
  jobs                          List recent jobs
  job <id> [--follow]           Show or stream one job's log
  cancel <id>                   Cancel a running job
  requests                      List pending MCP requests
  approve <id>                  Approve a pending MCP request and stream output
  reject <id>                   Reject a pending MCP request`

// Run dispatches one CLI subcommand.
func Run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		_, err := fmt.Fprintln(out, usage)
		return err
	}
	switch args[0] {
	case "version":
		_, err := fmt.Fprintf(out, "%s (%s)\n", buildinfo.Version, buildinfo.Revision)
		return err
	case "healthcheck":
		return healthcheck(ctx)
	}

	cfgPath := os.Getenv("UGOS_DOCKER_CONTROLLER_CONFIG")
	if cfgPath == "" {
		cfgPath = "/etc/ugos-docker-controller/config.json"
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}

	switch args[0] {
	case "check":
		return runCheck(ctx, cfg, args[1:], out)
	case "serve":
		if len(args) != 1 {
			return errors.New("usage: serve")
		}
		return runServe(ctx, cfg)
	case "projects", "rebuild", "restart", "jobs", "job", "cancel", "requests", "approve", "reject":
		return httpapi.RunCLI(ctx, cfg.StateDir, args, out)
	default:
		return fmt.Errorf("unknown command %q\n\n%s", args[0], usage)
	}
}

func runCheck(ctx context.Context, cfg config.Config, args []string, out io.Writer) error {
	offline := false
	if len(args) == 1 && args[0] == "--offline" {
		offline = true
	} else if len(args) > 0 {
		return errors.New("usage: check [--offline]")
	}
	if _, err := cfg.AgentKeys(); err != nil {
		return err
	}
	info, err := os.Stat(cfg.ProjectsRoot)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("projects_root %q is not an accessible directory", cfg.ProjectsRoot)
	}
	if !offline {
		client := compose.NewClient(cfg.DockerSocket)
		if err := client.Ping(ctx); err != nil {
			return fmt.Errorf("docker socket check failed: %w", err)
		}
	}
	_, err = fmt.Fprintln(out, "configuration, secrets and projects_root valid")
	return err
}

func runServe(ctx context.Context, cfg config.Config) error {
	if err := ensurePrivateDir(cfg.StateDir); err != nil {
		return err
	}
	socketPath := httpapi.Socket(cfg.StateDir)
	if old, err := os.Lstat(socketPath); err == nil {
		if old.Mode()&os.ModeSocket == 0 {
			return errors.New("operator socket path occupied by non-socket")
		}
		if conn, dialErr := net.DialTimeout("unix", socketPath, time.Second); dialErr == nil {
			_ = conn.Close()
			return errors.New("another controller instance is already listening on operator.sock")
		}
		if rmErr := os.Remove(socketPath); rmErr != nil {
			return errors.New("cannot remove stale operator socket")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return errors.New("cannot inspect operator socket")
	}

	localListener, err := net.Listen("unix", socketPath)
	if err != nil {
		return fmt.Errorf("cannot bind operator socket: %w", err)
	}
	defer func() {
		_ = localListener.Close()
		_ = os.Remove(socketPath)
	}()
	if err := os.Chmod(socketPath, 0600); err != nil {
		return fmt.Errorf("cannot restrict operator socket: %w", err)
	}

	listenAddr, _, err := listenAddress()
	if err != nil {
		return err
	}
	tcpListener, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("cannot bind HTTP listener: %w", err)
	}
	defer tcpListener.Close()

	dockerClient := compose.NewClient(cfg.DockerSocket)
	discoverer := compose.NewDiscoverer(cfg, dockerClient)
	manager := runner.New(discoverer, runner.DockerCLI)
	defer manager.Close()

	publicHandler, err := httpapi.Public(cfg, manager)
	if err != nil {
		return err
	}

	publicSrv := &http.Server{
		Handler:           publicHandler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	// Operator Unix socket uses no WriteTimeout so CLI rebuild commands stream smoothly.
	localSrv := &http.Server{
		Handler:           httpapi.LocalOperator(manager),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}

	done := make(chan error, 2)
	go func() { done <- publicSrv.Serve(tcpListener) }()
	go func() { done <- localSrv.Serve(localListener) }()

	slog.Info("controller ready", "listen", listenAddr, "projects_root", cfg.ProjectsRoot, "mcp_agents", len(cfg.Agents), "version", buildinfo.Version)

	var result error
	select {
	case <-ctx.Done():
	case err := <-done:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			result = err
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return errors.Join(result, publicSrv.Shutdown(shutdownCtx), localSrv.Shutdown(shutdownCtx))
}

func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("cannot create state_dir: %w", err)
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return errors.New("state_dir is not a directory")
	}
	if info.Mode().Perm()&0077 != 0 {
		if err := os.Chmod(dir, 0700); err != nil {
			return errors.New("state_dir permissions are too open and cannot be restricted")
		}
	}
	return nil
}

func listenAddress() (string, string, error) {
	addr := os.Getenv("UGOS_DOCKER_CONTROLLER_LISTEN")
	if addr == "" {
		addr = "127.0.0.1:9095"
	}
	host, port, err := net.SplitHostPort(addr)
	n, parseErr := strconv.ParseUint(port, 10, 16)
	if err != nil || parseErr != nil || n == 0 || (host != "127.0.0.1" && host != "0.0.0.0") {
		return "", "", errors.New("expected loopback or container IPv4 address and valid port")
	}
	return addr, net.JoinHostPort("127.0.0.1", port), nil
}

func healthcheck(ctx context.Context) error {
	_, target, err := listenAddress()
	if err != nil {
		return err
	}
	client := http.Client{
		Timeout:       3 * time.Second,
		Transport:     &http.Transport{},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+target+"/readyz", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("controller not reachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("controller not ready")
	}
	return nil
}
