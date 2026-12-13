package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testRunner(t *testing.T, handler http.HandlerFunc) (*Runner, Ref) {
	t.Helper()
	dir := t.TempDir()
	ref := Ref{Owner: "acme", Name: "tools", Branch: "main"}
	cfg := &RunnerConfig{
		StateFile: filepath.Join(dir, "state.json"), WorkDir: dir, Refs: []Ref{ref},
		DefaultTimeout: 20 * time.Second, PollInterval: time.Minute,
		CheckConcurrency: 2, CheckCPUBudget: 2, DockerBin: "docker",
		Token: "example-token",
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return NewRunner(cfg, NewGitHub(cfg.Token, srv.URL), reopenStore(t, cfg.StateFile)), ref
}

func reopenStore(t *testing.T, path string) *Store {
	t.Helper()
	s, err := LoadStore(path)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func runnerFile(t *testing.T, path, contents string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunnerInterruptedStatusOwnership(t *testing.T) {
	var gets, posts atomic.Int32
	r, ref := testRunner(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Method == "GET" {
			if gets.Add(1) == 1 {
				w.WriteHeader(503)
				return
			}
			fmt.Fprint(w, `[{"context":"ci","state":"success"},{"context":"ci/test","state":"pending"},{"context":"ci/other","state":"pending"},{"context":"deploy","state":"pending"}]`)
			return
		}
		var st Status
		if err := json.NewDecoder(req.Body).Decode(&st); err != nil || st.Context != "ci/test" || st.State != StateError {
			t.Errorf("unexpected recovery POST %+v (%v)", st, err)
		}
		posts.Add(1)
		w.WriteHeader(201)
	})
	if err := r.store.SetInFlight(ref.String()+":aaa", "aaa", "ci", "ci/test"); err != nil {
		t.Fatal(err)
	}
	r.reconcileInFlight(t.Context())
	r.store = reopenStore(t, r.cfg.StateFile)
	if len(r.store.InFlightSnapshot()) != 1 {
		t.Fatal("failed GET lost marker")
	}
	r.reconcileInFlight(t.Context())
	if posts.Load() != 1 || len(r.store.InFlightSnapshot()) != 0 {
		t.Fatal("expected one repaired context")
	}
}

func TestRunnerDurableReporting(t *testing.T) {
	var hits atomic.Int32
	r, ref := testRunner(t, func(w http.ResponseWriter, req *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("Retry-After", "900")
			w.WriteHeader(429)
			return
		}
		var st delivery
		if err := json.NewDecoder(req.Body).Decode(&st); err != nil || st.Context != "ci/go" || st.State != StateFailure || st.Description != "failed ***" {
			t.Errorf("unexpected replay %+v (%v)", st, err)
		}
		w.WriteHeader(201)
	})
	ctx := t.Context()
	r.setStatus(ctx, ref, "abc", StateFailure, "ci/go", "failed "+r.cfg.Token)
	r.store = reopenStore(t, r.cfg.StateFile)
	if r.store.pendingCount() != 1 || len(r.store.dueDeliveries(time.Now().Add(5*time.Minute).Unix())) != 0 {
		t.Fatal("expected durable retry respecting cooldown")
	}
	// Simulate a later process after the cooldown.
	r.gh = NewGitHub(r.cfg.Token, r.gh.apiBase)
	for k, d := range r.store.Outbox {
		d.RetryAt = 0
		r.store.Outbox[k] = d
	}
	r.retryDeliveries(ctx)
	if hits.Load() != 2 || reopenStore(t, r.cfg.StateFile).pendingCount() != 0 {
		t.Fatal("not acknowledged")
	}
}

func TestRunnerFailedSaveDoesNotSuppressWork(t *testing.T) {
	r, ref := testRunner(t, nil)
	r.store.path = filepath.Join(r.cfg.WorkDir, "missing", "state.json")
	if r.store.Mark(ref, "a") == nil || r.store.Has(ref, "a") {
		t.Error("PR retained after failed save")
	}
	if r.store.MarkBranch(ref, "b") == nil || r.store.Has(ref, "b") || r.store.LastTested(ref) != "" {
		t.Error("branch retained after failed save")
	}
}

func TestRunnerPollCheckoutRaceAndPromotion(t *testing.T) {
	var promoted atomic.Int32
	r, ref := testRunner(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Method == "PATCH" {
			promoted.Add(1)
			w.WriteHeader(200)
			return
		}
		w.WriteHeader(201)
	})
	dir := r.cfg.WorkDir
	sampled, tested := strings.Repeat("a", 40), strings.Repeat("b", 40)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SAMPLED", sampled)
	t.Setenv("TESTED", tested)
	runnerFile(t, filepath.Join(dir, "git"), `#!/bin/sh
case "$1" in
ls-remote) echo "$SAMPLED $3";;
clone) for dst; do :; done
  printf 'image: alpine\nchecks: [{name: go, run: ok}]\npromote: {branch: release}\n' > "$dst/.poll-ci.yml";;
rev-parse) echo "$TESTED";;
*) exit 1;;
esac
`)
	r.cfg.DockerBin = runnerFile(t, filepath.Join(dir, "docker"), `#!/bin/sh
case "$1" in
image|start|rm) ;;
create) echo cid;;
cp) cat >/dev/null;;
inspect) echo 'exited 0';;
*) exit 1;;
esac
`)
	if err := r.store.Mark(ref, tested); err != nil {
		t.Fatal(err)
	}
	r.store = reopenStore(t, r.cfg.StateFile)
	if r.store.HasBranch(ref, tested) {
		t.Fatal("a PR result must not suppress branch promotion")
	}
	r.PollOnce(t.Context())
	if r.store.Has(ref, sampled) || !r.store.HasBranch(ref, tested) || promoted.Load() != 1 {
		t.Fatalf("wrong state after clone race: seen=%v promoted=%d", r.store.Seen, promoted.Load())
	}
	r.PollOnce(t.Context()) // clone moved to an already tested SHA
	if r.store.Has(ref, sampled) || promoted.Load() != 1 {
		t.Fatal("incorrectly marked sampled commit or promoted twice")
	}
	r.cfg.ShortCircuit = true
	runnerFile(t, filepath.Join(dir, ".poll-ci.yml"), "image: alpine\nchecks: [{name: c, run: ok}]\npromote: {branch: release}\n")
	moved, err := r.maybePromote(t.Context(), ref, tested, dir)
	if err != nil || !moved || promoted.Load() != 1 {
		t.Fatalf("promoted after force-push: moved=%v err=%v", moved, err)
	}
}

func TestRunnerPromotionRetryEligibility(t *testing.T) {
	var calls atomic.Int32
	r, ref := testRunner(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Method == "PATCH" {
			calls.Add(1)
			w.Header().Set("Retry-After", "900")
			w.WriteHeader(429)
			return
		}
		w.WriteHeader(201)
	})
	runnerFile(t, filepath.Join(r.cfg.WorkDir, ".poll-ci.yml"), "checks: [{name: c, run: ok}]\npromote: {branch: release}\n")
	moved, err := r.maybePromote(t.Context(), ref, "abc", r.cfg.WorkDir)
	if err == nil || moved || calls.Load() != 1 {
		t.Fatalf("promotion retry: moved=%v err=%v attempts=%d", moved, err, calls.Load())
	}
}

func TestRunnerOrphanScopeAndExitState(t *testing.T) {
	r, _ := testRunner(t, nil)
	r.cfg.DockerBin = runnerFile(t, filepath.Join(r.cfg.WorkDir, "docker"), `#!/bin/sh
case "$1" in
ps) exit 0;;
inspect) echo 'dead 0';;
esac
`)
	for _, name := range []string{"co-other", "co-" + r.instance + "-test"} {
		if err := os.Mkdir(filepath.Join(r.cfg.WorkDir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	r.sweepOrphans(t.Context())
	if _, err := os.Stat(filepath.Join(r.cfg.WorkDir, "co-other")); err != nil {
		t.Fatal("removed unrelated checkout")
	}
	if _, err := os.Stat(filepath.Join(r.cfg.WorkDir, "co-"+r.instance+"-test")); !os.IsNotExist(err) {
		t.Error("stale checkout remains")
	}
	if _, err := r.dockerOutcome(t.Context(), "cid", nil); err == nil {
		t.Error("dead container with zero exit cannot pass")
	}
}

func TestRunnerGitSubprocessCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := command(ctx, "sh", "-c", "sleep 10 & wait").Run()
	if err == nil || time.Since(start) > 3*time.Second {
		t.Errorf("child cancellation: %v after %v", err, time.Since(start))
	}
}

func TestRunnerLegacyResults(t *testing.T) {
	ref := Ref{Owner: "acme", Name: "tools", Branch: "main"}
	now := time.Now().Unix()
	path := runnerFile(t, filepath.Join(t.TempDir(), "state.json"), fmt.Sprintf(
		`{"seen":{"acme/tools@branch":%d,"acme/tools@pr":%d},"last":{"acme/tools@main":"branch"}}`, now, now))
	s := reopenStore(t, path)
	if !s.HasBranch(ref, "branch") || s.HasBranch(ref, "pr") || !s.Has(ref, "pr") {
		t.Fatalf("bad legacy migration: %+v", s)
	}
	if err := s.MarkBranch(ref, "current"); err != nil {
		t.Fatal(err)
	}
	s = reopenStore(t, path)
	if s.Schema != 1 || !s.HasBranch(ref, "branch") || !s.HasBranch(ref, "current") {
		t.Fatalf("repeated migration lost branch results: %+v", s)
	}
	runnerFile(t, path, `{"seen":{"acme/tools@legacy":true}}`)
	s = reopenStore(t, path)
	if !s.Has(ref, "legacy") || s.HasBranch(ref, "legacy") {
		t.Fatal("legacy history without last must only suppress PRs")
	}
}

func TestRunnerFutureSchemaRefused(t *testing.T) {
	path := runnerFile(t, filepath.Join(t.TempDir(), "state.json"), `{"schema":2}`)
	if _, err := LoadStore(path); err == nil {
		t.Fatal("future state must not be overwritten")
	}
}

func TestCheckEnvironmentIsExplicit(t *testing.T) {
	r, _ := testRunner(t, nil)
	r.cfg.CheckTools = "watcher-public-pins"
	t.Setenv("GITHUB_TOKEN", "never-in-check")
	args := filepath.Join(r.cfg.WorkDir, "args")
	t.Setenv("CHECK_ARGS", args)
	r.cfg.DockerBin = runnerFile(t, filepath.Join(r.cfg.WorkDir, "docker"), `#!/bin/sh
case "$1" in
create) printf '%s\n' "$@" > "$CHECK_ARGS"; echo cid;;
cp) cat >/dev/null;;
inspect) echo 'exited 0';;
start|rm) ;;
*) exit 1;;
esac
`)
	for _, tc := range []struct{ env, want string }{
		{"{}", "watcher-public-pins"},
		{"{POLL_CI_TOOLS: ''}", ""},
		{"{POLL_CI_TOOLS: 'custom pins', GITHUB_TOKEN: '', X: '--privileged $(ignored)'}", "custom pins"},
	} {
		rc, err := parseRepoConfig([]byte("checks: [{name: test, run: 'true', env: " + tc.env + "}]"))
		if err != nil {
			t.Fatal(err)
		}
		ok, desc := r.runCheck(t.Context(), "test-image", t.TempDir(), rc.Checks[0], nil, false)
		if !ok {
			t.Fatal(desc)
		}
		data, err := os.ReadFile(args)
		if err != nil {
			t.Fatal(err)
		}
		got := string(data)
		if strings.Contains(got, "never-in-check") || strings.Count(got, "POLL_CI_TOOLS=") != 1 ||
			!strings.Contains(got, "--env\nPOLL_CI_TOOLS="+tc.want+"\n") {
			t.Fatalf("unexpected check environment %q", got)
		}
		if tc.want == "custom pins" && (!strings.Contains(got, "--env\nGITHUB_TOKEN=\n") ||
			!strings.Contains(got, "--env\nX=--privileged $(ignored)\n")) {
			t.Fatalf("values were not preserved as single arguments: %q", got)
		}
	}
	for _, env := range []string{"{--bad: x}", "{'X=Y': z}", "{X: \"x\\0value\"}", "[GITHUB_TOKEN]"} {
		if _, err := parseRepoConfig([]byte("checks: [{name: t, run: ok, env: " + env + "}]")); err == nil {
			t.Errorf("accepted invalid env %s", env)
		}
	}
}

// Run against a local image with no GitHub credentials or live repositories.
func TestDockerPollCIImage(t *testing.T) {
	image := os.Getenv("POLL_CI_TEST_IMAGE")
	if image == "" {
		t.Skip("set POLL_CI_TEST_IMAGE to a local copy of the poll-ci image")
	}
	r, ref := testRunner(t, func(w http.ResponseWriter, req *http.Request) { w.WriteHeader(201) })
	r.instance = newID()
	r.cfg.DefaultImage = image
	r.cfg.CheckTools = "invalid unless overridden"
	r.cfg.DefaultTimeout = time.Minute
	t.Setenv("GITHUB_TOKEN", "not-for-checks")
	dir := t.TempDir()
	runnerFile(t, filepath.Join(dir, ".poll-ci.yml"), `checks:
  - name: self
    env: {POLL_CI_TOOLS: '', GREETING: 'hello world'}
    run: |
      test -z "${GITHUB_TOKEN:-}"
      test ! -S /var/run/docker.sock
      test "$GREETING" = "hello world"
      test "$PWD" = /repo
      test -w .
      poll-ci --validate .poll-ci.yml
      node --version
      go version
      ! command -v dnscontrol
`)
	if ok, done := r.runCommit(t.Context(), ref, "abc", dir, true, ""); !ok || !done {
		t.Fatal("check in the poll-ci image failed")
	}
}
