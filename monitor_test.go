package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWatcherOwnsOnePersistentIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	first, id, err := lockState(path)
	if err != nil {
		t.Fatal(err)
	}
	if active, err := watcherActive(path); err != nil || !active {
		t.Fatalf("active=%v, err=%v", active, err)
	}
	if f, _, err := lockState(path); err == nil {
		f.Close()
		t.Fatal("second watcher acquired the same state file")
	}
	first.Close()
	if active, err := watcherActive(path); err != nil || active {
		t.Fatalf("active=%v, err=%v", active, err)
	}
	second, id2, err := lockState(path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if id2 != id {
		t.Fatal("lost identity on restart")
	}
	other, id3, err := lockState(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if id3 == id {
		t.Fatal("shared identity across independent volumes")
	}
}

func TestAtomicJSONFailurePreservesState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state")
	if err := writeJSONFile(path, 42); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(path, make(chan int)); err == nil {
		t.Fatal("accepted invalid JSON")
	}
	data, err := os.ReadFile(path)
	if err != nil || strings.TrimSpace(string(data)) != "42" {
		t.Fatalf("previous data lost: %q, %v", data, err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm()&0077 != 0 {
		t.Fatalf("non-private state: %v, %v", fi, err)
	}
	if files, _ := os.ReadDir(filepath.Dir(path)); len(files) != 1 {
		t.Fatal("temporary file left behind")
	}
}

func TestWatcherActivityAndHealth(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	t.Setenv("STATE_FILE", path)
	t.Setenv("GITHUB_TOKEN", "")
	ref := Ref{"me", "my-repo", "main"}
	cfg := &RunnerConfig{StateFile: path, Refs: []Ref{ref}, Token: "private-token", PollInterval: time.Minute, CheckConcurrency: 2}
	lock, _, err := lockState(path)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	store, err := LoadStore(path)
	if err != nil {
		t.Fatal(err)
	}
	store.Outbox["undelivered"] = delivery{Description: "private-message"}
	r := NewRunner(cfg, nil, store)
	r.monitor, err = startMonitor(cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	m := r.monitor
	defer func() {
		if m != nil {
			m.close()
		}
	}()
	m.phase("polling")
	sha := strings.Repeat("a", 40)
	r.recordPoll(ref, sha, nil)
	r.recordRun(ref, sha, 0)
	var wg sync.WaitGroup
	for _, name := range []string{"ci/test", "ci/list-</script><script>bad()"} {
		wg.Go(func() {
			r.recordStatus(ref, sha, StatePending, name)
			r.recordStarted(ref, sha, name)
			r.recordStatus(ref, sha, StateSuccess, name)
		})
	}
	wg.Wait()
	r.recordStatus(ref, sha, StateSuccess, "ci")
	r.recordStatus(ref, sha, StatePending, "ci/promote")
	r.recordStatus(ref, sha, StateError, "ci/promote")
	r.recordRun(ref, "abcdef", 17)
	r.recordStatus(ref, "abcdef", StatePending, "ci/test")
	r.recordProblem(ref, "reporting")
	if err := m.flush(false); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	for _, mode := range []string{"--status", "--status-json", "--dashboard", "--health"} {
		out.Reset()
		if err := run([]string{mode}, &out); err != nil {
			t.Fatal(err)
		}
		if out.Len() == 0 || strings.Contains(out.String(), "private-") {
			t.Fatalf("unexpected %s output", mode)
		}
		switch mode {
		case "--dashboard":
			if strings.Contains(out.String(), "</script><script>bad") || !strings.Contains(out.String(), "ci/list-") {
				t.Fatal("unsafe or missing check name")
			}
		case "--status":
			if !strings.Contains(out.String(), "#17") || !strings.Contains(out.String(), "awaiting delivery") {
				t.Fatal(out.String())
			}
		case "--status-json":
			var s snapshot
			if err := json.Unmarshal(out.Bytes(), &s); err != nil {
				t.Fatal(err)
			}
			if len(s.Runs) != 2 || s.Runs[1].State != StateError || len(s.Runs[1].Checks) != 3 || s.Refs[0].SHA != sha || s.Undelivered != 1 || s.Refs[0].Problem != "reporting" {
				t.Fatalf("bad activity: %+v", s)
			}
		}
	}
	m.close()
	m = nil
	if err := run([]string{"--health"}, &out); err == nil {
		t.Fatal("healthy after shutdown")
	}
	s, err := readSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.Runs[0].State != "interrupted" || s.Runs[0].Checks[0].State != "interrupted" {
		t.Fatal("lost interrupted state")
	}
	s.Phase = "polling"
	s.Updated = time.Now().Add(-time.Minute).UnixMilli()
	if err := writeJSONFile(path+".status", s); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"--health"}, &out); err == nil {
		t.Fatal("stale heartbeat accepted")
	}
	lock.Close()
	s.Updated = time.Now().UnixMilli()
	if err := writeJSONFile(path+".status", s); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"--health"}, &out); err == nil {
		t.Fatal("recent heartbeat with no owner accepted")
	}
	cfg.Refs = []Ref{{"me", "new", "main"}}
	m, err = startMonitor(cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.view.Runs) != 0 {
		t.Fatal("retained history for removed repo")
	}
}

func TestHistoryRetainsActiveCheck(t *testing.T) {
	r := &Runner{monitor: &monitor{}}
	ref := Ref{"me", "my-repo", "main"}
	r.recordRun(ref, "still-active", 0)
	for i := range historyLimit + 10 {
		sha := fmt.Sprint(i)
		r.recordRun(ref, sha, i+1)
		r.recordStatus(ref, sha, StateSuccess, "ci")
	}
	s := r.monitor.view
	if len(s.Runs) != historyLimit+1 || s.Runs[historyLimit].SHA != "still-active" {
		t.Fatal("history evicted an active run or grew unbounded")
	}
	var out bytes.Buffer
	if err := renderStatus(&out, s); err != nil || !strings.Contains(out.String(), "still-a") {
		t.Fatalf("active run missing: %v", err)
	}
}

func TestSafeLocalModes(t *testing.T) {
	var b bytes.Buffer
	for _, args := range [][]string{{"--once", "main"}, {"--once="}, {"--status", "--version"}, {"invalid"}, {"--validate", "missing"}} {
		if err := run(args, &b); err == nil {
			t.Fatalf("accepted %q", args)
		}
	}
	if err := run([]string{"--version"}, &b); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{".poll-ci.yml", "examples/go/.poll-ci.yml", "examples/node/.poll-ci.yml", "examples/python/.poll-ci.yml"} {
		if err := run([]string{"--validate", file}, &b); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
	}
	t.Setenv("GITHUB_TOKEN", "do-not-copy-this")
	t.Setenv("GITHUB_TOKEN_FILE", "")
	t.Setenv("REPOS_FILE", "repos.example.yml")
	t.Setenv("WORK_DIR", t.TempDir())
	if err := run([]string{"--check-config"}, &b); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), "do-not-copy-this") {
		t.Fatal("preflight printed credential")
	}
	if _, err := os.Stat(defaultStatePath() + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("preflight started a watcher")
	}
}
