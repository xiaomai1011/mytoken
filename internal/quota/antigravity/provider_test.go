package antigravity

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nerv-base/mytoken/internal/quota/plan"
)

const usageJSON = `{
  "conversation_id": "",
  "status": "SUCCESS",
  "response": "Gemini Models\tWeekly Limit Remaining\t50%\t2026-12-01T00:33:08Z\nGemini Models\tFive Hour Limit Remaining\t25%\t2026-11-24T18:23:03Z\nClaude and GPT models\tWeekly Limit Remaining\t100%\t1970-01-01T00:00:00Z\n",
  "command": {
    "name": "usage",
    "data": {
      "description": "Within each group, models share a weekly limit and a 5-hour limit.",
      "groups": [
        {
          "name": "Gemini Models",
          "description": "Models within this group: Gemini 4 Neon",
          "buckets": [
            {"id":"gemini-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":0.5,"reset_time":"2026-12-01T00:33:08Z"},
            {"id":"gemini-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":0.25,"reset_time":"2026-11-24T18:23:03Z"}
          ]
        },
        {
          "name": "Claude and GPT models",
          "buckets": [
            {"id":"3p-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":1,"reset_time":"1970-01-01T00:00:00Z"}
          ]
        }
      ]
    }
  }
}`

const usageText = "Gemini Models\tWeekly Limit Remaining\t50%\t2026-12-01T00:33:08Z\n" +
	"Gemini Models\tFive Hour Limit Remaining\t25%\t2026-11-24T18:23:03Z\n" +
	"Claude and GPT models\tWeekly Limit Remaining\t100%\t1970-01-01T00:00:00Z\n"

func cliProvider(t *testing.T, now time.Time, command CommandFunc) *Provider {
	t.Helper()
	return New(Options{
		Home: t.TempDir(),
		Now:  func() time.Time { return now },
		LookPath: func(string) (string, error) {
			return "/opt/homebrew/bin/agy", nil
		},
		Command: command,
	})
}

func TestFetchFromCLI(t *testing.T) {
	now := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	var gotBinary string
	var gotArgs []string
	p := cliProvider(t, now, func(_ context.Context, binary string, args ...string) ([]byte, []byte, error) {
		gotBinary = binary
		gotArgs = append([]string(nil), args...)
		return []byte(usageJSON), nil, nil
	})

	snap, err := p.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if gotBinary != "/opt/homebrew/bin/agy" {
		t.Errorf("binary = %q", gotBinary)
	}
	wantArgs := []string{"-p", "/usage", "--output-format", "json"}
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Errorf("args = %v, want %v", gotArgs, wantArgs)
	}
	if snap.Provider != ProviderID || snap.Plan != "Gemini" || snap.Source != plan.SourceAPI {
		t.Errorf("snapshot = %+v", snap)
	}
	if !snap.FetchedAt.Equal(now) {
		t.Errorf("FetchedAt = %v, want %v", snap.FetchedAt, now)
	}
	byName := windowMap(snap.Windows)
	if len(byName) != 2 {
		t.Fatalf("windows = %+v, want 2", snap.Windows)
	}
	if got := byName["week"].UsedPercent; got != 50 {
		t.Errorf("week UsedPercent = %v, want 50", got)
	}
	if got := byName["5h"].UsedPercent; got != 75 {
		t.Errorf("5h UsedPercent = %v, want 75", got)
	}
	wantReset := time.Date(2026, 11, 24, 18, 23, 3, 0, time.UTC)
	if !byName["5h"].ResetsAt.Equal(wantReset) {
		t.Errorf("5h ResetsAt = %v, want %v", byName["5h"].ResetsAt, wantReset)
	}
}

func TestFetchTextFallback(t *testing.T) {
	p := cliProvider(t, time.Now(), func(context.Context, string, ...string) ([]byte, []byte, error) {
		return []byte(usageText), nil, nil
	})
	snap, err := p.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	byName := windowMap(snap.Windows)
	if len(byName) != 2 {
		t.Fatalf("windows = %+v, want 2", snap.Windows)
	}
	if got := byName["week"].UsedPercent; got != 50 {
		t.Errorf("week UsedPercent = %v, want 50", got)
	}
	if got := byName["5h"].UsedPercent; got != 75 {
		t.Errorf("5h UsedPercent = %v, want 75", got)
	}
}

func TestFetchAuthenticationFailure(t *testing.T) {
	p := cliProvider(t, time.Now(), func(context.Context, string, ...string) ([]byte, []byte, error) {
		return nil, []byte("Authentication required. Please visit the URL to log in:\nhttps://accounts.google.com/o/oauth2/auth?..."), errors.New("exit status 1")
	})
	_, err := p.Fetch(context.Background())
	if !plan.IsReason(err, plan.ReasonUnauthorized) {
		t.Fatalf("err = %v, want unauthorized", err)
	}
}

func TestFetchCommandFailure(t *testing.T) {
	p := cliProvider(t, time.Now(), func(context.Context, string, ...string) ([]byte, []byte, error) {
		return nil, []byte("boom"), errors.New("exit status 1")
	})
	_, err := p.Fetch(context.Background())
	if !plan.IsReason(err, plan.ReasonSourceUnreadable) {
		t.Fatalf("err = %v, want source_unreadable", err)
	}
}

func TestFetchMissingBinary(t *testing.T) {
	p := New(Options{
		Home:     t.TempDir(),
		Binary:   "agy-not-installed-for-this-test",
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
	})
	if p.Detect(context.Background()) {
		t.Fatal("Detect = true, want false")
	}
	_, err := p.Fetch(context.Background())
	if !plan.IsReason(err, plan.ReasonNoCredentials) {
		t.Fatalf("err = %v, want no_credentials", err)
	}
}

func TestFetchMalformed(t *testing.T) {
	p := cliProvider(t, time.Now(), func(context.Context, string, ...string) ([]byte, []byte, error) {
		return []byte("not json"), nil, nil
	})
	_, err := p.Fetch(context.Background())
	if !plan.IsReason(err, plan.ReasonMalformed) {
		t.Fatalf("err = %v, want malformed_response", err)
	}
}

func TestFetchNoGeminiGroup(t *testing.T) {
	p := cliProvider(t, time.Now(), func(context.Context, string, ...string) ([]byte, []byte, error) {
		return []byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Claude and GPT models","buckets":[{"id":"3p-5h","remaining_fraction":1}]}]}}}`), nil, nil
	})
	_, err := p.Fetch(context.Background())
	if !plan.IsReason(err, plan.ReasonNoData) {
		t.Fatalf("err = %v, want no_data", err)
	}
}

func TestFetchStatusError(t *testing.T) {
	p := cliProvider(t, time.Now(), func(context.Context, string, ...string) ([]byte, []byte, error) {
		return []byte(`{"status":"ERROR","error":"authentication failed or timed out"}`), nil, errors.New("exit status 1")
	})
	_, err := p.Fetch(context.Background())
	if !plan.IsReason(err, plan.ReasonUnauthorized) {
		t.Fatalf("err = %v, want unauthorized", err)
	}
}

func TestDetect(t *testing.T) {
	home := t.TempDir()
	agyDir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(agyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := New(Options{
		Home:     home,
		LookPath: func(string) (string, error) { return "/usr/local/bin/agy", nil },
	})
	if !p.Detect(context.Background()) {
		t.Fatal("Detect = false, want true")
	}
	if err := os.RemoveAll(agyDir); err != nil {
		t.Fatal(err)
	}
	if p.Detect(context.Background()) {
		t.Fatal("Detect = true without the CLI data dir")
	}
}

func TestDetectFindsUserLocalBinary(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "agy"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".gemini", "antigravity-cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := New(Options{
		Home:     home,
		LookPath: func(string) (string, error) { return "", errors.New("not on PATH") },
	})
	path, ok := p.resolveBinary()
	if !ok || path != filepath.Join(dir, "agy") {
		t.Fatalf("resolveBinary = %q, %v", path, ok)
	}
	if !p.Detect(context.Background()) {
		t.Fatal("Detect = false, want true")
	}
}

func TestDefaultAgyDirHonorsGEMINICLIHOME(t *testing.T) {
	p := New(Options{
		Home: "/Users/example",
		Getenv: func(key string) string {
			if key == "GEMINI_CLI_HOME" {
				return "/custom/gemini"
			}
			return ""
		},
	})
	if want := filepath.Join("/custom/gemini", "antigravity-cli"); p.agyDir != want {
		t.Errorf("agyDir = %q, want %q", p.agyDir, want)
	}
}

func TestBucketWindowName(t *testing.T) {
	tests := []struct {
		b    summaryBucket
		want string
	}{
		{summaryBucket{BucketID: "gemini-weekly"}, "week"},
		{summaryBucket{BucketID: "gemini-5h"}, "5h"},
		{summaryBucket{BucketID: "x", Window: "weekly"}, "week"},
		{summaryBucket{BucketID: "custom"}, "custom"},
	}
	for _, tt := range tests {
		if got := bucketWindowName(tt.b); got != tt.want {
			t.Errorf("bucketWindowName(%+v) = %q, want %q", tt.b, got, tt.want)
		}
	}
}

func TestWindowFromLabel(t *testing.T) {
	tests := map[string]string{
		"Weekly Limit Remaining":       "weekly",
		"Five Hour Limit Remaining":    "5h",
		"Something Else":               "",
		"5-hour Limit Remaining":       "5h",
		"Not weekly but contains week": "weekly",
	}
	for label, want := range tests {
		if got := windowFromLabel(label); got != want {
			t.Errorf("windowFromLabel(%q) = %q, want %q", label, got, want)
		}
	}
}

func TestClassifyCommandError(t *testing.T) {
	tests := []struct {
		stderr string
		want   plan.Reason
	}{
		{"Authentication required", plan.ReasonUnauthorized},
		{"please log in", plan.ReasonUnauthorized},
		{"rate limit exceeded", plan.ReasonRateLimited},
		{"unsupported platform", plan.ReasonUnsupported},
		{"something else", plan.ReasonSourceUnreadable},
	}
	for _, tt := range tests {
		err := classifyCommandError([]byte(tt.stderr))
		if !plan.IsReason(err, tt.want) {
			t.Errorf("classifyCommandError(%q) = %v, want %s", tt.stderr, err, tt.want)
		}
	}
}

func windowMap(windows []plan.Window) map[string]plan.Window {
	out := make(map[string]plan.Window, len(windows))
	for _, w := range windows {
		out[w.Name] = w
	}
	return out
}

func TestParseUsageTextIgnoresBadLines(t *testing.T) {
	reply := parseUsageText("no tabs here\nGemini Models\tWeekly Limit Remaining\tnot-a-percent\tx\n")
	if reply != nil {
		t.Fatalf("reply = %+v, want nil", reply)
	}
}

func TestParseUsageTextTrimsCR(t *testing.T) {
	reply := parseUsageText("Gemini Models\tWeekly Limit Remaining\t50%\t2026-12-01T00:33:08Z\r\n")
	if reply == nil || len(reply.Groups) != 1 || len(reply.Groups[0].Buckets) != 1 {
		t.Fatalf("reply = %+v", reply)
	}
	if got := *reply.Groups[0].Buckets[0].RemainingFraction; got != 0.5 {
		t.Errorf("remaining = %v, want 0.5", got)
	}
	if !strings.HasPrefix(reply.Groups[0].DisplayName, "Gemini") {
		t.Errorf("group = %q", reply.Groups[0].DisplayName)
	}
}

type preflightTransport func(*http.Request) (*http.Response, error)

func (f preflightTransport) Do(r *http.Request) (*http.Response, error) { return f(r) }

func failingPreflight() plan.Transport {
	return preflightTransport(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial tcp: connection refused")
	})
}

func TestFetchPreflightFailureSkipsCommand(t *testing.T) {
	called := false
	p := New(Options{
		Home:     t.TempDir(),
		LookPath: func(string) (string, error) { return "/opt/homebrew/bin/agy", nil },
		Command: func(context.Context, string, ...string) ([]byte, []byte, error) {
			called = true
			return []byte(usageJSON), nil, nil
		},
		Transport: failingPreflight(),
	})
	_, err := p.Fetch(context.Background())
	if !errors.Is(err, ErrNetworkUnreachable) {
		t.Fatalf("err = %v, want ErrNetworkUnreachable", err)
	}
	if !plan.IsReason(err, plan.ReasonNetwork) {
		t.Fatalf("err = %v, want network reason", err)
	}
	if called {
		t.Fatal("command ran despite failed preflight")
	}
}

func TestFetchCallerCanceledInPreflight(t *testing.T) {
	called := false
	started := make(chan struct{})
	transport := preflightTransport(func(r *http.Request) (*http.Response, error) {
		close(started)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	p := New(Options{
		Home:     t.TempDir(),
		LookPath: func(string) (string, error) { return "/opt/homebrew/bin/agy", nil },
		Command: func(context.Context, string, ...string) ([]byte, []byte, error) {
			called = true
			return []byte(usageJSON), nil, nil
		},
		PreflightEndpoint: "https://example.invalid/.well-known/openid-configuration",
		Transport:         transport,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := p.Fetch(ctx)
		done <- err
	}()
	<-started
	cancel()
	err := <-done
	if !plan.IsReason(err, plan.ReasonCanceled) {
		t.Fatalf("err = %v, want canceled", err)
	}
	if errors.Is(err, ErrNetworkUnreachable) {
		t.Fatalf("err = %v, must not be reported as ErrNetworkUnreachable", err)
	}
	if called {
		t.Fatal("command ran despite caller cancellation in preflight")
	}
}

func TestFetchPreflightTimeoutIsNetworkUnreachable(t *testing.T) {
	called := false
	transport := preflightTransport(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	p := New(Options{
		Home:     t.TempDir(),
		LookPath: func(string) (string, error) { return "/opt/homebrew/bin/agy", nil },
		Command: func(context.Context, string, ...string) ([]byte, []byte, error) {
			called = true
			return []byte(usageJSON), nil, nil
		},
		PreflightEndpoint: "https://example.invalid/.well-known/openid-configuration",
		PreflightTimeout:  30 * time.Millisecond,
		Transport:         transport,
	})
	_, err := p.Fetch(context.Background())
	if !errors.Is(err, ErrNetworkUnreachable) || !plan.IsReason(err, plan.ReasonNetwork) {
		t.Fatalf("err = %v, want ErrNetworkUnreachable/network", err)
	}
	if called {
		t.Fatal("command ran despite preflight timeout")
	}
}

func TestLoginPreflightFailureSkipsInteractive(t *testing.T) {
	called := false
	p := New(Options{
		Home:     t.TempDir(),
		LookPath: func(string) (string, error) { return "/opt/homebrew/bin/agy", nil },
		Command:  func(context.Context, string, ...string) ([]byte, []byte, error) { return nil, nil, nil },
		InteractiveCommand: func(context.Context, string, ...string) ([]byte, []byte, error) {
			called = true
			return []byte(usageJSON), nil, nil
		},
		Transport: failingPreflight(),
	})
	err := p.Login(context.Background())
	if !errors.Is(err, ErrNetworkUnreachable) || !plan.IsReason(err, plan.ReasonNetwork) {
		t.Fatalf("err = %v, want ErrNetworkUnreachable/network", err)
	}
	if called {
		t.Fatal("interactive command ran despite failed preflight")
	}
}

func TestLoginSingleFlight(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	p := New(Options{
		Home:     t.TempDir(),
		LookPath: func(string) (string, error) { return "/opt/homebrew/bin/agy", nil },
		Command:  func(context.Context, string, ...string) ([]byte, []byte, error) { return nil, nil, nil },
		InteractiveCommand: func(ctx context.Context, _ string, _ ...string) ([]byte, []byte, error) {
			close(entered)
			select {
			case <-release:
				return []byte(usageJSON), nil, nil
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		},
	})
	done := make(chan error, 1)
	go func() { done <- p.Login(context.Background()) }()
	<-entered
	if err := p.Login(context.Background()); !errors.Is(err, ErrLoginInProgress) {
		t.Fatalf("second Login err = %v, want ErrLoginInProgress", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("first Login: %v", err)
	}
}

func TestLoginInteractiveSuccess(t *testing.T) {
	var gotBinary string
	var gotArgs []string
	p := New(Options{
		Home:     t.TempDir(),
		LookPath: func(string) (string, error) { return "/opt/homebrew/bin/agy", nil },
		Command:  func(context.Context, string, ...string) ([]byte, []byte, error) { return nil, nil, nil },
		InteractiveCommand: func(_ context.Context, binary string, args ...string) ([]byte, []byte, error) {
			gotBinary = binary
			gotArgs = append([]string(nil), args...)
			return []byte(usageJSON), nil, nil
		},
	})
	if !p.CanSignIn(context.Background()) {
		t.Fatal("CanSignIn = false with a binary present")
	}
	if p.AccountLabel() != "" {
		t.Fatalf("AccountLabel = %q, want empty", p.AccountLabel())
	}
	if err := p.Login(context.Background()); err != nil {
		t.Fatalf("Login: %v", err)
	}
	if gotBinary != "/opt/homebrew/bin/agy" {
		t.Errorf("binary = %q", gotBinary)
	}
	wantArgs := []string{"-p", "/usage", "--output-format", "json"}
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Errorf("args = %v, want %v", gotArgs, wantArgs)
	}
}

func TestLoginCanceled(t *testing.T) {
	p := New(Options{
		Home:     t.TempDir(),
		LookPath: func(string) (string, error) { return "/opt/homebrew/bin/agy", nil },
		Command:  func(context.Context, string, ...string) ([]byte, []byte, error) { return nil, nil, nil },
		InteractiveCommand: func(ctx context.Context, _ string, _ ...string) ([]byte, []byte, error) {
			<-ctx.Done()
			return nil, nil, ctx.Err()
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.Login(ctx); !plan.IsReason(err, plan.ReasonCanceled) {
		t.Fatalf("Login err = %v, want canceled", err)
	}
}

func TestLogoutCallsCLI(t *testing.T) {
	var gotBinary string
	var gotArgs []string
	p := New(Options{
		Home:     t.TempDir(),
		LookPath: func(string) (string, error) { return "/opt/homebrew/bin/agy", nil },
		Command: func(_ context.Context, binary string, args ...string) ([]byte, []byte, error) {
			gotBinary = binary
			gotArgs = append([]string(nil), args...)
			return nil, nil, nil
		},
	})
	if err := p.Logout(context.Background()); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if gotBinary != "/opt/homebrew/bin/agy" || !reflect.DeepEqual(gotArgs, []string{"logout"}) {
		t.Fatalf("logout command = %q %v", gotBinary, gotArgs)
	}

	missing := New(Options{
		Home:     t.TempDir(),
		Binary:   "agy-not-installed",
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
	})
	if err := missing.Logout(context.Background()); err != nil {
		t.Fatalf("Logout without binary: %v", err)
	}
}

func TestLogoutHidesSignedInUntilLogin(t *testing.T) {
	home := t.TempDir()
	agyDir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(agyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := New(Options{
		Home:     home,
		LookPath: func(string) (string, error) { return "/opt/homebrew/bin/agy", nil },
		Command: func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
			if len(args) == 1 && args[0] == "logout" {
				return nil, nil, nil
			}
			return []byte(usageJSON), nil, nil
		},
		InteractiveCommand: func(context.Context, string, ...string) ([]byte, []byte, error) {
			return []byte(usageJSON), nil, nil
		},
	})
	if !p.SignedIn(context.Background()) || !p.Detect(context.Background()) {
		t.Fatal("Detect/SignedIn = false before logout, want true")
	}
	if err := p.Logout(context.Background()); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if p.Detect(context.Background()) || p.SignedIn(context.Background()) {
		t.Fatal("Detect/SignedIn = true after logout with the data dir still present, want false")
	}
	if err := p.Login(context.Background()); err != nil {
		t.Fatalf("Login: %v", err)
	}
	if !p.Detect(context.Background()) || !p.SignedIn(context.Background()) {
		t.Fatal("Detect/SignedIn = false after login, want true")
	}
}

func TestClassifyAuthAndNetworkErrors(t *testing.T) {
	auth := []string{"unauthorized", "sign in required", "not authenticated", "browser login", "please log in"}
	for _, msg := range auth {
		if err := classifyCommandError([]byte(msg)); !plan.IsReason(err, plan.ReasonUnauthorized) {
			t.Errorf("classifyCommandError(%q) = %v, want unauthorized", msg, err)
		}
		if err := classifyStatusError(msg); !plan.IsReason(err, plan.ReasonUnauthorized) {
			t.Errorf("classifyStatusError(%q) = %v, want unauthorized", msg, err)
		}
	}
	network := []string{
		"request timeout", "timed out", "connection refused", "no such host", "unexpected eof",
		"network is down", "proxy error", "tls handshake", "dial tcp 1.2.3.4:443", "host unreachable",
	}
	for _, msg := range network {
		if err := classifyCommandError([]byte(msg)); !plan.IsReason(err, plan.ReasonNetwork) {
			t.Errorf("classifyCommandError(%q) = %v, want network", msg, err)
		}
		if err := classifyStatusError(msg); !plan.IsReason(err, plan.ReasonNetwork) {
			t.Errorf("classifyStatusError(%q) = %v, want network", msg, err)
		}
	}
}

func TestHeadlessEnv(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9")
	t.Setenv("NO_BROWSER", "")
	t.Setenv("BROWSER", "")
	t.Setenv("SSH_CONNECTION", "")
	t.Setenv("CI", "")
	t.Setenv("TERM", "")
	t.Setenv("AGY_CLI_DISABLE_AUTO_UPDATE", "")

	envValues := func(env []string) map[string]string {
		out := map[string]string{}
		for _, entry := range env {
			if k, v, ok := strings.Cut(entry, "="); ok {
				out[k] = v
			}
		}
		return out
	}
	head := envValues(headlessEnv())
	for key, want := range map[string]string{
		"NO_BROWSER": "1", "BROWSER": "false", "CI": "1", "TERM": "dumb",
		"AGY_CLI_DISABLE_AUTO_UPDATE": "true",
	} {
		if head[key] != want {
			t.Errorf("headless env %s = %q, want %q", key, head[key], want)
		}
	}
	if head["SSH_CONNECTION"] != "" {
		t.Errorf("headless env SSH_CONNECTION = %q, want unset", head["SSH_CONNECTION"])
	}
	inter := envValues(interactiveEnv())
	for _, key := range []string{"NO_BROWSER", "SSH_CONNECTION", "AGY_CLI_DISABLE_AUTO_UPDATE"} {
		if inter[key] != "" {
			t.Errorf("interactive env %s = %q, want unset", key, inter[key])
		}
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

func envMap(env []string) map[string]string {
	out := map[string]string{}
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			out[k] = v
		}
	}
	return out
}

func TestResolveBinaryT3ActiveRelease(t *testing.T) {
	home := t.TempDir()
	base := filepath.Join(home, ".t3", "tools", "antigravity-acp", "win32-x64")
	writeFile(t, filepath.Join(base, "versions", "rel-old", "agy-test.exe"), "old")
	writeFile(t, filepath.Join(base, "versions", "rel-new", "agy-test.exe"), "new")
	writeFile(t, filepath.Join(base, "active.json"), `{"releaseId":"rel-old"}`)
	p := New(Options{
		Home:     home,
		Binary:   "agy-test",
		GOOS:     "windows",
		GOARCH:   "amd64",
		Getenv:   func(string) string { return "" },
		LookPath: func(string) (string, error) { return "", errors.New("not on PATH") },
	})
	path, ok := p.resolveBinary()
	if !ok || path != filepath.Join(base, "versions", "rel-old", "agy-test.exe") {
		t.Fatalf("resolveBinary = %q, %v", path, ok)
	}
}

func TestResolveBinaryT3FallbackNewest(t *testing.T) {
	home := t.TempDir()
	base := filepath.Join(home, ".t3", "tools", "antigravity-acp", "darwin-arm64")
	writeFile(t, filepath.Join(base, "versions", "release-1", "agy-test"), "old")
	writeFile(t, filepath.Join(base, "versions", "release-2", "agy-test"), "new")
	p := New(Options{
		Home:     home,
		Binary:   "agy-test",
		GOOS:     "darwin",
		GOARCH:   "arm64",
		Getenv:   func(string) string { return "" },
		LookPath: func(string) (string, error) { return "", errors.New("not on PATH") },
	})
	path, ok := p.resolveBinary()
	if !ok || path != filepath.Join(base, "versions", "release-2", "agy-test") {
		t.Fatalf("resolveBinary = %q, %v", path, ok)
	}
}

func TestResolveBinaryLodyHighestVersion(t *testing.T) {
	home := t.TempDir()
	base := filepath.Join(home, ".lody", "agent-binaries", "antigravity")
	writeFile(t, filepath.Join(base, "1.5.29", "darwin-arm64", "agy-test"), "old")
	writeFile(t, filepath.Join(base, "1.5.32", "darwin-arm64", "agy-test"), "new")
	p := New(Options{
		Home:     home,
		Binary:   "agy-test",
		GOOS:     "darwin",
		GOARCH:   "arm64",
		Getenv:   func(string) string { return "" },
		LookPath: func(string) (string, error) { return "", errors.New("not on PATH") },
	})
	path, ok := p.resolveBinary()
	if !ok || path != filepath.Join(base, "1.5.32", "darwin-arm64", "agy-test") {
		t.Fatalf("resolveBinary = %q, %v", path, ok)
	}
}

func TestResolveBinaryPrefersLodyOverT3(t *testing.T) {
	home := t.TempDir()
	lodyBase := filepath.Join(home, ".lody", "agent-binaries", "antigravity")
	lodyPath := filepath.Join(lodyBase, "1.5.32", "win32-x64", "agy-test.exe")
	writeFile(t, lodyPath, "lody")
	t3Base := filepath.Join(home, ".t3", "tools", "antigravity-acp", "win32-x64")
	t3Path := filepath.Join(t3Base, "versions", "rel-new", "agy-test.exe")
	writeFile(t, t3Path, "t3")
	p := New(Options{
		Home:     home,
		Binary:   "agy-test",
		GOOS:     "windows",
		GOARCH:   "amd64",
		Getenv:   func(string) string { return "" },
		LookPath: func(string) (string, error) { return "", errors.New("not on PATH") },
	})
	path, ok := p.resolveBinary()
	if !ok || path != lodyPath {
		t.Fatalf("resolveBinary = %q, %v, want Lody %q", path, ok, lodyPath)
	}
	if err := os.RemoveAll(lodyBase); err != nil {
		t.Fatal(err)
	}
	path, ok = p.resolveBinary()
	if !ok || path != t3Path {
		t.Fatalf("resolveBinary fallback = %q, %v, want T3 %q", path, ok, t3Path)
	}
}

func TestEnvIsolationAndProfileHome(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9")
	t.Setenv("ANTIGRAVITY_TOKEN", "secret")
	t.Setenv("ANTIGRAVITY_HOME", "/wrong")
	t.Setenv("APPDATA", "/keep/appdata")
	profileHome := t.TempDir()

	for name, env := range map[string][]string{
		"headless":    headlessEnvFor(profileHome),
		"interactive": interactiveEnvFor(profileHome),
	} {
		values := envMap(env)
		for key := range values {
			if strings.HasPrefix(strings.ToUpper(key), "ANTIGRAVITY_") {
				t.Errorf("%s env still has %s", name, key)
			}
		}
		if values["HOME"] != profileHome {
			t.Errorf("%s HOME = %q, want %q", name, values["HOME"], profileHome)
		}
		if values["USERPROFILE"] != profileHome {
			t.Errorf("%s USERPROFILE = %q, want %q", name, values["USERPROFILE"], profileHome)
		}
		if want := filepath.Join(profileHome, ".gemini"); values["GEMINI_CLI_HOME"] != want {
			t.Errorf("%s GEMINI_CLI_HOME = %q, want %q", name, values["GEMINI_CLI_HOME"], want)
		}
		if values["APPDATA"] != "/keep/appdata" {
			t.Errorf("%s APPDATA = %q, want kept", name, values["APPDATA"])
		}
	}
	values := envMap(headlessEnvFor(""))
	if _, ok := values["ANTIGRAVITY_TOKEN"]; ok {
		t.Error("headlessEnvFor empty profile kept ANTIGRAVITY_TOKEN")
	}
}

func TestParseLoginStatus(t *testing.T) {
	tests := map[string]string{
		"Signed in as user@example.com (Google OAuth).\n": "user@example.com",
		"Signed in as other@example.com\n":                "other@example.com",
		"Signed in as dotted@example.com.":                "dotted@example.com",
		"signed in as lower@example.com":                  "lower@example.com",
		"Not signed in.\n":                                "",
		"":                                                "",
		"garbage\n":                                       "",
	}
	for raw, want := range tests {
		if got := parseLoginStatus([]byte(raw)); got != want {
			t.Errorf("parseLoginStatus(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestAccountLabelAndProbeOnFetchLogout(t *testing.T) {
	p := New(Options{Home: t.TempDir(), Label: "T3", Getenv: func(string) string { return "" }})
	p.setAccount("user@example.com")
	if got := p.AccountLabel(); got != "T3 · user@example.com" {
		t.Errorf("AccountLabel = %q", got)
	}
	noLabel := New(Options{Home: t.TempDir(), Getenv: func(string) string { return "" }})
	noLabel.setAccount("only@example.com")
	if got := noLabel.AccountLabel(); got != "only@example.com" {
		t.Errorf("AccountLabel no label = %q", got)
	}
	labelOnly := New(Options{Home: t.TempDir(), Label: "T3", Getenv: func(string) string { return "" }})
	if got := labelOnly.AccountLabel(); got != "T3" {
		t.Errorf("AccountLabel label only = %q", got)
	}
	empty := New(Options{Home: t.TempDir(), Getenv: func(string) string { return "" }})
	if got := empty.AccountLabel(); got != "" {
		t.Errorf("AccountLabel empty = %q", got)
	}

	now := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	var calls [][]string
	probed := New(Options{
		Home:         t.TempDir(),
		Label:        "T3",
		Now:          func() time.Time { return now },
		ProbeAccount: true,
		Getenv:       func(string) string { return "" },
		LookPath:     func(string) (string, error) { return "/opt/homebrew/bin/agy", nil },
		Command: func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
			calls = append(calls, append([]string(nil), args...))
			if len(args) >= 2 && args[0] == "login" && args[1] == "--status" {
				return []byte("Signed in as user@example.com (Google OAuth).\n"), nil, nil
			}
			if len(args) == 1 && args[0] == "logout" {
				return nil, nil, nil
			}
			return []byte(usageJSON), nil, nil
		},
	})
	snap, err := probed.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if snap.Account != "T3 · user@example.com" {
		t.Errorf("snap.Account = %q", snap.Account)
	}
	if probed.AccountLabel() != "T3 · user@example.com" {
		t.Errorf("AccountLabel = %q", probed.AccountLabel())
	}
	if err := probed.Logout(context.Background()); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if got := probed.AccountLabel(); got != "T3" {
		t.Errorf("AccountLabel after logout = %q, want label only", got)
	}
	foundProbe := false
	for _, c := range calls {
		if len(c) >= 2 && c[0] == "login" && c[1] == "--status" {
			foundProbe = true
		}
	}
	if !foundProbe {
		t.Errorf("login --status was not called: %v", calls)
	}
}

func TestDiscoverIgnoresT3UsageHome(t *testing.T) {
	home := t.TempDir()
	usageHome := filepath.Join(home, ".t3", "userdata", "providers", "antigravity", "default", "usage-home")
	agyDir := filepath.Join(usageHome, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(agyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Multiple T3 instances must not be auto-registered either.
	otherAgy := filepath.Join(home, ".t3", "dev", "providers", "antigravity", "other", "usage-home", ".gemini", "antigravity-cli")
	if err := os.MkdirAll(otherAgy, 0o755); err != nil {
		t.Fatal(err)
	}

	list := Discover(Options{
		Home:     home,
		Getenv:   func(string) string { return "" },
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
	})
	if len(list) != 1 {
		t.Fatalf("Discover = %d providers, want 1", len(list))
	}
	if list[0].ID() != ProviderID || list[0].DisplayName() != "Antigravity" {
		t.Errorf("default = %q / %q", list[0].ID(), list[0].DisplayName())
	}

	// Explicit env opt-in still exposes an isolated T3 usage-home, deduped.
	raw := strings.Join([]string{usageHome, agyDir, usageHome}, string(os.PathListSeparator))
	explicit := Discover(Options{
		Home: home,
		Getenv: func(key string) string {
			if key == "MYTOKEN_ANTIGRAVITY_HOMES" {
				return raw
			}
			return ""
		},
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
	})
	if len(explicit) != 2 {
		t.Fatalf("Discover explicit = %d providers, want 2", len(explicit))
	}
	got := explicit[1]
	wantID := "antigravity-" + shortHash(absOrClean(agyDir), 8)
	if got.ID() != wantID {
		t.Errorf("explicit id = %q, want %q", got.ID(), wantID)
	}
	if got.profileHome != usageHome || got.agyDir != agyDir {
		t.Errorf("explicit provider = profile %q agy %q", got.profileHome, got.agyDir)
	}
}

func TestDiscoverEnvHomesAndDedupe(t *testing.T) {
	home := t.TempDir()
	defaultAgy := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(defaultAgy, 0o755); err != nil {
		t.Fatal(err)
	}
	custom := filepath.Join(home, "customprofile")
	customAgy := filepath.Join(custom, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(customAgy, 0o755); err != nil {
		t.Fatal(err)
	}
	homes := strings.Join([]string{custom, defaultAgy}, string(os.PathListSeparator))
	list := Discover(Options{
		Home: home,
		Getenv: func(key string) string {
			if key == "MYTOKEN_ANTIGRAVITY_HOMES" {
				return homes
			}
			return ""
		},
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
	})
	if len(list) != 2 {
		t.Fatalf("Discover = %d providers, want 2 (default + custom)", len(list))
	}
	customP := list[1]
	wantID := "antigravity-" + shortHash(absOrClean(customAgy), 8)
	if customP.ID() != wantID {
		t.Errorf("custom id = %q, want %q", customP.ID(), wantID)
	}
	if len(customP.ID()) > 20 {
		t.Errorf("custom id length = %d, want <= 20", len(customP.ID()))
	}
	if customP.label != "customprofile" || customP.profileHome != custom || customP.agyDir != customAgy {
		t.Errorf("custom provider = label %q profile %q agy %q", customP.label, customP.profileHome, customP.agyDir)
	}
}

func TestDiscoverEnvHomeAntigravityCLIPath(t *testing.T) {
	home := t.TempDir()
	custom := filepath.Join(home, "directprofile")
	agyDir := filepath.Join(custom, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(agyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	list := Discover(Options{
		Home: home,
		Getenv: func(key string) string {
			if key == "MYTOKEN_ANTIGRAVITY_HOMES" {
				return agyDir
			}
			return ""
		},
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
	})
	if len(list) != 2 {
		t.Fatalf("Discover = %d providers, want 2", len(list))
	}
	if list[1].profileHome != custom || list[1].agyDir != agyDir || list[1].label != "directprofile" {
		t.Errorf("direct provider = profile %q agy %q label %q", list[1].profileHome, list[1].agyDir, list[1].label)
	}
}
