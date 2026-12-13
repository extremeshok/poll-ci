package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCacheInvalidation(t *testing.T) {
	r, _ := testRunner(t, nil)
	r.cfg.CacheEnabled = true
	dir := r.cfg.WorkDir
	rc := &RepoConfig{Cache: &Cache{Explicit: true, Prime: "download", Paths: []string{"/mod"}}}
	runnerFile(t, filepath.Join(dir, "go.sum"), "old")
	plan := r.resolveCache(rc, dir)
	h := plan.inputHash(dir, "go:1")
	if h == plan.inputHash(dir, "go:2") {
		t.Error("image change ignored")
	}
	plan.prime = "build"
	if h == plan.inputHash(dir, "go:1") {
		t.Error("recipe change ignored")
	}
	runnerFile(t, filepath.Join(dir, "go.sum"), "updated")
	if h == r.resolveCache(rc, dir).inputHash(dir, "go:1") {
		t.Error("explicit cache ignored go.sum change")
	}
}

func TestCacheHarvestRollback(t *testing.T) {
	r, _ := testRunner(t, nil)
	root := filepath.Join(r.cfg.WorkDir, "golden")
	if err := os.MkdirAll(cachePathDir(root, "/first"), 0700); err != nil {
		t.Fatal(err)
	}
	old := runnerFile(t, filepath.Join(cachePathDir(root, "/first"), "old"), "old")
	r.cfg.DockerBin = runnerFile(t, filepath.Join(r.cfg.WorkDir, "docker"), `#!/bin/sh
case "$2" in
cid:/first/.) echo new > "$3/new";;
*) exit 1;;
esac
`)
	err := r.harvestCache(t.Context(), "cid", root, []string{"/first", "/missing"}, "hash")
	if err == nil {
		t.Fatal("expected failed harvest")
	}
	if _, err := os.Stat(old); err != nil {
		t.Error("failed harvest replaced last known cache")
	}
	if r.readCacheMeta(root) != nil {
		t.Error("marked stale result ready")
	}
}

// Run explicitly with POLL_CI_TEST_DOCKER=1 when a Docker daemon is available.
func TestDockerCacheRoundTrip(t *testing.T) {
	if os.Getenv("POLL_CI_TEST_DOCKER") != "1" {
		t.Skip("requires Docker")
	}
	r, ref := testRunner(t, func(w http.ResponseWriter, req *http.Request) { w.WriteHeader(201) })
	r.instance = newID()
	t.Cleanup(func() {
		if t.Failed() {
			r.sweepOrphans(context.Background())
		}
	})
	r.cfg.CacheEnabled = true
	r.cfg.DefaultTimeout = 3 * time.Minute
	dir := t.TempDir()
	runnerFile(t, filepath.Join(dir, ".poll-ci.yml"), `image: alpine:3.24
cache:
  paths: [/cache/test]
  prime: mkdir -p /cache/test && echo ready > /cache/test/data
checks:
  - {name: first, run: 'test "$(cat /cache/test/data)" = ready && echo changed > /cache/test/data'}
  - {name: second, run: 'test "$(cat /cache/test/data)" = ready && test -f /repo/.poll-ci.yml'}
`)
	for _, prime := range []bool{true, false} {
		if ok, done := r.runCommit(t.Context(), ref, "abc", dir, prime, ""); !ok || !done {
			t.Fatalf("cache round trip failed: prime=%t", prime)
		}
	}
	out, _, err := r.dockerRun(t.Context(), "ps", "-aq", "--filter", "label=poll-ci.instance="+r.instance)
	if err != nil || out != "" {
		t.Errorf("cleanup: %q %v", out, err)
	}
}
