package floo

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GizClaw/flowcraft/core/errdefs"
	"github.com/GizClaw/flowcraft/core/policy"
	"github.com/GizClaw/flowcraft/core/sandbox"
)

// fakeFloo answers the wire calls the backend makes and records the
// create/run arguments it was given.
type fakeFloo struct {
	mu     sync.Mutex
	create map[string]any
	run    map[string]any
	stdin  []byte
	killed bool
}

func (f *fakeFloo) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("missing bearer key")
		}
		if r.Header.Get("Floo-Sandbox-Wire") != "1" {
			t.Errorf("missing wire version header")
		}
		body, _ := io.ReadAll(r.Body)
		line, payload, _ := strings.Cut(string(body), "\n")
		var args map[string]any
		if err := json.Unmarshal([]byte(line), &args); err != nil {
			t.Errorf("bad args line: %v", err)
		}
		call := strings.TrimPrefix(r.URL.Path, "/v1/sandbox/")
		f.mu.Lock()
		defer f.mu.Unlock()
		answer := func(fields map[string]any, data string) {
			encoded, _ := json.Marshal(fields)
			_, _ = w.Write(append(append(encoded, '\n'), data...))
		}
		switch call {
		case "app":
			answer(map[string]any{"app_id": "app-1"}, "")
		case "image":
			answer(map[string]any{"built": true}, "")
		case "create":
			f.create = args
			answer(map[string]any{"sandbox_id": "sbx-1"}, "")
		case "run":
			f.run = args
			// One stdout chunk, already ended, exit code 3.
			answer(map[string]any{
				"process_id": "proc-1",
				"chunks":     []any{[]any{1, 5}},
				"ended":      true,
				"returncode": 3,
			}, "hello")
		case "stdin":
			f.stdin = append(f.stdin, payload...)
			answer(map[string]any{}, "")
		case "kill":
			f.killed = true
			answer(map[string]any{}, "")
		case "terminate":
			answer(map[string]any{"exit_code": 0}, "")
		case "forget", "resize_pty":
			answer(map[string]any{}, "")
		default:
			t.Errorf("unexpected call %q", call)
			answer(map[string]any{}, "")
		}
	})
}

func TestExecThroughFloo(t *testing.T) {
	t.Setenv("FLOWCRAFT_TEST_MARKER", "kept")
	fake := &fakeFloo{}
	server := httptest.NewServer(fake.handler(t))
	defer server.Close()

	confine := sandbox.Confine{
		Net: policy.NetPolicy{Mode: policy.NetAllowList, AllowHosts: []string{"api.example.com", "10.0.0.0/8"}},
		Env: policy.EnvPolicy{Allow: []string{"FLOWCRAFT_TEST_MARKER"}, Inject: map[string]string{"INJECTED": "yes"}},
	}
	runner, err := New(Config{APIKey: "test-key", BaseURL: server.URL}, confine)
	if err != nil {
		t.Fatal(err)
	}
	defer runner.Close()

	result, err := sandbox.Exec(context.Background(), runner, "python3", []string{"-c", "print(1)"},
		sandbox.ExecOptions{WorkDir: "/tmp", Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if result.ExitCode != 3 || result.Stdout != "hello" {
		t.Fatalf("result = %+v", result)
	}
	env, _ := fake.create["env"].(map[string]any)
	if env["FLOWCRAFT_TEST_MARKER"] != "kept" || env["INJECTED"] != "yes" || len(env) != 2 {
		t.Fatalf("create env = %v", env)
	}
	network, _ := fake.create["network"].(map[string]any)
	if got := network["domains"]; len(got.([]any)) != 1 || got.([]any)[0] != "*.api.example.com" {
		t.Fatalf("create network = %v", network)
	}
	if fake.run["workdir"] != "/tmp" {
		t.Fatalf("run args = %v", fake.run)
	}
}

func TestNewRefusesUnenforceableConfine(t *testing.T) {
	cfg := Config{APIKey: "test-key"}
	for name, confine := range map[string]sandbox.Confine{
		"proxy":        {Net: policy.NetPolicy{Mode: policy.NetProxy, Proxy: "http://proxy:8080"}},
		"write set":    {Files: policy.Files{Write: []string{"/srv/out"}}},
		"disk cap":     {Resources: policy.Resources{DiskBytes: 1 << 30}},
		"port host":    {Net: policy.NetPolicy{Mode: policy.NetAllowList, AllowHosts: []string{"api.example.com:443"}}},
		"wildcard":     {Net: policy.NetPolicy{Mode: policy.NetAllowList, AllowHosts: []string{"*.example.com"}}},
		"ordered rule": {Net: policy.NetPolicy{Mode: policy.NetAllowList, Rules: []policy.NetRule{{Action: policy.NetAllow, Host: "api.example.com"}}}},
	} {
		if _, err := New(cfg, confine); !errdefs.IsNotAvailable(err) {
			t.Errorf("%s: err = %v, want NotAvailable", name, err)
		}
	}
	if os.Getenv("FLOO_KEY") == "" && os.Getenv("FLOO_API_KEY") == "" {
		if _, err := New(Config{}, sandbox.Confine{}); err == nil {
			t.Error("missing API key accepted")
		}
	}
}
