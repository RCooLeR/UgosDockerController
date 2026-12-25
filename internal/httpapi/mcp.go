package httpapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/RCooLeR/kit/mcpx"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/RCooLeR/UgosDockerController/internal/buildinfo"
	"github.com/RCooLeR/UgosDockerController/internal/compose"
	"github.com/RCooLeR/UgosDockerController/internal/config"
	"github.com/RCooLeR/UgosDockerController/internal/runner"
)

const (
	toolListProjects  = "list_projects"
	toolGetProject    = "get_project"
	toolListJobs      = "list_jobs"
	toolGetJob        = "get_job"
	toolRequestAction = "request_action"
	toolGetRequest    = "get_request"
)

type noArgs struct{}

type projectArgs struct {
	Project string `json:"project" jsonschema:"Project alias or name from list_projects"`
}

type idArgs struct {
	ID string `json:"id" jsonschema:"Job or request ID"`
}

type requestActionArgs struct {
	Project string         `json:"project" jsonschema:"Project alias or name from list_projects"`
	Service string         `json:"service,omitempty" jsonschema:"Optional single service name; omit to target the entire project"`
	Action  compose.Action `json:"action" jsonschema:"rebuild or restart"`
}

// Sanitized MCP output types: never include host filesystem paths, Compose text,
// environment values, credentials or raw Docker build logs.
type mcpServiceSummary struct {
	Name     string `json:"name"`
	HasBuild bool   `json:"has_build"`
	Running  int    `json:"running"`
	Total    int    `json:"total"`
}

type mcpProjectSummary struct {
	Project  string              `json:"project"`
	Running  int                 `json:"running"`
	Total    int                 `json:"total"`
	HasBuild bool                `json:"has_build"`
	Services []mcpServiceSummary `json:"services"`
}

type mcpCatalog struct {
	RequestsEnabled bool                `json:"requests_enabled"`
	Projects        []mcpProjectSummary `json:"projects"`
}

type mcpContainer struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Status string `json:"status"`
	Image  string `json:"image"`
}

type mcpServiceDetail struct {
	Name       string         `json:"name"`
	Image      string         `json:"image,omitempty"`
	HasBuild   bool           `json:"has_build"`
	Running    int            `json:"running"`
	Total      int            `json:"total"`
	Containers []mcpContainer `json:"containers"`
}

type mcpProjectDetail struct {
	Project  string             `json:"project"`
	Running  int                `json:"running"`
	Total    int                `json:"total"`
	Services []mcpServiceDetail `json:"services"`
}

type mcpJob struct {
	ID       string          `json:"id"`
	Project  string          `json:"project"`
	Service  string          `json:"service,omitempty"`
	Action   compose.Action  `json:"action"`
	State    runner.JobState `json:"state"`
	Step     string          `json:"step,omitempty"`
	Error    string          `json:"error,omitempty"`
	Started  string          `json:"started"`
	Finished string          `json:"finished,omitempty"`
}

type mcpJobList struct {
	Jobs []mcpJob `json:"jobs"`
}

type mcpRequest struct {
	ID      string              `json:"id"`
	Project string              `json:"project"`
	Service string              `json:"service,omitempty"`
	Action  compose.Action      `json:"action"`
	State   runner.RequestState `json:"state"`
	JobID   string              `json:"job_id,omitempty"`
	Expires string              `json:"expires"`
}

type principal struct {
	digest  [sha256.Size]byte
	handler http.Handler
}

func newMCPHandler(cfg config.Config, keys map[string]string, manager *runner.Manager) http.Handler {
	var principals []principal
	for _, agent := range cfg.Agents {
		key := keys[agent.Name]
		srv := buildAgentServer(agent, key, manager)
		principals = append(principals, principal{
			digest:  sha256.Sum256([]byte(key)),
			handler: srv.Handler(),
		})
	}
	slots := make(chan struct{}, 16)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if len(principals) == 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Origin") != "" || r.URL.RawQuery != "" || r.URL.EscapedPath() != mcpx.Path {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		scheme, key, ok := strings.Cut(r.Header.Get("Authorization"), " ")
		sum := sha256.Sum256([]byte(key))
		var target http.Handler
		for _, p := range principals {
			if subtle.ConstantTimeCompare(sum[:], p.digest[:]) == 1 {
				target = p.handler
			}
		}
		if !ok || !strings.EqualFold(scheme, "Bearer") || len(r.Header.Values("Authorization")) != 1 || target == nil {
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		target.ServeHTTP(w, r)
	})
}

func buildAgentServer(agent config.Agent, key string, manager *runner.Manager) *mcpx.Server {
	server := mcpx.New(mcpx.Options{
		Name:         config.Name,
		Version:      buildinfo.Version,
		Key:          key,
		MaxBodyBytes: 16 << 10,
		Instructions: "Inspect Docker Compose projects and job status. If request_action is enabled, it only queues a pending request for human operator approval in the Web UI or CLI; it never executes Docker commands directly.",
		OnCall:       func(call mcpx.Call) { logMCPCall(agent.Name, call) },
		OnError:      func(err error) { slog.Error("mcp request failed", "agent", agent.Name, "error", err) },
	})

	mcpx.AddTool(server, mcpx.Read(toolListProjects, "List discovered Docker Compose projects and service summaries accessible to this key."), func(ctx context.Context, _ *mcp.CallToolRequest, _ noArgs) (*mcp.CallToolResult, mcpCatalog, error) {
		all, err := manager.Projects(ctx)
		if err != nil {
			return nil, mcpCatalog{}, mcpx.Errorf("unavailable", "cannot query Docker Engine")
		}
		out := mcpCatalog{RequestsEnabled: agent.AllowRequests, Projects: []mcpProjectSummary{}}
		for _, p := range all {
			if !agent.AllowsProject(p.Alias, p.Name) {
				continue
			}
			svcs := make([]mcpServiceSummary, 0, len(p.Services))
			for _, s := range p.Services {
				svcs = append(svcs, mcpServiceSummary{
					Name:     s.Name,
					HasBuild: s.HasBuild,
					Running:  s.Running,
					Total:    s.Total,
				})
			}
			out.Projects = append(out.Projects, mcpProjectSummary{
				Project:  p.Alias,
				Running:  p.Running,
				Total:    p.Total,
				HasBuild: p.HasBuild,
				Services: svcs,
			})
		}
		return nil, out, nil
	})

	mcpx.AddTool(server, mcpx.Read(toolGetProject, "Inspect services and container states for one allowed project."), func(ctx context.Context, _ *mcp.CallToolRequest, in projectArgs) (*mcp.CallToolResult, mcpProjectDetail, error) {
		p, err := manager.Project(ctx, in.Project)
		if err != nil {
			return nil, mcpProjectDetail{}, mapMCPError(err)
		}
		if !agent.AllowsProject(p.Alias, p.Name) {
			return nil, mcpProjectDetail{}, mcpx.NotFound("project not found or outside policy")
		}
		svcs := make([]mcpServiceDetail, 0, len(p.Services))
		for _, s := range p.Services {
			cs := make([]mcpContainer, 0, len(s.Containers))
			for _, c := range s.Containers {
				cs = append(cs, mcpContainer{Name: c.Name, State: c.State, Status: c.Status, Image: c.Image})
			}
			svcs = append(svcs, mcpServiceDetail{
				Name:       s.Name,
				Image:      s.Image,
				HasBuild:   s.HasBuild,
				Running:    s.Running,
				Total:      s.Total,
				Containers: cs,
			})
		}
		return nil, mcpProjectDetail{
			Project:  p.Alias,
			Running:  p.Running,
			Total:    p.Total,
			Services: svcs,
		}, nil
	})

	mcpx.AddTool(server, mcpx.Read(toolListJobs, "List recent rebuild and restart jobs for allowed projects (status only, no build logs)."), func(_ context.Context, _ *mcp.CallToolRequest, _ noArgs) (*mcp.CallToolResult, mcpJobList, error) {
		out := mcpJobList{Jobs: []mcpJob{}}
		for _, j := range manager.Jobs() {
			if !agent.AllowsProject(j.Project, j.Project) {
				continue
			}
			out.Jobs = append(out.Jobs, toMCPJob(j))
		}
		return nil, out, nil
	})

	mcpx.AddTool(server, mcpx.Read(toolGetJob, "Read status of one job for an allowed project (no build logs)."), func(_ context.Context, _ *mcp.CallToolRequest, in idArgs) (*mcp.CallToolResult, mcpJob, error) {
		detail, err := manager.Job(in.ID)
		if err != nil {
			return nil, mcpJob{}, mapMCPError(err)
		}
		if !agent.AllowsProject(detail.Project, detail.Project) {
			return nil, mcpJob{}, mcpx.NotFound("job not found")
		}
		return nil, toMCPJob(detail.Job), nil
	})

	if agent.AllowRequests {
		mcpx.AddTool(server, mcpx.Write(toolRequestAction, "Queue a 10-minute rebuild or restart request for human operator approval in the Web UI or CLI. Does not run immediately.", mcpx.Effect{OpenWorld: false}), func(ctx context.Context, _ *mcp.CallToolRequest, in requestActionArgs) (*mcp.CallToolResult, mcpRequest, error) {
			p, err := manager.Project(ctx, in.Project)
			if err != nil {
				return nil, mcpRequest{}, mapMCPError(err)
			}
			if !agent.AllowsProject(p.Alias, p.Name) {
				return nil, mcpRequest{}, mcpx.NotFound("project not found or outside policy")
			}
			req, err := manager.CreateRequest(ctx, agent.Name, p.Alias, in.Service, in.Action)
			if err != nil {
				return nil, mcpRequest{}, mapMCPError(err)
			}
			return nil, toMCPRequest(req), nil
		})

		mcpx.AddTool(server, mcpx.Read(toolGetRequest, "Read the current status of a request submitted by this agent."), func(_ context.Context, _ *mcp.CallToolRequest, in idArgs) (*mcp.CallToolResult, mcpRequest, error) {
			req, err := manager.RequestForAgent(agent.Name, in.ID)
			if err != nil {
				return nil, mcpRequest{}, mapMCPError(err)
			}
			return nil, toMCPRequest(req), nil
		})
	}

	return server
}

func toMCPJob(j runner.Job) mcpJob {
	out := mcpJob{
		ID:      j.ID,
		Project: j.Project,
		Service: j.Service,
		Action:  j.Action,
		State:   j.State,
		Step:    j.Step,
		Error:   j.Error,
		Started: j.Started.Format("2006-01-02T15:04:05Z07:00"),
	}
	if !j.Finished.IsZero() {
		out.Finished = j.Finished.Format("2006-01-02T15:04:05Z07:00")
	}
	return out
}

func toMCPRequest(r runner.Request) mcpRequest {
	return mcpRequest{
		ID:      r.ID,
		Project: r.Project,
		Service: r.Service,
		Action:  r.Action,
		State:   r.State,
		JobID:   r.JobID,
		Expires: r.Expires.Format("2006-01-02T15:04:05Z07:00"),
	}
}

func mapMCPError(err error) error {
	switch {
	case errors.Is(err, compose.ErrNotFound), errors.Is(err, runner.ErrNotFound):
		return mcpx.NotFound("target not found")
	case errors.Is(err, compose.ErrInvalidAction):
		return mcpx.Invalid("invalid action or target")
	case errors.Is(err, runner.ErrBusy):
		return mcpx.Conflict("another matching request or job is active")
	default:
		return mcpx.Errorf("unavailable", "operation could not be completed")
	}
}

func logMCPCall(agent string, call mcpx.Call) {
	tool := "unknown"
	switch call.Tool {
	case toolListProjects, toolGetProject, toolListJobs, toolGetJob, toolRequestAction, toolGetRequest:
		tool = call.Tool
	}
	attrs := []any{"agent", agent, "tool", tool, "result", call.Result, "duration_ms", call.Duration.Milliseconds()}
	if call.Result == mcpx.ResultFailed {
		slog.Error("mcp request", append(attrs, "error", call.Err)...)
		return
	}
	if public, ok := errors.AsType[*mcpx.Error](call.Err); ok {
		attrs = append(attrs, "reason", public.Message)
	} else if call.Err != nil {
		attrs = append(attrs, "reason", "unknown tool or invalid arguments")
	}
	slog.Info("mcp request", attrs...)
}
