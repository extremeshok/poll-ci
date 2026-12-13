package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestConfigFileBoundaries(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, ".poll-ci.yml")
	if err := os.WriteFile(file, []byte("checks: [{name: test, run: x}]"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadRepoConfig(file); err != nil {
		t.Fatal(err)
	}
	link := file + ".link"
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	if _, err := loadRepoConfig(link); err == nil {
		t.Fatal("followed repository symlink")
	}
	if _, err := readConfigFile(link, false); err != nil {
		t.Fatal("failed to read operator-mounted config:", err)
	}
	if err := os.Truncate(file, 1<<20+1); err != nil {
		t.Fatal(err)
	}
	if _, err := readConfigFile(file, true); err == nil {
		t.Fatal("accepted oversized configuration")
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readConfigFile(fifo, false); err == nil {
		t.Fatal("accepted FIFO")
	}
}

func TestConfigRejectsAmbiguousGates(t *testing.T) {
	const base = "checks: [{name: lint, run: 'true'}]\n"
	for _, data := range []string{
		base + "scna: {}",
		base + "scan: {severty: HIGH}",
		base + "cache: {paths: [/go], prime: build, primes: typo}",
		base + "---\nscan: {}",
		base + "image: --flag",
		base + "promote: {branch: ../release}",
		base + "scan: {cache-volume: ./cache}",
		base + "scan: {cache-volume: 'cache:ro'}",
		base + "scan: {timeout: 9223372037}",
		"checks: [{name: lint, run: x}, {name: LINT, run: y}]",
		"checks: [{name: Trivy, run: x}]\nscan: {}",
		"checks: [{name: promote, run: x}]",
		"checks: [{name: Promote, run: x}]\npromote: {branch: release}",
		"checks: [{name: '  ', run: x}]",
		"checks: [{name: \"a\\nb\", run: x}]",
		"checks: [{name: ok, run: '  '}]",
		"checks: [{name: ok, run: x, timeout: -1}]",
		"checks: [{name: ok, run: x, timout: 500}]",
		"checks: [{name: ok, run: x, memory: banana}]",
		"checks: [{name: ok, run: x, cpus: NaN}]",
		"checks: [{name: ok, run: x, cpus: Infinity}]",
	} {
		if _, err := parseRepoConfig([]byte(data)); err == nil {
			t.Errorf("accepted invalid configuration %q", data)
		}
	}
	for _, p := range []string{"//", "/./", "/repo", "//repo/sub", "/./repo/.git", "/dev/zero", "/proc", "/sys/fs"} {
		if safeCachePath(p) {
			t.Errorf("accepted unsafe cache path %q", p)
		}
	}
	if _, err := parseRepoConfig([]byte("checks: [{name: Unit tests, run: x, cpus: 0.5, memory: 512MiB}]\nimage: registry:5000/project/go:1.26\npromote: {branch: release/v2}")); err != nil {
		t.Fatalf("valid configuration: %v", err)
	}
}

func TestConfigRefValidation(t *testing.T) {
	for _, repo := range []string{"../repo", "owner/.", "owner/name?query", "owner/name#fragment", "owner/name\nspoof"} {
		if _, err := parseRef(repo, "main"); err == nil {
			t.Errorf("accepted repo %q", repo)
		}
	}
	for _, branch := range []string{"-x", "x..y", "a/.b", "f.lock", "foo//bar", "x:y", "x?y", "*", "x ", "z/", "x@{y", "x\ny"} {
		if _, err := parseRef("a/b", branch); err == nil {
			t.Errorf("accepted branch %q", branch)
		}
	}
	for _, n := range []int{0, 7, 39, 40, 41, 63, 64, 65} {
		if validSHA(strings.Repeat("a", n)) != (n == 40 || n == 64) || validSHA(strings.Repeat("z", n)) {
			t.Errorf("SHA validation failed for length %d", n)
		}
	}

	file := filepath.Join(t.TempDir(), "repos.yml")
	for _, data := range []string{
		"repos: [{repo: O/N}, {repo: o/n, branch: main}]",
		"repos: [{repo: O/N, brnch: release}]",
	} {
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadReposFile(file); err == nil {
			t.Errorf("accepted invalid repos %q", data)
		}
	}
}

func TestRunnerConfigSecretsAndPaths(t *testing.T) {
	dir := t.TempDir()
	work := filepath.Join(dir, "work")
	tokenFile := filepath.Join(dir, "secret")
	if err := os.WriteFile(tokenFile, []byte("test-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_TOKEN_FILE", tokenFile)
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("REPOS_FILE", "")
	t.Setenv("REPO", "org/.github")
	t.Setenv("WORK_DIR", work)
	t.Setenv("STATE_FILE", "")
	t.Setenv("GITHUB_API", "https://enterprise.example.com:8443/api/v3/")
	t.Setenv("GIT_HOST", "enterprise.example.com:8443")
	if defaultStatePath() != filepath.Join(work, "state.json") {
		t.Fatal("unexpected state file path")
	}
	if _, err := os.Stat(work); !os.IsNotExist(err) {
		t.Fatal("status-only lookup created a work directory")
	}
	c, err := LoadRunnerConfig()
	if err != nil {
		t.Fatal(err)
	}
	if c.StateFile != defaultStatePath() || c.Token != "test-token" || c.APIBase != "https://enterprise.example.com:8443/api/v3" {
		t.Fatal("state path, token, or GHES base mismatch")
	}
	t.Setenv("STATE_FILE", "alternative-state.json")
	if defaultStatePath() != "alternative-state.json" {
		t.Fatal("STATE_FILE override ignored")
	}
	for k, v := range map[string]string{
		"GITHUB_TOKEN": "second-secret", "GITHUB_TOKEN_FILE": filepath.Join(dir, "missing"),
		"GITHUB_API": "http://example.com", "GIT_HOST": "user@example.com",
		"DEFAULT_IMAGE": "--flag", "CHECK_MEMORY": "oops", "CHECK_CPUS": "NaN", "CHECK_PIDS": "2.5",
	} {
		t.Run(k, func(t *testing.T) {
			t.Setenv(k, v)
			if _, err := LoadRunnerConfig(); err == nil || strings.Contains(err.Error(), "test-token") || strings.Contains(err.Error(), "second-secret") {
				t.Fatalf("expected sanitized error for invalid %s", k)
			}
		})
	}
}

func TestNumericFallbacks(t *testing.T) {
	const key = "POLLCI_TEST_NUMBER"
	for _, value := range []string{"NaN", "Inf", "Infinity"} {
		t.Setenv(key, value)
		if floatEnv(key, 2) != 2 {
			t.Errorf("accepted non-finite budget %q", value)
		}
	}
	t.Setenv(key, "9223372037")
	if secondsOr(key, 60) != time.Minute || hoursOr(key, 24) != 24*time.Hour {
		t.Error("duration overflow did not fall back to defaults")
	}
}
