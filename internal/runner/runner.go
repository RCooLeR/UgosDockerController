// Package runner executes fixed Docker Compose rebuild and restart jobs with
// live streaming logs, single-job serialization, cancellation and an optional
// pending-request queue for MCP clients.
package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RCooLeR/UgosDockerController/internal/compose"
)

const (
	jobTimeout  = time.Hour
	requestTTL  = 10 * time.Minute
	maxLogBytes = 512 << 10
	maxJobs     = 50
	maxRequests = 50
)

var (
	ErrBusy       = errors.New("another job is already running")
	ErrNotFound   = errors.New("job or request not found")
	ErrNotPending = errors.New("request is no longer pending")
	ErrNotRunning = errors.New("job is not running")
)

// JobState is the lifecycle state of one execution job.
type JobState string

const (
	JobRunning   JobState = "running"
	JobSucceeded JobState = "succeeded"
	JobFailed    JobState = "failed"
	JobCanceled  JobState = "canceled"
)

// RequestState is the lifecycle state of an MCP-submitted approval request.
type RequestState string

const (
	RequestPending  RequestState = "pending"
	RequestApproved RequestState = "approved"
	RequestRejected RequestState = "rejected"
	RequestExpired  RequestState = "expired"
)

// Discovery resolves permitted Compose projects and services.
type Discovery interface {
	Ping(context.Context) error
	List(context.Context) ([]compose.Project, error)
	Get(context.Context, string) (compose.Project, error)
}

var _ Discovery = (*compose.Discoverer)(nil)

// ExecFunc executes one docker CLI invocation in dir and writes combined output to out.
type ExecFunc func(ctx context.Context, dir string, args []string, out io.Writer) error

// DockerCLI runs the docker binary with a clean, deterministic environment so
// controller env vars never leak into Compose interpolation and output stays
// plain text without ANSI cursor escapes.
func DockerCLI(ctx context.Context, dir string, args []string, out io.Writer) error {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"HOME=/tmp",
		"DOCKER_CONFIG=/tmp/docker",
		"COMPOSE_ANSI=never",
		"NO_COLOR=1",
		"BUILDKIT_PROGRESS=plain",
	}
	cmd.Stdout = out
	cmd.Stderr = out
	cmd.WaitDelay = 10 * time.Second
	return cmd.Run()
}

// Job is the summary of one Compose operation.
type Job struct {
	ID       string         `json:"id"`
	Project  string         `json:"project"`
	Service  string         `json:"service,omitempty"`
	Action   compose.Action `json:"action"`
	Source   string         `json:"source"`
	State    JobState       `json:"state"`
	Step     string         `json:"step,omitempty"`
	Commands []string       `json:"commands"`
	Error    string         `json:"error,omitempty"`
	Started  time.Time      `json:"started"`
	Finished time.Time      `json:"finished,omitzero"`
}

// JobDetail includes the captured Docker Compose output for operators only.
type JobDetail struct {
	Job
	Log string `json:"log"`
}

// Request is an agent-submitted operation waiting for human operator approval.
type Request struct {
	ID       string         `json:"id"`
	Agent    string         `json:"agent"`
	Project  string         `json:"project"`
	Service  string         `json:"service,omitempty"`
	Action   compose.Action `json:"action"`
	State    RequestState   `json:"state"`
	JobID    string         `json:"job_id,omitempty"`
	Commands []string       `json:"commands"`
	Created  time.Time      `json:"created"`
	Expires  time.Time      `json:"expires"`
	Updated  time.Time      `json:"updated"`
}

// logBuffer stores bounded output and broadcasts chunks to live subscribers.
type logBuffer struct {
	mu      sync.Mutex
	data    []byte
	dropped int
	closed  bool
	changed chan struct{}
}

func newLogBuffer() *logBuffer {
	return &logBuffer{changed: make(chan struct{})}
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	b.data = append(b.data, p...)
	if len(b.data) > maxLogBytes {
		excess := len(b.data) - maxLogBytes
		b.data = append([]byte(nil), b.data[excess:]...)
		b.dropped += excess
	}
	b.notifyLocked()
	b.mu.Unlock()
	return len(p), nil
}

func (b *logBuffer) Close() {
	b.mu.Lock()
	if !b.closed {
		b.closed = true
		close(b.changed)
	}
	b.mu.Unlock()
}

func (b *logBuffer) notifyLocked() {
	if b.closed {
		return
	}
	close(b.changed)
	b.changed = make(chan struct{})
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.data)
}

type jobRecord struct {
	job      Job
	log      *logBuffer
	cancel   context.CancelFunc
	canceled atomic.Bool
}

// Manager coordinates project discovery, serialized job execution and pending requests.
type Manager struct {
	discovery Discovery
	run       ExecFunc
	baseCtx   context.Context
	stopBase  context.CancelFunc
	now       func() time.Time
	wg        sync.WaitGroup

	mu       sync.Mutex // guards busy, jobs and requests; never held across I/O
	busy     bool
	jobs     []*jobRecord // oldest first
	requests []*Request   // oldest first
}

// New constructs a Manager using discovery and run (defaulting to DockerCLI).
func New(discovery Discovery, run ExecFunc) *Manager {
	if run == nil {
		run = DockerCLI
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{
		discovery: discovery,
		run:       run,
		baseCtx:   ctx,
		stopBase:  cancel,
		now:       func() time.Time { return time.Now().UTC() },
	}
}

// Close cancels any active job and waits for all background goroutines to finish.
func (m *Manager) Close() {
	m.stopBase()
	m.wg.Wait()
}

// Ping checks Docker Engine reachability.
func (m *Manager) Ping(ctx context.Context) error {
	return m.discovery.Ping(ctx)
}

// Projects returns all currently discovered permitted projects.
func (m *Manager) Projects(ctx context.Context) ([]compose.Project, error) {
	return m.discovery.List(ctx)
}

// Project resolves one permitted project by alias or Compose project name.
func (m *Manager) Project(ctx context.Context, name string) (compose.Project, error) {
	return m.discovery.Get(ctx, name)
}

// Start validates the target project/service and starts one serialized Compose job.
func (m *Manager) Start(ctx context.Context, source, project, service string, action compose.Action) (Job, error) {
	p, steps, commands, err := m.plan(ctx, project, service, action)
	if err != nil {
		return Job{}, err
	}
	return m.launch(source, p, service, action, steps, commands)
}

func (m *Manager) plan(ctx context.Context, project, service string, action compose.Action) (compose.Project, []compose.Step, []string, error) {
	p, err := m.discovery.Get(ctx, project)
	if err != nil {
		return compose.Project{}, nil, nil, err
	}
	steps, err := compose.PlanSteps(p, action, service)
	if err != nil {
		return compose.Project{}, nil, nil, err
	}
	commands := make([]string, len(steps))
	for i, s := range steps {
		commands[i] = s.CommandLine()
	}
	return p, steps, commands, nil
}

func (m *Manager) launch(source string, p compose.Project, service string, action compose.Action, steps []compose.Step, commands []string) (Job, error) {
	m.mu.Lock()
	if m.busy {
		m.mu.Unlock()
		return Job{}, ErrBusy
	}
	jobCtx, cancel := context.WithTimeout(m.baseCtx, jobTimeout)
	rec := &jobRecord{
		job: Job{
			ID:       randomID(),
			Project:  p.Alias,
			Service:  service,
			Action:   action,
			Source:   source,
			State:    JobRunning,
			Step:     steps[0].Name,
			Commands: commands,
			Started:  m.now(),
		},
		log:    newLogBuffer(),
		cancel: cancel,
	}
	m.busy = true
	m.jobs = append(m.jobs, rec)
	if len(m.jobs) > maxJobs {
		m.jobs = slices.Delete(m.jobs, 0, 1)
	}
	snapshot := cloneJob(rec.job)
	m.mu.Unlock()

	slog.Info("job started", "id", snapshot.ID, "project", snapshot.Project, "service", snapshot.Service, "action", snapshot.Action, "source", snapshot.Source)
	m.wg.Go(func() {
		defer cancel()
		m.execute(jobCtx, rec, p.WorkingDir, steps)
	})
	return snapshot, nil
}

func (m *Manager) execute(ctx context.Context, rec *jobRecord, dir string, steps []compose.Step) {
	state := JobSucceeded
	errText := ""

	for i, step := range steps {
		m.mu.Lock()
		rec.job.Step = step.Name
		m.mu.Unlock()

		if i > 0 {
			_, _ = io.WriteString(rec.log, "\n")
		}
		_, _ = fmt.Fprintf(rec.log, "$ %s\n", step.CommandLine())

		if err := m.run(ctx, dir, step.Args, rec.log); err != nil {
			if rec.canceled.Load() || errors.Is(ctx.Err(), context.Canceled) {
				state = JobCanceled
				errText = "job canceled"
				_, _ = io.WriteString(rec.log, "\nJob canceled.\n")
			} else {
				state = JobFailed
				errText = fmt.Sprintf("step %s failed: %v", step.Name, err)
				_, _ = fmt.Fprintf(rec.log, "\nStep %s failed: %v\n", step.Name, err)
			}
			break
		}
	}

	if state == JobSucceeded {
		_, _ = io.WriteString(rec.log, "\nCompleted successfully.\n")
	}

	m.mu.Lock()
	rec.job.State = state
	rec.job.Error = errText
	rec.job.Finished = m.now()
	rec.cancel = nil
	m.busy = false
	final := cloneJob(rec.job)
	m.mu.Unlock()

	rec.log.Close()
	slog.Info("job finished", "id", final.ID, "project", final.Project, "service", final.Service, "action", final.Action, "state", final.State, "step", final.Step)
}

// Jobs returns all retained jobs, newest first.
func (m *Manager) Jobs() []Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Job, 0, len(m.jobs))
	for i := len(m.jobs) - 1; i >= 0; i-- {
		out = append(out, cloneJob(m.jobs[i].job))
	}
	return out
}

// Job returns one job and its captured output log.
func (m *Manager) Job(id string) (JobDetail, error) {
	m.mu.Lock()
	rec := m.findJobLocked(id)
	if rec == nil {
		m.mu.Unlock()
		return JobDetail{}, ErrNotFound
	}
	snapshot := cloneJob(rec.job)
	logBuf := rec.log
	m.mu.Unlock()
	return JobDetail{Job: snapshot, Log: logBuf.String()}, nil
}

// CancelJob cancels a running job.
func (m *Manager) CancelJob(id string) (Job, error) {
	m.mu.Lock()
	rec := m.findJobLocked(id)
	if rec == nil {
		m.mu.Unlock()
		return Job{}, ErrNotFound
	}
	if rec.job.State != JobRunning || rec.cancel == nil {
		m.mu.Unlock()
		return Job{}, ErrNotRunning
	}
	rec.canceled.Store(true)
	cancel := rec.cancel
	snapshot := cloneJob(rec.job)
	m.mu.Unlock()

	cancel()
	slog.Info("job cancel requested", "id", snapshot.ID, "project", snapshot.Project)
	return snapshot, nil
}

// StreamJob streams existing and live log chunks and state updates until the
// job completes or ctx is canceled.
func (m *Manager) StreamJob(ctx context.Context, id string, onLog func([]byte) error, onState func(Job) error) error {
	m.mu.Lock()
	rec := m.findJobLocked(id)
	if rec == nil {
		m.mu.Unlock()
		return ErrNotFound
	}
	initial := cloneJob(rec.job)
	logBuf := rec.log
	m.mu.Unlock()

	lastStep := initial.Step
	lastState := initial.State
	if onState != nil {
		if err := onState(initial); err != nil {
			return err
		}
	}

	cursor := 0
	for {
		logBuf.mu.Lock()
		if cursor < logBuf.dropped {
			cursor = logBuf.dropped
		}
		start := cursor - logBuf.dropped
		var chunk []byte
		if start < len(logBuf.data) {
			chunk = bytes.Clone(logBuf.data[start:])
			cursor += len(chunk)
		}
		done := logBuf.closed
		ch := logBuf.changed
		logBuf.mu.Unlock()

		if len(chunk) > 0 && onLog != nil {
			if err := onLog(chunk); err != nil {
				return err
			}
		}

		m.mu.Lock()
		cur := cloneJob(rec.job)
		m.mu.Unlock()

		if onState != nil && (cur.Step != lastStep || cur.State != lastState) {
			lastStep, lastState = cur.Step, cur.State
			if err := onState(cur); err != nil {
				return err
			}
		}

		if done {
			return nil
		}

		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// CreateRequest queues an operator-approval request from an MCP agent.
func (m *Manager) CreateRequest(ctx context.Context, agent, project, service string, action compose.Action) (Request, error) {
	p, _, commands, err := m.plan(ctx, project, service, action)
	if err != nil {
		return Request{}, err
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expireLocked(now)
	for _, r := range m.requests {
		if r.State == RequestPending && r.Project == p.Alias && r.Service == service && r.Action == action {
			return Request{}, ErrBusy
		}
	}
	req := &Request{
		ID:       randomID(),
		Agent:    agent,
		Project:  p.Alias,
		Service:  service,
		Action:   action,
		State:    RequestPending,
		Commands: commands,
		Created:  now,
		Expires:  now.Add(requestTTL),
		Updated:  now,
	}
	m.requests = append(m.requests, req)
	if len(m.requests) > maxRequests {
		m.requests = slices.Delete(m.requests, 0, 1)
	}
	slog.Info("request queued", "id", req.ID, "agent", agent, "project", req.Project, "service", req.Service, "action", req.Action)
	return cloneRequest(*req), nil
}

// Requests returns all retained MCP requests, newest first.
func (m *Manager) Requests() []Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expireLocked(m.now())
	out := make([]Request, 0, len(m.requests))
	for i := len(m.requests) - 1; i >= 0; i-- {
		out = append(out, cloneRequest(*m.requests[i]))
	}
	return out
}

// RequestForAgent returns one request only if it belongs to agent.
func (m *Manager) RequestForAgent(agent, id string) (Request, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expireLocked(m.now())
	for _, r := range m.requests {
		if r.ID == id && r.Agent == agent {
			return cloneRequest(*r), nil
		}
	}
	return Request{}, ErrNotFound
}

// ApproveRequest validates a pending request and starts its Compose job.
// If another job is busy, the request stays pending so it can be retried.
func (m *Manager) ApproveRequest(ctx context.Context, id string) (Request, Job, error) {
	m.mu.Lock()
	m.expireLocked(m.now())
	rec := m.findRequestLocked(id)
	if rec == nil {
		m.mu.Unlock()
		return Request{}, Job{}, ErrNotFound
	}
	if rec.State != RequestPending {
		m.mu.Unlock()
		return Request{}, Job{}, ErrNotPending
	}
	reqCopy := cloneRequest(*rec)
	m.mu.Unlock()

	p, steps, commands, err := m.plan(ctx, reqCopy.Project, reqCopy.Service, reqCopy.Action)
	if err != nil {
		return Request{}, Job{}, err
	}

	m.mu.Lock()
	m.expireLocked(m.now())
	rec = m.findRequestLocked(id)
	if rec == nil {
		m.mu.Unlock()
		return Request{}, Job{}, ErrNotFound
	}
	if rec.State != RequestPending {
		m.mu.Unlock()
		return Request{}, Job{}, ErrNotPending
	}
	if m.busy {
		m.mu.Unlock()
		return Request{}, Job{}, ErrBusy
	}
	m.mu.Unlock()

	job, err := m.launch("mcp:"+reqCopy.Agent, p, reqCopy.Service, reqCopy.Action, steps, commands)
	if err != nil {
		return Request{}, Job{}, err
	}

	m.mu.Lock()
	if rec := m.findRequestLocked(id); rec != nil && rec.State == RequestPending {
		rec.State = RequestApproved
		rec.JobID = job.ID
		rec.Updated = m.now()
		reqCopy = cloneRequest(*rec)
	}
	m.mu.Unlock()

	slog.Info("request approved", "id", reqCopy.ID, "job_id", job.ID, "project", reqCopy.Project, "service", reqCopy.Service)
	return reqCopy, job, nil
}

// RejectRequest marks a pending request as rejected.
func (m *Manager) RejectRequest(id string) (Request, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expireLocked(m.now())
	rec := m.findRequestLocked(id)
	if rec == nil {
		return Request{}, ErrNotFound
	}
	if rec.State != RequestPending {
		return Request{}, ErrNotPending
	}
	rec.State = RequestRejected
	rec.Updated = m.now()
	slog.Info("request rejected", "id", rec.ID, "project", rec.Project, "service", rec.Service)
	return cloneRequest(*rec), nil
}

func (m *Manager) findJobLocked(id string) *jobRecord {
	for _, j := range m.jobs {
		if j.job.ID == id {
			return j
		}
	}
	return nil
}

func (m *Manager) findRequestLocked(id string) *Request {
	for _, r := range m.requests {
		if r.ID == id {
			return r
		}
	}
	return nil
}

func (m *Manager) expireLocked(now time.Time) {
	for _, r := range m.requests {
		if r.State == RequestPending && !now.Before(r.Expires) {
			r.State = RequestExpired
			r.Updated = now
		}
	}
}

func cloneJob(j Job) Job {
	j.Commands = slices.Clone(j.Commands)
	return j
}

func cloneRequest(r Request) Request {
	r.Commands = slices.Clone(r.Commands)
	return r
}

func randomID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
