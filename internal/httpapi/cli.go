package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/RCooLeR/UgosDockerController/internal/compose"
	"github.com/RCooLeR/UgosDockerController/internal/runner"
)

// Socket returns the private local Unix socket path used by CLI commands.
func Socket(stateDir string) string {
	return filepath.Join(stateDir, "operator.sock")
}

// RunCLI executes one local operator command against the running daemon's Unix socket.
func RunCLI(ctx context.Context, stateDir string, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("expected command: projects | rebuild <project> [service] | restart <project> [service] | jobs | job <id> | cancel <id> | requests | approve <id> | reject <id>")
	}
	client := localClient(Socket(stateDir))
	switch args[0] {
	case "projects":
		if len(args) != 1 {
			return errors.New("usage: projects")
		}
		return cliProjects(ctx, client, out)
	case "rebuild", "restart":
		if len(args) < 2 || len(args) > 3 {
			return fmt.Errorf("usage: %s <project> [service]", args[0])
		}
		service := ""
		if len(args) == 3 {
			service = args[2]
		}
		return cliRunAction(ctx, client, args[1], service, compose.Action(args[0]), out)
	case "jobs":
		if len(args) != 1 {
			return errors.New("usage: jobs")
		}
		return cliJobs(ctx, client, out)
	case "job":
		if len(args) < 2 || len(args) > 3 {
			return errors.New("usage: job <id> [--follow]")
		}
		follow := len(args) == 3 && (args[2] == "--follow" || args[2] == "-f")
		if len(args) == 3 && !follow {
			return errors.New("usage: job <id> [--follow]")
		}
		return cliJob(ctx, client, args[1], follow, out)
	case "cancel":
		if len(args) != 2 {
			return errors.New("usage: cancel <id>")
		}
		var job runner.Job
		if err := client.doJSON(ctx, http.MethodPost, "/api/jobs/"+url.PathEscape(args[1])+"/cancel", nil, &job); err != nil {
			return err
		}
		_, err := fmt.Fprintf(out, "canceled job %s (%s)\n", job.ID, job.Project)
		return err
	case "requests":
		if len(args) != 1 {
			return errors.New("usage: requests")
		}
		return cliRequests(ctx, client, out)
	case "approve":
		if len(args) != 2 {
			return errors.New("usage: approve <id>")
		}
		var res struct {
			Request runner.Request `json:"request"`
			Job     runner.Job     `json:"job"`
		}
		if err := client.doJSON(ctx, http.MethodPost, "/api/requests/"+url.PathEscape(args[1])+"/approve", nil, &res); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "approved request %s -> job %s\n", res.Request.ID, res.Job.ID)
		return client.streamJob(ctx, res.Job.ID, out)
	case "reject":
		if len(args) != 2 {
			return errors.New("usage: reject <id>")
		}
		var req runner.Request
		if err := client.doJSON(ctx, http.MethodPost, "/api/requests/"+url.PathEscape(args[1])+"/reject", nil, &req); err != nil {
			return err
		}
		_, err := fmt.Fprintf(out, "rejected request %s\n", req.ID)
		return err
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

type unixClient struct {
	http *http.Client
}

func localClient(socket string) *unixClient {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socket)
		},
	}
	// Timeout is omitted so streaming rebuild jobs can run up to the daemon's 1h limit.
	return &unixClient{http: &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (c *unixClient) doJSON(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://operator"+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach controller daemon (%w)", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errObj struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &errObj) == nil && errObj.Error != "" {
			return fmt.Errorf("%s (HTTP %d)", errObj.Error, resp.StatusCode)
		}
		return fmt.Errorf("request failed (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

func (c *unixClient) streamJob(ctx context.Context, id string, out io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://operator/api/jobs/"+url.PathEscape(id)+"/stream", nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("cannot stream job %s: %w", id, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("stream failed (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64<<10), 2<<20)
	event := ""
	var finalJob *runner.Job
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event: "))
		case strings.HasPrefix(line, "data: "):
			payload := strings.TrimPrefix(line, "data: ")
			switch event {
			case "log":
				var msg struct {
					Chunk string `json:"chunk"`
				}
				if json.Unmarshal([]byte(payload), &msg) == nil && msg.Chunk != "" {
					_, _ = io.WriteString(out, msg.Chunk)
				}
			case "done":
				var j runner.Job
				if json.Unmarshal([]byte(payload), &j) == nil {
					finalJob = &j
				}
			}
		case line == "":
			event = ""
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if finalJob != nil && finalJob.State != runner.JobSucceeded {
		if finalJob.Error != "" {
			return fmt.Errorf("job %s %s: %s", finalJob.ID, finalJob.State, finalJob.Error)
		}
		return fmt.Errorf("job %s ended with state %s", finalJob.ID, finalJob.State)
	}
	return nil
}

func cliProjects(ctx context.Context, c *unixClient, out io.Writer) error {
	var res struct {
		Projects []apiProject `json:"projects"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/api/projects", nil, &res); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "PROJECT\tRUNNING\tSERVICES")
	for _, p := range res.Projects {
		names := make([]string, 0, len(p.Services))
		for _, s := range p.Services {
			kind := "image"
			if s.HasBuild {
				kind = "build"
			}
			names = append(names, fmt.Sprintf("%s(%s %d/%d)", s.Name, kind, s.Running, s.Total))
		}
		_, _ = fmt.Fprintf(tw, "%s\t%d/%d\t%s\n", p.Alias, p.Running, p.Total, strings.Join(names, ", "))
	}
	return tw.Flush()
}

func cliRunAction(ctx context.Context, c *unixClient, project, service string, action compose.Action, out io.Writer) error {
	var job runner.Job
	err := c.doJSON(ctx, http.MethodPost, "/api/jobs", map[string]any{
		"project": project,
		"service": service,
		"action":  action,
	}, &job)
	if err != nil {
		return err
	}
	target := job.Project
	if job.Service != "" {
		target += "/" + job.Service
	}
	_, _ = fmt.Fprintf(out, "job %s started: %s %s\n", job.ID, job.Action, target)
	return c.streamJob(ctx, job.ID, out)
}

func cliJobs(ctx context.Context, c *unixClient, out io.Writer) error {
	var res struct {
		Jobs []runner.Job `json:"jobs"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/api/jobs", nil, &res); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ID\tSTATE\tACTION\tTARGET\tSOURCE\tSTARTED")
	for _, j := range res.Jobs {
		target := j.Project
		if j.Service != "" {
			target += "/" + j.Service
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", j.ID, j.State, j.Action, target, j.Source, j.Started.Format(time.RFC3339))
	}
	return tw.Flush()
}

func cliJob(ctx context.Context, c *unixClient, id string, follow bool, out io.Writer) error {
	if follow {
		return c.streamJob(ctx, id, out)
	}
	var detail runner.JobDetail
	if err := c.doJSON(ctx, http.MethodGet, "/api/jobs/"+url.PathEscape(id), nil, &detail); err != nil {
		return err
	}
	target := detail.Project
	if detail.Service != "" {
		target += "/" + detail.Service
	}
	_, _ = fmt.Fprintf(out, "Job %s: %s %s [%s]\n", detail.ID, detail.Action, target, detail.State)
	if detail.Log != "" {
		_, _ = io.WriteString(out, "\n"+detail.Log)
	}
	return nil
}

func cliRequests(ctx context.Context, c *unixClient, out io.Writer) error {
	var res struct {
		Requests []runner.Request `json:"requests"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/api/requests", nil, &res); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ID\tSTATE\tAGENT\tACTION\tTARGET\tEXPIRES")
	for _, r := range res.Requests {
		target := r.Project
		if r.Service != "" {
			target += "/" + r.Service
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, r.State, r.Agent, r.Action, target, r.Expires.Format(time.RFC3339))
	}
	return tw.Flush()
}
