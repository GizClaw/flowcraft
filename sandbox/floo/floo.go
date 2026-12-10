// Package floo is a sandbox backend whose commands run in a Floo
// sandbox: an isolated micro-VM reached through Floo's API, so nothing
// executes on the host running FlowCraft.
//
// One Runner owns one Floo sandbox, created lazily on the first Start
// from the confine the instance was built with: the environment
// allow-list and injected variables become the sandbox's environment,
// a deny-all or allow-list network posture becomes the sandbox's
// outbound policy (enforced outside the machine), and the resource
// ceiling sizes the machine. Files do not cross the boundary, as with
// sandbox/remote: WorkDir and every path a command names are paths
// inside the sandbox image, a confine that restricts writes is refused
// at construction (FilesystemBounds is not claimed), and host file
// roots in the confine are not mounted. Sessions are Floo processes:
// output is polled into the contract's append-only log, stdin, TTY
// resize and kill map to the matching Floo calls, and signal delivery
// and Watch events are not claimed. The sandbox is terminated when the
// Runner is closed.
//
// Configuration is the deployment settings struct, so registration is
// deploy.BackendImpl("floo", floo.New); the API key itself comes from
// the FLOO_KEY or FLOO_API_KEY environment variable unless Config
// carries one in code. See docs/guides/sandbox.md.
package floo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/GizClaw/flowcraft/core/errdefs"
	"github.com/GizClaw/flowcraft/core/policy"
	"github.com/GizClaw/flowcraft/core/sandbox"
)

const (
	defaultBaseURL = "https://api.getfloo.com"
	// wireVersion is the Floo sandbox wire protocol this backend speaks,
	// the same version the floo-sandbox Python SDK sends.
	wireVersion = "1"
	// defaultApp groups this backend's sandboxes in Floo.
	defaultApp = "flowcraft"
	// defaultDockerfile is Floo's default sandbox image (Debian slim
	// with Python), as the floo-sandbox SDK spells it.
	defaultDockerfile = "FROM python:3.13-slim-trixie\n" +
		"RUN apt-get update\n" +
		"RUN apt-get install -y gcc gfortran build-essential\n" +
		"RUN pip install --upgrade pip wheel uv\n" +
		"RUN echo 'debconf debconf/frontend select Noninteractive' | debconf-set-selections\n"
	// defaultLifetime bounds a sandbox whose Runner is never closed.
	defaultLifetime = time.Hour
	// outputWaitSeconds is how long one output poll waits server-side
	// for more chunks before answering.
	outputWaitSeconds = 20
	// maxRetainedOutput bounds one session's replay log; older output
	// is dropped and a reader behind it gets ErrSequenceGap.
	maxRetainedOutput = 64 << 20
)

// Config is the backend's deployment settings. The zero value is
// usable: the API key is read from FLOO_KEY, then FLOO_API_KEY (the
// variable the floo-sandbox SDK reads), and Floo's public API, app and
// default image are used. APIKey and HTTPClient are code-only and are
// never decoded from a deployment document.
type Config struct {
	// APIKey is the Floo API key. Empty reads FLOO_KEY / FLOO_API_KEY.
	APIKey string `json:"-" yaml:"-"`
	// OrgID names the Floo org to act in (X-Floo-Org-Id). Empty lets
	// Floo pick the key's org; FLOO_ORG_ID is honoured when unset.
	OrgID string `json:"org_id,omitempty" yaml:"org_id,omitempty"`
	// App is the Floo app the sandbox is created under, created if
	// missing. Default "flowcraft".
	App string `json:"app,omitempty" yaml:"app,omitempty"`
	// Dockerfile is the image the sandbox runs. Default is Floo's
	// Debian slim Python image.
	Dockerfile string `json:"dockerfile,omitempty" yaml:"dockerfile,omitempty"`
	// BaseURL overrides the Floo API endpoint (https, or http on this
	// machine). FLOO_API_URL is honoured when unset.
	BaseURL string `json:"base_url,omitempty" yaml:"base_url,omitempty"`
	// LifetimeSeconds bounds the sandbox's life. Default 3600.
	LifetimeSeconds int `json:"lifetime_seconds,omitempty" yaml:"lifetime_seconds,omitempty"`
	// HTTPClient carries the API calls. Default has a 90s timeout,
	// longer than one output poll waits.
	HTTPClient *http.Client `json:"-" yaml:"-"`
}

// Runner is one Floo sandbox behind the sandbox.Runner contract.
type Runner struct {
	confine sandbox.Confine
	cfg     Config
	caps    sandbox.Capabilities
	network map[string]any // nil: public internet
	env     map[string]string

	mu        sync.Mutex
	closed    bool
	sandboxID string
	sessions  map[string]*session
	nextID    int
}

// New builds one backend instance for one session. It makes no network
// call: the Floo sandbox is created on the first Start, so a confine
// this backend cannot enforce (a proxy or MITM posture, a
// write-restricting file set, a disk cap, an allow-list entry Floo
// cannot express) is refused here, where an operator sees it.
// Capabilities is the declaration registration states with
// deploy.Factory.Enforcing, the same value Runner.Capabilities reports.
func Capabilities() sandbox.Capabilities {
	return sandbox.Capabilities{
		Policy: sandbox.Enforcement{
			EnvAllowList: true,
			NetModes:     []policy.NetMode{policy.NetDenyAll, policy.NetAllowList},
			// The machine is sized to the confine's ceiling at
			// creation; a per-call narrowing below that ceiling is
			// not re-enforced inside the sandbox.
			MemoryCap: true,
			CPUCap:    true,
		},
		Features: sandbox.SessionFeatures{TTY: true},
	}
}

func New(cfg Config, confine sandbox.Confine) (*Runner, error) {
	if cfg.APIKey == "" {
		cfg.APIKey = os.Getenv("FLOO_KEY")
	}
	if cfg.APIKey == "" {
		cfg.APIKey = os.Getenv("FLOO_API_KEY")
	}
	if cfg.APIKey == "" {
		return nil, errdefs.Validationf("sandbox/floo: no Floo API key: set FLOO_KEY or FLOO_API_KEY, or Config.APIKey")
	}
	if cfg.OrgID == "" {
		cfg.OrgID = os.Getenv("FLOO_ORG_ID")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = os.Getenv("FLOO_API_URL")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBaseURL
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if u, err := url.Parse(cfg.BaseURL); err != nil || (u.Scheme != "https" &&
		!(u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"))) {
		return nil, errdefs.Validationf("sandbox/floo: base_url %q must be https, or http on this machine", cfg.BaseURL)
	}
	if cfg.App == "" {
		cfg.App = defaultApp
	}
	if cfg.Dockerfile == "" {
		cfg.Dockerfile = defaultDockerfile
	}
	if cfg.LifetimeSeconds < 0 {
		return nil, errdefs.Validationf("sandbox/floo: lifetime_seconds must not be negative")
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 90 * time.Second}
	}
	network, err := networkFields(confine.Net)
	if err != nil {
		return nil, err
	}
	r := &Runner{
		confine:  confine,
		cfg:      cfg,
		network:  network,
		env:      buildEnv(confine.Env),
		sessions: map[string]*session{},
		caps: Capabilities(),
	}
	if err := sandbox.ValidateConfine(confine, r.caps.Policy); err != nil {
		return nil, err
	}
	return r, nil
}

// Capabilities declares the honest surface: env allow-list, deny-all
// and allow-list egress, machine sizing for memory/cpu ceilings, and
// TTY sessions. No signal delivery, no Watch events, no disk cap, no
// filesystem bounds over host paths.
func (r *Runner) Capabilities() sandbox.Capabilities { return r.caps }

// Start runs spec.Argv as a new process in the Floo sandbox, creating
// the sandbox first if this is the instance's first session.
func (r *Runner) Start(ctx context.Context, spec sandbox.SessionSpec) (sandbox.Session, error) {
	if len(spec.Argv) == 0 || strings.TrimSpace(spec.Argv[0]) == "" {
		return nil, errdefs.Validationf("sandbox/floo: argv is required")
	}
	opts, err := r.confine.Narrow(spec.Opts)
	if err != nil {
		return nil, err
	}
	if err := sandbox.ValidateBudgets(opts.Resources, r.caps.Policy); err != nil {
		return nil, err
	}
	workdir := strings.TrimSpace(opts.WorkDir)
	if workdir == "" {
		return nil, errdefs.Validationf("sandbox: workdir is required")
	}
	if !filepath.IsAbs(workdir) {
		return nil, errdefs.Validationf("sandbox: workdir %q must be an absolute path", workdir)
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, errdefs.NotAvailablef("sandbox/floo: runner is closed")
	}
	id := spec.ID
	if id == "" {
		r.nextID++
		id = fmt.Sprintf("floo-%d", r.nextID)
	}
	if _, dup := r.sessions[id]; dup {
		r.mu.Unlock()
		return nil, errdefs.Conflictf("sandbox/floo: session %q already exists", id)
	}
	sess := newSession(r, id, spec)
	r.sessions[id] = sess
	r.mu.Unlock()

	if err := sess.launch(ctx, filepath.Clean(workdir), opts); err != nil {
		r.forget(id)
		return nil, err
	}
	return sess, nil
}

// Attach returns the session with id this runner still manages.
func (r *Runner) Attach(_ context.Context, id string) (sandbox.Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if sess, ok := r.sessions[id]; ok {
		return sess, nil
	}
	return nil, errdefs.NotFoundf("sandbox/floo: no session %q", id)
}

// List snapshots the sessions this runner manages.
func (r *Runner) List(_ context.Context) ([]sandbox.SessionInfo, error) {
	r.mu.Lock()
	sessions := make([]*session, 0, len(r.sessions))
	for _, sess := range r.sessions {
		sessions = append(sessions, sess)
	}
	r.mu.Unlock()
	infos := make([]sandbox.SessionInfo, 0, len(sessions))
	for _, sess := range sessions {
		infos = append(infos, sess.info())
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].StartedAt.Before(infos[j].StartedAt) })
	return infos, nil
}

// Terminate kills the session with id, leaving its log readable until
// it is Closed.
func (r *Runner) Terminate(ctx context.Context, id string) error {
	r.mu.Lock()
	sess, ok := r.sessions[id]
	r.mu.Unlock()
	if !ok {
		return errdefs.NotFoundf("sandbox/floo: no session %q", id)
	}
	return sess.Terminate(ctx)
}

// Close terminates every session and the Floo sandbox itself. Safe to
// call more than once and when nothing was ever started.
func (r *Runner) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	sessions := make([]*session, 0, len(r.sessions))
	for _, sess := range r.sessions {
		sessions = append(sessions, sess)
	}
	sandboxID := r.sandboxID
	r.mu.Unlock()

	var first error
	for _, sess := range sessions {
		if err := sess.Close(); err != nil && first == nil {
			first = err
		}
	}
	if sandboxID != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, _, err := r.call(ctx, "terminate", map[string]any{"sandbox_id": sandboxID}, nil); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func (r *Runner) forget(id string) {
	r.mu.Lock()
	delete(r.sessions, id)
	r.mu.Unlock()
}

// ensureSandbox creates the Floo sandbox on first use: resolve the
// app, wait for the image build, then create with the confine's env,
// network posture and machine size.
func (r *Runner) ensureSandbox(ctx context.Context) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sandboxID != "" {
		return r.sandboxID, nil
	}
	answer, _, err := r.call(ctx, "app", map[string]any{"name": r.cfg.App, "create_if_missing": true}, nil)
	if err != nil {
		return "", err
	}
	appID, _ := answer["app_id"].(string)
	if appID == "" {
		return "", errdefs.Internalf("sandbox/floo: app lookup returned no app_id")
	}
	for {
		answer, _, err = r.call(ctx, "image", map[string]any{"dockerfile": r.cfg.Dockerfile, "seconds": outputWaitSeconds}, nil)
		if err != nil {
			return "", err
		}
		if built, _ := answer["built"].(bool); built {
			break
		}
	}
	lifetime := r.cfg.LifetimeSeconds
	if lifetime == 0 {
		lifetime = int(defaultLifetime / time.Second)
	}
	args := map[string]any{
		"app_id":     appID,
		"timeout":    lifetime,
		"dockerfile": r.cfg.Dockerfile,
	}
	if len(r.env) > 0 {
		args["env"] = r.env
	}
	if r.network != nil {
		args["network"] = r.network
	}
	if res := r.confine.Resources; res.CPUMillicores > 0 || res.MemoryBytes > 0 {
		if res.CPUMillicores > 0 {
			cores := float64(res.CPUMillicores) / 1000
			args["cpu"] = []float64{math.Max(0.25, cores), math.Max(1, math.Ceil(cores))}
		}
		if res.MemoryBytes > 0 {
			mib := int(math.Ceil(float64(res.MemoryBytes) / (1 << 20)))
			args["memory"] = []int{max(512, mib), max(512, mib)}
		}
	}
	answer, _, err = r.call(ctx, "create", args, nil)
	if err != nil {
		return "", err
	}
	id, _ := answer["sandbox_id"].(string)
	if id == "" {
		return "", errdefs.Internalf("sandbox/floo: create returned no sandbox_id")
	}
	r.sandboxID = id
	return id, nil
}

// call makes one Floo sandbox wire call: POST /v1/sandbox/<call> with
// a JSON line of arguments followed by the payload bytes; the answer
// has the same shape. An error answer names what Floo raised.
func (r *Runner) call(ctx context.Context, name string, args map[string]any, payload []byte) (map[string]any, []byte, error) {
	line, err := json.Marshal(args)
	if err != nil {
		return nil, nil, errdefs.Internalf("sandbox/floo: encode %s: %v", name, err)
	}
	body := append(append(line, '\n'), payload...)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.cfg.BaseURL+"/v1/sandbox/"+name, bytes.NewReader(body))
	if err != nil {
		return nil, nil, errdefs.Internalf("sandbox/floo: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+r.cfg.APIKey)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("User-Agent", "flowcraft-sandbox-floo")
	req.Header.Set("Floo-Sandbox-Wire", wireVersion)
	if r.cfg.OrgID != "" {
		req.Header.Set("X-Floo-Org-Id", r.cfg.OrgID)
	}
	resp, err := r.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, nil, errdefs.NotAvailablef("sandbox/floo: %s: %v", name, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, nil, errdefs.NotAvailablef("sandbox/floo: %s: %v", name, err)
	}
	if resp.StatusCode != http.StatusOK {
		snippet := strings.TrimSpace(string(data))
		if len(snippet) > 300 {
			snippet = snippet[:300]
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return nil, nil, errdefs.Unauthorizedf("sandbox/floo: %s: Floo answered %d: %s", name, resp.StatusCode, snippet)
		}
		return nil, nil, errdefs.NotAvailablef("sandbox/floo: %s: Floo answered %d: %s", name, resp.StatusCode, snippet)
	}
	head, rest, _ := bytes.Cut(data, []byte("\n"))
	var answer map[string]any
	if err := json.Unmarshal(head, &answer); err != nil {
		return nil, nil, errdefs.Internalf("sandbox/floo: %s: answer made no sense", name)
	}
	if raised, ok := answer["error"].(map[string]any); ok {
		kind, _ := raised["raised"].(string)
		message, _ := raised["message"].(string)
		switch kind {
		case "NotFoundError":
			return nil, nil, errdefs.NotFoundf("sandbox/floo: %s: %s", name, message)
		case "ConflictError", "AlreadyExistsError":
			return nil, nil, errdefs.Conflictf("sandbox/floo: %s: %s", name, message)
		case "InvalidError":
			return nil, nil, errdefs.Validationf("sandbox/floo: %s: %s", name, message)
		default:
			return nil, nil, errdefs.NotAvailablef("sandbox/floo: %s: %s", name, message)
		}
	}
	return answer, rest, nil
}

// buildEnv projects the confine's env policy onto the sandbox
// environment: an allow-list forwards only those host variables, a nil
// allow-list inherits the host environment (the local backend's
// semantics; name an allow-list to keep host secrets out of the
// sandbox), and Inject wins over both.
func buildEnv(p policy.EnvPolicy) map[string]string {
	env := map[string]string{}
	if p.Allow == nil {
		for _, kv := range os.Environ() {
			if k, v, ok := strings.Cut(kv, "="); ok {
				env[k] = v
			}
		}
	} else {
		for _, name := range p.Allow {
			if v, ok := os.LookupEnv(name); ok {
				env[name] = v
			}
		}
	}
	for k, v := range p.Inject {
		env[k] = v
	}
	return env
}

// networkFields maps the confine's egress posture onto Floo's network
// policy. A bare allow-list domain means the domain and its
// subdomains in both vocabularies ("*.example.com" on the Floo wire);
// entries Floo cannot express (a port, a subdomains-only wildcard,
// ordered rules) are refused rather than widened.
func networkFields(net policy.NetPolicy) (map[string]any, error) {
	switch net.Mode {
	case policy.NetDefault:
		if len(net.AllowHosts) > 0 || len(net.Rules) > 0 {
			return nil, errdefs.NotAvailablef("sandbox/floo: allow_hosts/rules need mode allow_list")
		}
		return nil, nil
	case policy.NetDenyAll:
		return map[string]any{"blocked": true}, nil
	case policy.NetAllowList:
		if len(net.Rules) > 0 {
			return nil, errdefs.NotAvailablef("sandbox/floo: ordered net rules cannot be expressed as a Floo allow-list; use allow_hosts")
		}
		var cidrs, domains []string
		for _, host := range net.AllowHosts {
			host = strings.TrimSpace(strings.ToLower(host))
			switch {
			case host == "":
				return nil, errdefs.Validationf("sandbox/floo: empty allow_hosts entry")
			case strings.HasPrefix(host, "*."):
				return nil, errdefs.NotAvailablef("sandbox/floo: allow_hosts %q is subdomains-only, which Floo cannot express; name the bare domain", host)
			}
			if prefix, err := netip.ParsePrefix(host); err == nil {
				cidrs = append(cidrs, prefix.Masked().String())
				continue
			}
			if addr, err := netip.ParseAddr(host); err == nil {
				bits := 32
				if addr.Is6() {
					bits = 128
				}
				cidrs = append(cidrs, netip.PrefixFrom(addr, bits).String())
				continue
			}
			if strings.Contains(host, ":") {
				return nil, errdefs.NotAvailablef("sandbox/floo: allow_hosts %q names a port, which Floo cannot express", host)
			}
			domains = append(domains, "*."+strings.TrimSuffix(host, "."))
		}
		if cidrs == nil {
			cidrs = []string{}
		}
		if domains == nil {
			domains = []string{}
		}
		return map[string]any{"cidrs": cidrs, "domains": domains}, nil
	default:
		return nil, errdefs.NotAvailablef("sandbox/floo: network mode %q is not enforced by this backend", net.Mode)
	}
}

// session is one Floo process behind the sandbox.Session contract. A
// poller goroutine appends its output to the log; readers take it by
// byte cursor.
type session struct {
	runner    *Runner
	id        string
	spec      sandbox.SessionSpec
	startedAt time.Time

	mu         sync.Mutex
	changed    chan struct{} // closed and replaced on every state change
	processID  string
	chunks     []sandbox.OutputChunk
	droppedSeq int64 // bytes trimmed from the log's head
	totalSeq   int64
	ended      bool
	exit       sandbox.SessionExit
	waitErr    error
	terminated bool
	closed     bool
	inputEnded bool
}

func newSession(r *Runner, id string, spec sandbox.SessionSpec) *session {
	return &session{
		runner:    r,
		id:        id,
		spec:      spec,
		startedAt: time.Now(),
		changed:   make(chan struct{}),
	}
}

func (s *session) broadcastLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// launch starts the process and its output poller.
func (s *session) launch(ctx context.Context, workdir string, opts sandbox.ExecOptions) error {
	sandboxID, err := s.runner.ensureSandbox(ctx)
	if err != nil {
		return err
	}
	args := map[string]any{
		"sandbox_id": sandboxID,
		"args":       s.spec.Argv,
		"workdir":    workdir,
		"env":        map[string]string{},
		"timeout":    nil,
	}
	if opts.Timeout > 0 {
		args["timeout"] = opts.Timeout.Seconds()
	}
	if s.spec.TTY {
		rows, cols := s.spec.Rows, s.spec.Cols
		if rows <= 0 {
			rows = 24
		}
		if cols <= 0 {
			cols = 80
		}
		args["pty"] = []int{rows, cols}
	}
	answer, payload, err := s.runner.call(ctx, "run", args, nil)
	if err != nil {
		return err
	}
	processID, _ := answer["process_id"].(string)
	if processID == "" {
		return errdefs.Internalf("sandbox/floo: run returned no process_id")
	}
	s.mu.Lock()
	s.processID = processID
	taken := s.ingestLocked(answer, payload)
	ended, _ := answer["ended"].(bool)
	if ended {
		s.finishLocked(answer)
	}
	s.mu.Unlock()
	if ended {
		s.forgetRemote()
	} else {
		go s.poll(taken)
	}
	return nil
}

// poll asks Floo for output chunks after the ones already taken until
// the process ends.
func (s *session) poll(taken int) {
	for {
		answer, payload, err := s.runner.call(context.Background(), "output", map[string]any{
			"sandbox_id": s.runner.sandboxIDValue(),
			"process_id": s.processID,
			"after":      taken,
			"seconds":    outputWaitSeconds,
		}, nil)
		if err != nil {
			s.mu.Lock()
			if !s.ended {
				s.ended = true
				s.exit = sandbox.SessionExit{Code: -1, Reason: sandbox.SessionUnenforceable}
				s.waitErr = errdefs.NotAvailablef("sandbox/floo: output lost: %v", err)
				s.broadcastLocked()
			}
			s.mu.Unlock()
			return
		}
		s.mu.Lock()
		if after, ok := answer["after"].(float64); ok && int(after) > taken {
			taken = int(after)
		}
		taken += s.ingestLocked(answer, payload)
		ended, _ := answer["ended"].(bool)
		if ended {
			s.finishLocked(answer)
		}
		s.mu.Unlock()
		if ended {
			s.forgetRemote()
			return
		}
	}
}

func (r *Runner) sandboxIDValue() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sandboxID
}

func (s *session) forgetRemote() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, _, _ = s.runner.call(ctx, "forget", map[string]any{
		"sandbox_id": s.runner.sandboxIDValue(),
		"process_id": s.processID,
	}, nil)
}

// ingestLocked appends one answer's chunks ([fd, size] pairs over the
// payload) to the log and returns how many chunks it held.
func (s *session) ingestLocked(answer map[string]any, payload []byte) int {
	raw, _ := answer["chunks"].([]any)
	offset := 0
	for _, item := range raw {
		pair, _ := item.([]any)
		if len(pair) != 2 {
			continue
		}
		fd, _ := pair[0].(float64)
		size, _ := pair[1].(float64)
		n := int(size)
		if n < 0 || offset+n > len(payload) {
			n = max(0, len(payload)-offset)
		}
		data := append([]byte(nil), payload[offset:offset+n]...)
		offset += n
		stream := sandbox.SessionStreamStdout
		switch {
		case s.spec.TTY:
			stream = sandbox.SessionStreamTTY
		case fd == 2:
			stream = sandbox.SessionStreamStderr
		}
		if n > 0 {
			s.chunks = append(s.chunks, sandbox.OutputChunk{Seq: s.totalSeq, Stream: stream, Data: data})
			s.totalSeq += int64(n)
		}
	}
	for s.totalSeq-s.droppedSeq > maxRetainedOutput && len(s.chunks) > 0 {
		head := s.chunks[0]
		s.chunks = s.chunks[1:]
		s.droppedSeq = head.Seq + int64(len(head.Data))
	}
	s.broadcastLocked()
	return len(raw)
}

// finishLocked records the exit an ended answer carries.
func (s *session) finishLocked(answer map[string]any) {
	s.ended = true
	timedOut, _ := answer["timed_out"].(bool)
	code, hasCode := answer["returncode"].(float64)
	switch {
	case s.terminated:
		s.exit = sandbox.SessionExit{Code: -1, Reason: sandbox.SessionTerminated}
	case timedOut:
		s.exit = sandbox.SessionExit{Code: -1, Reason: sandbox.SessionTimedOut}
		s.waitErr = errdefs.Timeoutf("sandbox/floo: command timed out")
	case !hasCode:
		s.exit = sandbox.SessionExit{Code: -1, Reason: sandbox.SessionUnenforceable}
		s.waitErr = errdefs.NotAvailablef("sandbox/floo: command ended without an exit code")
	case code < 0:
		s.exit = sandbox.SessionExit{Code: -1, Signal: int(-code), Reason: sandbox.SessionSignaled}
	default:
		s.exit = sandbox.SessionExit{Code: int(code), Reason: sandbox.SessionExited}
	}
	s.broadcastLocked()
}

func (s *session) ID() string { return s.id }

// PID is 0: the process runs in the Floo sandbox, not on this host.
func (s *session) PID() int { return 0 }

func (s *session) Capabilities() sandbox.SessionCapabilities {
	return sandbox.SessionCapabilities{
		TTY:   s.spec.TTY,
		Stdin: s.spec.TTY || s.spec.Stdin,
	}
}

func (s *session) info() sandbox.SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	info := sandbox.SessionInfo{
		ID:        s.id,
		Argv:      append([]string(nil), s.spec.Argv...),
		TTY:       s.spec.TTY,
		StartedAt: s.startedAt,
		Running:   !s.ended,
	}
	if s.ended {
		exit := s.exit
		info.Exit = &exit
	}
	return info
}

// Read returns log output after afterSeq, blocking until some is
// available, the process ends, or ctx is done.
func (s *session) Read(ctx context.Context, afterSeq int64, maxBytes int) (sandbox.SessionOutput, error) {
	if maxBytes <= 0 {
		maxBytes = 256 << 10
	}
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return sandbox.SessionOutput{}, sandbox.ErrSessionClosed
		}
		if afterSeq < s.droppedSeq {
			s.mu.Unlock()
			return sandbox.SessionOutput{}, sandbox.ErrSequenceGap
		}
		var out sandbox.SessionOutput
		remaining := maxBytes
		for _, chunk := range s.chunks {
			end := chunk.Seq + int64(len(chunk.Data))
			if end <= afterSeq || remaining <= 0 {
				continue
			}
			start := max(afterSeq, chunk.Seq)
			data := chunk.Data[start-chunk.Seq:]
			if len(data) > remaining {
				data = data[:remaining]
			}
			out.Chunks = append(out.Chunks, sandbox.OutputChunk{Seq: start, Stream: chunk.Stream, Data: data})
			remaining -= len(data)
			out.NextSeq = start + int64(len(data))
		}
		if len(out.Chunks) == 0 {
			out.NextSeq = max(afterSeq, s.totalSeq)
			if s.ended {
				out.EOF = true
				s.mu.Unlock()
				return out, nil
			}
			changed := s.changed
			s.mu.Unlock()
			select {
			case <-changed:
				continue
			case <-ctx.Done():
				return sandbox.SessionOutput{}, errdefs.FromContext(ctx.Err())
			}
		}
		out.EOF = s.ended && out.NextSeq >= s.totalSeq
		s.mu.Unlock()
		return out, nil
	}
}

// Write sends data to the process's stdin.
func (s *session) Write(ctx context.Context, data []byte) error {
	s.mu.Lock()
	closed, ended, inputEnded := s.closed, s.ended, s.inputEnded
	s.mu.Unlock()
	if closed {
		return sandbox.ErrSessionClosed
	}
	if !s.spec.TTY && !s.spec.Stdin {
		return errdefs.NotAvailablef("sandbox: session started without stdin; set SessionSpec.Stdin to stream input")
	}
	if len(data) == 0 || ended || inputEnded {
		return nil
	}
	_, _, err := s.runner.call(ctx, "stdin", map[string]any{
		"sandbox_id": s.runner.sandboxIDValue(),
		"process_id": s.processID,
		"end":        false,
	}, data)
	if errdefs.IsNotFound(err) {
		return nil // the command already ended
	}
	return err
}

// CloseInput ends the process's stdin.
func (s *session) CloseInput() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return sandbox.ErrSessionClosed
	}
	if s.spec.TTY {
		s.mu.Unlock()
		return errdefs.NotAvailablef("sandbox: cannot close input on a TTY session")
	}
	if !s.spec.Stdin || s.inputEnded || s.ended {
		s.mu.Unlock()
		return nil
	}
	s.inputEnded = true
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, _, err := s.runner.call(ctx, "stdin", map[string]any{
		"sandbox_id": s.runner.sandboxIDValue(),
		"process_id": s.processID,
		"end":        true,
	}, nil)
	if errdefs.IsNotFound(err) {
		return nil
	}
	return err
}

// Resize sets the TTY window size.
func (s *session) Resize(ctx context.Context, rows, cols int) error {
	if !s.spec.TTY {
		return errdefs.NotAvailablef("sandbox: resize needs a TTY session")
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return sandbox.ErrSessionClosed
	}
	_, _, err := s.runner.call(ctx, "resize_pty", map[string]any{
		"sandbox_id": s.runner.sandboxIDValue(),
		"process_id": s.processID,
		"rows":       rows,
		"columns":    cols,
	}, nil)
	if errdefs.IsNotFound(err) {
		return nil
	}
	return err
}

// Signal is not claimed: Floo can kill a process, not interrupt it.
func (s *session) Signal(context.Context, sandbox.SessionSignal) error {
	return errdefs.NotAvailablef("sandbox/floo: signal delivery is not supported; use Terminate")
}

// Watch is not claimed: pull-based Read is the delivery path.
func (s *session) Watch(context.Context) (sandbox.SessionWatcher, error) {
	return nil, errdefs.NotAvailablef("sandbox/floo: watch events are not supported; use Read")
}

// Terminate kills the process and waits for its exit to be recorded.
// The log stays readable until Close.
func (s *session) Terminate(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return sandbox.ErrSessionClosed
	}
	if s.ended {
		s.mu.Unlock()
		return nil
	}
	s.terminated = true
	s.mu.Unlock()
	_, _, err := s.runner.call(ctx, "kill", map[string]any{
		"sandbox_id": s.runner.sandboxIDValue(),
		"process_id": s.processID,
	}, nil)
	if err != nil && !errdefs.IsNotFound(err) {
		return err
	}
	_, err = s.Wait(ctx)
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// Wait blocks until the process exits and returns the cached outcome.
func (s *session) Wait(ctx context.Context) (sandbox.SessionExit, error) {
	for {
		s.mu.Lock()
		if s.ended {
			exit, err := s.exit, s.waitErr
			s.mu.Unlock()
			return exit, err
		}
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return sandbox.SessionExit{}, errdefs.FromContext(ctx.Err())
		}
	}
}

// Close terminates a still-running process, releases the log, and
// forgets the session. Idempotent; Wait stays usable.
func (s *session) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	ended := s.ended
	s.mu.Unlock()
	var err error
	if !ended {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err = s.Terminate(ctx)
		cancel()
	}
	s.mu.Lock()
	s.closed = true
	s.chunks = nil
	s.broadcastLocked()
	s.mu.Unlock()
	s.runner.forget(s.id)
	return err
}

var (
	_ sandbox.Runner          = (*Runner)(nil)
	_ sandbox.SessionAttacher = (*Runner)(nil)
	_ sandbox.Session         = (*session)(nil)
)
