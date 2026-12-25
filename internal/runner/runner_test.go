package runner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RCooLeR/UgosDockerController/internal/compose"
)

type fakeDiscovery struct {
	projects []compose.Project
}

func (f *fakeDiscovery) Ping(context.Context) error { return nil }
func (f *fakeDiscovery) List(context.Context) ([]compose.Project, error) {
	return slices.Clone(f.projects), nil
}
func (f *fakeDiscovery) Get(_ context.Context, name string) (compose.Project, error) {
	for _, p := range f.projects {
		if p.Alias == name || p.Name == name {
			return p, nil
		}
	}
	return compose.Project{}, compose.ErrNotFound
}

func demoProjects() []compose.Project {
	return []compose.Project{
		{
			Name:         "apps",
			Alias:        "apps",
			WorkingDir:   "/volume1/docker/10-app",
			ComposeFiles: []string{"/volume1/docker/10-app/docker-compose.yaml"},
			HasBuild:     true,
			HasPullable:  true,
			Services: []compose.Service{
				{Name: "web", HasBuild: true},
				{Name: "redis", Image: "redis:7-alpine"},
			},
		},
	}
}

func TestStartAndStreamServiceRebuild(t *testing.T) {
	var mu sync.Mutex
	var calls [][]string
	execFn := func(_ context.Context, _ string, args []string, out io.Writer) error {
		mu.Lock()
		calls = append(calls, slices.Clone(args))
		mu.Unlock()
		_, _ = io.WriteString(out, "line from "+args[7]+"\n")
		return nil
	}

	m := New(&fakeDiscovery{projects: demoProjects()}, execFn)
	defer m.Close()

	job, err := m.Start(t.Context(), "web", "apps", "web", compose.ActionRebuild)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	var streamed bytes.Buffer
	var states []JobState
	err = m.StreamJob(t.Context(), job.ID, func(chunk []byte) error {
		streamed.Write(chunk)
		return nil
	}, func(j Job) error {
		states = append(states, j.State)
		return nil
	})
	if err != nil {
		t.Fatalf("StreamJob: %v", err)
	}

	detail, err := m.Job(job.ID)
	if err != nil || detail.State != JobSucceeded {
		t.Fatalf("Job detail: %+v %v", detail, err)
	}
	if !strings.Contains(streamed.String(), "line from build") || !strings.Contains(streamed.String(), "line from up") {
		t.Fatalf("missing streamed lines: %q", streamed.String())
	}
	if len(states) == 0 || states[len(states)-1] != JobSucceeded {
		t.Fatalf("unexpected state transitions: %v", states)
	}
	mu.Lock()
	if len(calls) != 2 {
		t.Fatalf("expected 2 compose steps for single buildable service, got %d: %v", len(calls), calls)
	}
	mu.Unlock()
}

func TestSingleJobSerializationAndCancel(t *testing.T) {
	started := make(chan struct{})
	execFn := func(ctx context.Context, _ string, _ []string, out io.Writer) error {
		close(started)
		_, _ = io.WriteString(out, "building...\n")
		<-ctx.Done()
		return ctx.Err()
	}

	m := New(&fakeDiscovery{projects: demoProjects()}, execFn)
	defer m.Close()

	first, err := m.Start(t.Context(), "cli", "apps", "web", compose.ActionRebuild)
	if err != nil {
		t.Fatalf("Start first: %v", err)
	}
	<-started

	if _, err := m.Start(t.Context(), "web", "apps", "redis", compose.ActionRestart); !errors.Is(err, ErrBusy) {
		t.Fatalf("expected ErrBusy for concurrent job, got %v", err)
	}

	if _, err := m.CancelJob(first.ID); err != nil {
		t.Fatalf("CancelJob: %v", err)
	}
	if err := m.StreamJob(t.Context(), first.ID, nil, nil); err != nil {
		t.Fatalf("StreamJob wait: %v", err)
	}
	detail, err := m.Job(first.ID)
	if err != nil || detail.State != JobCanceled {
		t.Fatalf("expected canceled job, got %+v %v", detail, err)
	}
}

func TestRequestLifecycle(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	execFn := func(_ context.Context, _ string, _ []string, out io.Writer) error {
		_, _ = io.WriteString(out, "restarted\n")
		return nil
	}

	m := New(&fakeDiscovery{projects: demoProjects()}, execFn)
	m.now = func() time.Time { return now }
	defer m.Close()

	req, err := m.CreateRequest(t.Context(), "dev", "apps", "web", compose.ActionRestart)
	if err != nil || req.State != RequestPending {
		t.Fatalf("CreateRequest: %+v %v", req, err)
	}
	if _, err := m.RequestForAgent("other", req.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-agent read allowed: %v", err)
	}
	if _, err := m.CreateRequest(t.Context(), "dev", "apps", "web", compose.ActionRestart); !errors.Is(err, ErrBusy) {
		t.Fatalf("duplicate pending request allowed: %v", err)
	}

	approved, job, err := m.ApproveRequest(t.Context(), req.ID)
	if err != nil || approved.State != RequestApproved || approved.JobID != job.ID {
		t.Fatalf("ApproveRequest: %+v %+v %v", approved, job, err)
	}
	if err := m.StreamJob(t.Context(), job.ID, nil, nil); err != nil {
		t.Fatalf("StreamJob: %v", err)
	}

	// Second request expires after TTL.
	req2, err := m.CreateRequest(t.Context(), "dev", "apps", "redis", compose.ActionRebuild)
	if err != nil {
		t.Fatalf("CreateRequest 2: %v", err)
	}
	now = now.Add(requestTTL + time.Second)
	if _, _, err := m.ApproveRequest(t.Context(), req2.ID); !errors.Is(err, ErrNotPending) {
		t.Fatalf("expired request approved: %v", err)
	}
	got, err := m.RequestForAgent("dev", req2.ID)
	if err != nil || got.State != RequestExpired {
		t.Fatalf("expected expired state, got %+v %v", got, err)
	}
}
