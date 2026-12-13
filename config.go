package main

// config.go — all configuration: the runner's environment config, the optional
// multi-repo list (repos.yml), and the per-repo .poll-ci.yml that lives in each
// watched repository. Deliberately flat: no stages, no matrices, no plugins.

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"
)

// Ref is a single watched target: a repository and a branch.
type Ref struct {
	Owner  string
	Name   string
	Branch string
}

// Repo returns "owner/name".
func (r Ref) Repo() string { return r.Owner + "/" + r.Name }

// String returns "owner/name@branch" for logging.
func (r Ref) String() string { return r.Repo() + "@" + r.Branch }

// RunnerConfig is the engine configuration, read entirely from the environment.
type RunnerConfig struct {
	Token          string        // GITHUB_TOKEN or GITHUB_TOKEN_FILE (required)
	APIBase        string        // GITHUB_API (default https://api.github.com)
	GitHost        string        // GIT_HOST  (default github.com)
	Refs           []Ref         // from REPO+BRANCH or REPOS_FILE
	PollInterval   time.Duration // POLL_INTERVAL seconds (default 60)
	WorkDir        string        // WORK_DIR (scratch clones + state)
	StateFile      string        // STATE_FILE (default WORK_DIR/state.json)
	CheckTools     string        // POLL_CI_TOOLS public tool pins for check containers only
	DefaultImage   string        // DEFAULT_IMAGE for repos that omit image:
	DefaultTimeout time.Duration // DEFAULT_TIMEOUT seconds per check (default 1800)
	DockerBin      string        // DOCKER_BIN (default "docker")
	PollPRs        bool          // POLL_PRS — also test same-repo open PR heads
	ShortCircuit   bool          // SHORT_CIRCUIT — abort a stale run when a newer tip appears (default true)
	MarkSkipped    bool          // MARK_SKIPPED — post a terminal `ci` status on never-tested intermediate commits
	CheckMemory    string        // CHECK_MEMORY — docker --memory for check/scan containers (e.g. "2g"; empty = unlimited)
	CheckCPUs      string        // CHECK_CPUS — docker --cpus (e.g. "2"; empty = unlimited)
	CheckPids      string        // CHECK_PIDS — docker --pids-limit (e.g. "4096"; empty = unlimited)
	ImageRefresh   time.Duration // IMAGE_REFRESH_HOURS — re-pull present images this often (0 = never, the default)
	Concurrency    int           // CONCURRENCY — refs swept in parallel (default 1 = serial)

	CheckConcurrency int           // CHECK_CONCURRENCY — a commit's checks run in parallel up to this many (default: host CPU count; 1 = serial)
	CheckCPUBudget   float64       // CHECK_CPU_BUDGET — total --cpus admitted at once across a commit's checks (default NumCPU)
	CacheEnabled     bool          // CACHE — opt-in clean dependency-cache copy-in (default false; CACHE=true enables)
	CacheRefresh     time.Duration // CACHE_REFRESH_HOURS — re-prime the golden cache at least this often (default 24h; 0 = only when missing/stale)
}

// RepoConfig is a repository's .poll-ci.yml.
type RepoConfig struct {
	Image   string   `yaml:"image"`
	Checks  []Check  `yaml:"checks"`
	Promote *Promote `yaml:"promote"`
	Scan    *Scan    `yaml:"scan"`
	Cache   *Cache   `yaml:"cache"`
}

// Cache configures dependency caching for a repo. Three forms in .poll-ci.yml:
//
//	(absent)                         → auto-detect from ecosystem marker files
//	cache: false                     → disabled for this repo
//	cache: {paths: […], prime: "…"}  → explicit cache paths + prime command
//
// A clean "golden" cache is built once by the prime command in an isolated
// container and then copied into each check container; checks never write it
// back, so it cannot be poisoned by a run (or by a PR). It only speeds runs up —
// a check must still pass from a cold cache.
type Cache struct {
	Disabled bool     // cache: false
	Explicit bool     // an explicit mapping was given (skip auto-detection)
	Paths    []string // container paths to persist (absolute)
	Prime    string   // command run in a clean container to populate the cache
}

// UnmarshalYAML accepts either `cache: false` (a scalar bool) or an explicit
// `cache: {paths, prime}` mapping; absence leaves RepoConfig.Cache nil, which
// the runner treats as "auto-detect".
func (c *Cache) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		var b bool
		if err := value.Decode(&b); err != nil {
			return fmt.Errorf("cache: want `false` or a mapping {paths, prime}")
		}
		c.Disabled = !b
		return nil
	}
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("cache: want `false` or a mapping {paths, prime}")
	}
	// Node.Decode does not inherit the outer decoder's KnownFields setting.
	for i := 0; i < len(value.Content); i += 2 {
		key := value.Content[i]
		if key.Value != "paths" && key.Value != "prime" {
			return fmt.Errorf("line %d: unknown cache field %q", key.Line, key.Value)
		}
	}
	var r struct {
		Paths []string `yaml:"paths"`
		Prime string   `yaml:"prime"`
	}
	if err := value.Decode(&r); err != nil {
		return fmt.Errorf("invalid cache: %w", err)
	}
	c.Explicit = true
	c.Paths = r.Paths
	c.Prime = strings.TrimSpace(r.Prime)
	return nil
}

// Default trivy image + cache volume for the built-in scan: step.
const (
	DefaultTrivyImage       = "aquasec/trivy:latest"
	DefaultTrivyCacheVolume = "poll-ci-trivy-cache"
	DefaultTrivyScanners    = "vuln,secret,misconfig"
	DefaultTrivySeverity    = "HIGH,CRITICAL"
)

// Check is one named command to run.
type Check struct {
	Env     map[string]string `yaml:"env"` // explicit public values, never copied from the host
	Name    string            `yaml:"name"`
	Run     string            `yaml:"run"`
	Timeout int               `yaml:"timeout"` // seconds; 0 → DefaultTimeout
	CPUs    string            `yaml:"cpus"`    // optional docker --cpus, also the check's scheduler cost (empty → 1.0 when parallel)
	Memory  string            `yaml:"memory"`  // optional docker --memory cap (empty → CHECK_MEMORY)
}

// cpuCost is the check's scheduler cost and docker --cpus value: its cpus: hint,
// or 1.0 when unset. parseRepoConfig validates that a set hint parses positive.
func (ck Check) cpuCost() float64 {
	if ck.CPUs == "" {
		return 1
	}
	n, err := strconv.ParseFloat(ck.CPUs, 64)
	if err != nil || !positiveFinite(n) {
		return 1
	}
	return n
}

// Promote optionally fast-forwards a target branch to the tested commit when
// every check passes on a watched branch (never on PRs). It lets a deploy branch
// be gated behind green CI without GitHub Actions: e.g. watch `master`, and on
// green fast-forward `release`, which a deploy poller then ships.
//
// This needs the GITHUB_TOKEN to have "Contents: write". Status reporting alone
// only needs "Commit statuses: write" + "Contents: read", so promotion is opt-in
// and the extra scope is only required when a repo's .poll-ci.yml requests it.
type Promote struct {
	Branch string `yaml:"branch"` // target branch to fast-forward, e.g. "release"
}

// Scan optionally runs a trivy filesystem scan of the checkout as a built-in
// gate step, reported as a `ci/trivy` commit status. A finding fails the gate —
// so, combined with promote:, vulnerable/secret-leaking/misconfigured source
// never advances a deploy branch. This is shift-left supply-chain scanning of
// the SOURCE (dependency manifests, leaked secrets, Dockerfile/IaC misconfig),
// complementary to scanning built images at deploy time. trivy needs no GitHub
// token. It runs via trivy's own entrypoint (argv passing — no shell), and its
// vulnerability DB is cached in a named Docker volume so it isn't re-downloaded
// every run.
//
// Minimal form is just `scan: {}` — every field defaults.
type Scan struct {
	Image         string `yaml:"image"`          // trivy image (default aquasec/trivy:latest)
	Scanners      string `yaml:"scanners"`       // trivy --scanners (default vuln,secret,misconfig)
	Severity      string `yaml:"severity"`       // trivy --severity (default HIGH,CRITICAL)
	IgnoreUnfixed *bool  `yaml:"ignore-unfixed"` // trivy --ignore-unfixed (default true)
	Path          string `yaml:"path"`           // sub-path under the repo to scan (default ".")
	Timeout       int    `yaml:"timeout"`        // seconds; 0 → DefaultTimeout
	CacheVolume   string `yaml:"cache-volume"`   // key for a branch-scoped trivy DB cache
}

// LoadRunnerConfig builds the engine configuration from environment variables.
func LoadRunnerConfig() (*RunnerConfig, error) {
	c := &RunnerConfig{
		Token:          os.Getenv("GITHUB_TOKEN"),
		APIBase:        envOr("GITHUB_API", "https://api.github.com"),
		GitHost:        envOr("GIT_HOST", "github.com"),
		WorkDir:        defaultWorkDir(),
		StateFile:      os.Getenv("STATE_FILE"),
		CheckTools:     os.Getenv("POLL_CI_TOOLS"),
		DefaultImage:   envOr("DEFAULT_IMAGE", "alpine:latest"),
		DockerBin:      envOr("DOCKER_BIN", "docker"),
		PollPRs:        truthy(os.Getenv("POLL_PRS")),
		ShortCircuit:   boolEnv("SHORT_CIRCUIT", true),
		MarkSkipped:    truthy(os.Getenv("MARK_SKIPPED")),
		CheckMemory:    os.Getenv("CHECK_MEMORY"),
		CheckCPUs:      os.Getenv("CHECK_CPUS"),
		CheckPids:      os.Getenv("CHECK_PIDS"),
		PollInterval:   secondsOr("POLL_INTERVAL", 60),
		DefaultTimeout: secondsOr("DEFAULT_TIMEOUT", 1800),
		ImageRefresh:   hoursOr("IMAGE_REFRESH_HOURS", 0),
		Concurrency:    intEnv("CONCURRENCY", 1),

		CheckConcurrency: intEnv("CHECK_CONCURRENCY", runtime.NumCPU()),
		CheckCPUBudget:   floatEnv("CHECK_CPU_BUDGET", float64(runtime.NumCPU())),
		CacheEnabled:     boolEnv("CACHE", false),
		CacheRefresh:     hoursOr("CACHE_REFRESH_HOURS", 24),
	}
	if c.Concurrency < 1 {
		c.Concurrency = 1
	}
	if c.CheckConcurrency < 1 {
		c.CheckConcurrency = 1
	}
	if file := os.Getenv("GITHUB_TOKEN_FILE"); file != "" {
		if c.Token != "" {
			return nil, fmt.Errorf("set only one of GITHUB_TOKEN and GITHUB_TOKEN_FILE")
		}
		data, err := readConfigFile(file, false)
		if err != nil {
			return nil, fmt.Errorf("read GITHUB_TOKEN_FILE: %w", err)
		}
		c.Token = strings.TrimSpace(string(data))
	}
	if c.Token == "" || c.Token == "REPLACE_WITH_TOKEN" || strings.IndexFunc(c.Token, func(r rune) bool { return r < '!' || r > '~' }) >= 0 {
		return nil, fmt.Errorf("a valid GITHUB_TOKEN or GITHUB_TOKEN_FILE is required")
	}
	if !safeArg(c.DefaultImage) {
		return nil, fmt.Errorf("invalid DEFAULT_IMAGE")
	}
	if c.CheckMemory != "" && !validMemory(c.CheckMemory) {
		return nil, fmt.Errorf("CHECK_MEMORY must be a positive Docker memory limit, e.g. 2g")
	}
	if c.CheckCPUs != "" && !validCPUs(c.CheckCPUs) {
		return nil, fmt.Errorf("CHECK_CPUS must be a positive number")
	}
	if c.CheckPids != "" {
		if n, err := strconv.ParseUint(c.CheckPids, 10, 63); err != nil || n == 0 {
			return nil, fmt.Errorf("CHECK_PIDS must be a positive integer")
		}
	}
	c.APIBase = strings.TrimRight(c.APIBase, "/")
	api, err := url.Parse(c.APIBase)
	if err != nil || api.Hostname() == "" || api.User != nil || api.RawQuery != "" || api.ForceQuery || api.Fragment != "" ||
		(api.Scheme != "https" && !(api.Scheme == "http" && (api.Hostname() == "localhost" || net.ParseIP(api.Hostname()).IsLoopback()))) {
		return nil, fmt.Errorf("GITHUB_API must be an HTTPS base URL without credentials, query or fragment (HTTP allowed on loopback)")
	}
	host, err := url.Parse("https://" + c.GitHost)
	if err != nil || host.Hostname() == "" || host.Host != c.GitHost {
		return nil, fmt.Errorf("GIT_HOST must be a hostname with optional port")
	}

	// Targets: either a single REPO+BRANCH, or a REPOS_FILE listing several.
	refs, err := loadRefs()
	if err != nil {
		return nil, err
	}
	c.Refs = refs

	if err := os.MkdirAll(c.WorkDir, 0o700); err != nil {
		return nil, fmt.Errorf("WORK_DIR %q: %w", c.WorkDir, err)
	}
	if os.Getenv("WORK_DIR") == "" {
		// The fallback under a shared temp directory could be a pre-existing link.
		if info, err := os.Lstat(c.WorkDir); err != nil || !info.IsDir() {
			return nil, fmt.Errorf("unsafe default work directory %q, set WORK_DIR", c.WorkDir)
		}
	}
	if err := syscall.Access(c.WorkDir, writeAndSearch); err != nil {
		return nil, fmt.Errorf("WORK_DIR %q is not writable: %w", c.WorkDir, err)
	}
	if c.StateFile == "" {
		c.StateFile = filepath.Join(c.WorkDir, "state.json")
	}
	return c, nil
}

const writeAndSearch = 3 // POSIX W_OK | X_OK on a directory

// Resolve paths without creating directories or reading credentials. The
// daemon, status and health commands must always select the same state file.
func defaultWorkDir() string {
	if dir := os.Getenv("WORK_DIR"); dir != "" {
		return dir
	}
	const persistent = "/var/lib/poll-ci"
	if err := syscall.Access(persistent, writeAndSearch); err == nil ||
		(os.IsNotExist(err) && syscall.Access(filepath.Dir(persistent), writeAndSearch) == nil) {
		return persistent
	}
	return filepath.Join(os.TempDir(), "poll-ci")
}

func defaultStatePath() string {
	if file := os.Getenv("STATE_FILE"); file != "" {
		return file
	}
	return filepath.Join(defaultWorkDir(), "state.json")
}

// loadRefs reads REPO/BRANCH or REPOS_FILE into a list of Refs.
func loadRefs() ([]Ref, error) {
	if path := os.Getenv("REPOS_FILE"); path != "" {
		return loadReposFile(path)
	}
	repo := os.Getenv("REPO")
	if repo == "" {
		return nil, fmt.Errorf("set REPO=owner/name (and optional BRANCH) or REPOS_FILE=/path/to/repos.yml")
	}
	ref, err := parseRef(repo, envOr("BRANCH", "main"))
	if err != nil {
		return nil, err
	}
	return []Ref{ref}, nil
}

// loadReposFile parses a repos.yml of the form:
//
//	repos:
//	  - repo: owner/name
//	    branch: main
func loadReposFile(path string) ([]Ref, error) {
	data, err := readConfigFile(path, false)
	if err != nil {
		return nil, fmt.Errorf("read REPOS_FILE: %w", err)
	}
	var f struct {
		Repos []struct {
			Repo   string `yaml:"repo"`
			Branch string `yaml:"branch"`
		} `yaml:"repos"`
	}
	if err := decodeConfig(data, &f); err != nil {
		return nil, fmt.Errorf("parse REPOS_FILE: %w", err)
	}
	if len(f.Repos) == 0 {
		return nil, fmt.Errorf("REPOS_FILE %q lists no repos", path)
	}
	var refs []Ref
	seen := make(map[string]bool)
	for _, r := range f.Repos {
		branch := r.Branch
		if branch == "" {
			branch = "main"
		}
		ref, err := parseRef(r.Repo, branch)
		if err != nil {
			return nil, err
		}
		key := strings.ToLower(ref.Repo()) + "@" + ref.Branch
		if seen[key] {
			return nil, fmt.Errorf("duplicate REPOS_FILE target %s", ref)
		}
		seen[key] = true
		refs = append(refs, ref)
	}
	return refs, nil
}

// decodeConfig rejects typos and extra documents. Silently ignoring a gate
// or running checks against the wrong branch could produce a false green.
func decodeConfig(data []byte, dst any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(new(yaml.Node)); err != io.EOF {
		if err != nil {
			return err
		}
		return fmt.Errorf("expected one YAML document")
	}
	return nil
}

// Repository-controlled files must not link to host files. Operator-managed
// configs and secrets can be symlinks, as with mounted Kubernetes secrets.
func readConfigFile(filename string, fromRepo bool) ([]byte, error) {
	const limit = 1 << 20
	flags := os.O_RDONLY | syscall.O_NONBLOCK
	if fromRepo {
		flags |= syscall.O_NOFOLLOW
	}
	f, err := os.OpenFile(filename, flags, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, fmt.Errorf("%s must be a regular file of at most 1 MiB", filepath.Base(filename))
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, fmt.Errorf("%s exceeds 1 MiB", filepath.Base(filename))
	}
	return data, nil
}

func loadRepoConfig(filename string) (*RepoConfig, error) {
	data, err := readConfigFile(filename, true)
	if err != nil {
		return nil, err
	}
	return parseRepoConfig(data)
}

var checkEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// parseRepoConfig parses a .poll-ci.yml byte slice and validates it.
func parseRepoConfig(data []byte) (*RepoConfig, error) {
	var rc RepoConfig
	if err := decodeConfig(data, &rc); err != nil {
		return nil, fmt.Errorf("invalid .poll-ci.yml: %w", err)
	}
	if len(rc.Checks) == 0 {
		return nil, fmt.Errorf(".poll-ci.yml defines no checks")
	}
	if rc.Image != "" && !safeArg(rc.Image) {
		return nil, fmt.Errorf("invalid image reference")
	}
	// GitHub treats commit status context names as case-insensitive.
	// ci/promote is a post-check transition in the activity monitor.
	seen := map[string]bool{"trivy": rc.Scan != nil, "promote": true}
	for i, ck := range rc.Checks {
		if ck.Name == "" || strings.TrimSpace(ck.Name) != ck.Name || strings.IndexFunc(ck.Name, unicode.IsControl) >= 0 {
			return nil, fmt.Errorf("check #%d needs a name without control characters or surrounding whitespace", i+1)
		}
		if strings.TrimSpace(ck.Run) == "" || strings.IndexByte(ck.Run, 0) >= 0 {
			return nil, fmt.Errorf("check %q has no valid run command", ck.Name)
		}
		for name, value := range ck.Env {
			if !checkEnvName.MatchString(name) || strings.IndexByte(value, 0) >= 0 {
				return nil, fmt.Errorf("check %q has an invalid environment variable", ck.Name)
			}
		}
		if ck.Timeout < 0 || int64(ck.Timeout) > maxSeconds {
			return nil, fmt.Errorf("check %q has invalid timeout in seconds", ck.Name)
		}
		key := strings.ToLower(ck.Name)
		if seen[key] {
			return nil, fmt.Errorf("duplicate check name or built-in status %q", ck.Name)
		}
		seen[key] = true
		if ck.CPUs != "" && !validCPUs(ck.CPUs) {
			return nil, fmt.Errorf("check %q cpus must be a positive number", ck.Name)
		}
		if ck.Memory != "" && !validMemory(ck.Memory) {
			return nil, fmt.Errorf("check %q memory must be a positive Docker memory limit, e.g. 2g", ck.Name)
		}
	}
	if rc.Promote != nil && !validBranch(rc.Promote.Branch) {
		return nil, fmt.Errorf("promote.branch must name a valid target branch")
	}
	if rc.Scan != nil {
		s := rc.Scan
		if s.Image == "" {
			s.Image = DefaultTrivyImage
		}
		if s.Scanners == "" {
			s.Scanners = DefaultTrivyScanners
		}
		if s.Severity == "" {
			s.Severity = DefaultTrivySeverity
		}
		if s.CacheVolume == "" {
			s.CacheVolume = DefaultTrivyCacheVolume
		}
		if strings.TrimSpace(s.Path) == "" {
			s.Path = "."
		}
		// These values become docker/trivy argv. We pass them as separate args
		// (no shell), but still reject anything outside a conservative charset so
		// a typo can't smuggle an option or path separator surprise.
		for _, f := range []struct{ name, val string }{
			{"scan.image", s.Image}, {"scan.scanners", s.Scanners},
			{"scan.severity", s.Severity}, {"scan.path", s.Path},
		} {
			if !safeArg(f.val) {
				return nil, fmt.Errorf("%s contains unsupported characters: %q", f.name, f.val)
			}
		}
		if !volumeName.MatchString(s.CacheVolume) {
			return nil, fmt.Errorf("scan.cache-volume must be a Docker volume name")
		}
		if s.Timeout < 0 || int64(s.Timeout) > maxSeconds {
			return nil, fmt.Errorf("scan.timeout must be a non-negative duration in seconds")
		}
		// safeArg's charset admits ".", so ".." would pass it — reject any
		// dot-dot element explicitly to keep the scan target inside the repo.
		for _, el := range strings.Split(s.Path, "/") {
			if el == ".." {
				return nil, fmt.Errorf("scan.path must stay inside the repo: %q", s.Path)
			}
		}
	}
	// An explicit cache: block must name at least one absolute path and a prime
	// command. cache:false and auto-detect (Cache nil) need no validation here.
	if rc.Cache != nil && rc.Cache.Explicit {
		if len(rc.Cache.Paths) == 0 {
			return nil, fmt.Errorf("cache.paths must list at least one path")
		}
		if rc.Cache.Prime == "" || strings.IndexByte(rc.Cache.Prime, 0) >= 0 {
			return nil, fmt.Errorf("cache.prime must be set (the command that populates the cache)")
		}
		for i, p := range rc.Cache.Paths {
			if !safeCachePath(p) {
				return nil, fmt.Errorf("cache.paths needs an absolute cache directory outside /repo, /proc, /sys and /dev without '..': %q", p)
			}
			rc.Cache.Paths[i] = path.Clean(p)
		}
	}
	return &rc, nil
}

// safeCachePath reports whether p is acceptable as a cache mount target: an
// absolute container path with no ".." element, over the same conservative
// charset as safeArg (so a typo can't smuggle a docker -v option or surprise).
func safeCachePath(p string) bool {
	if !path.IsAbs(p) {
		return false
	}
	// A copied cache must never overwrite the sources under test.
	switch strings.SplitN(path.Clean(p), "/", 3)[1] {
	case "", "repo", "dev", "proc", "sys":
		return false
	}
	for _, c := range p {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '.' || c == '_' || c == '-' || c == '/':
		default:
			return false
		}
	}
	for _, el := range strings.Split(p, "/") {
		if el == ".." {
			return false
		}
	}
	return true
}

// safeArg reports whether s is safe to pass as a single docker/trivy argument:
// it must start alphanumeric and contain only a conservative set (covers image
// refs like aquasec/trivy:0.58.1@sha256:…, scanner/severity CSV lists, and
// relative paths). Excludes whitespace and shell metacharacters.
func safeArg(s string) bool {
	if s == "" {
		return false
	}
	if !((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z') ||
		(s[0] >= '0' && s[0] <= '9') || s[0] == '.') {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == ',' || c == '.' || c == '_' || c == '-' || c == '/' || c == ':' || c == '@' || c == '+':
		default:
			return false
		}
	}
	return true
}

var (
	volumeName = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_.-]+$")
	repoPart   = regexp.MustCompile("^[a-zA-Z0-9_.-]+$")
	objectID   = regexp.MustCompile("^[a-fA-F0-9]{40}([a-fA-F0-9]{24})?$")
	memorySize = regexp.MustCompile("(?i)^([0-9]*[.]?[0-9]+)(b|[kmgtp](i?b)?)?$")
)

func validSHA(s string) bool        { return objectID.MatchString(s) }
func positiveFinite(n float64) bool { return n > 0 && !math.IsInf(n, 0) }

func validCPUs(s string) bool {
	n, err := strconv.ParseFloat(s, 64)
	return err == nil && positiveFinite(n) && safeArg(s)
}

func validMemory(s string) bool {
	m := memorySize.FindStringSubmatch(s)
	if m == nil {
		return false
	}
	n, err := strconv.ParseFloat(m[1], 64)
	return err == nil && positiveFinite(n)
}

// Follow git-check-ref-format --branch while accepting nested and non-ASCII
// names. In particular, ls-remote treats some invalid names as glob patterns.
func validBranch(s string) bool {
	if s == "" || s == "HEAD" || s == "@" || strings.HasPrefix(s, "-") || strings.HasSuffix(s, ".") ||
		strings.Contains(s, "..") || strings.Contains(s, "@{") || strings.ContainsAny(s, " ~^:?*[\\") ||
		strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return false
	}
	for _, part := range strings.Split(s, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

// parseRef turns "owner/name" + branch into a Ref.
func parseRef(repo, branch string) (Ref, error) {
	parts := strings.Split(strings.TrimSpace(repo), "/")
	if len(parts) != 2 {
		return Ref{}, fmt.Errorf("repo %q must be in the form owner/name", repo)
	}
	for _, part := range parts {
		if !repoPart.MatchString(part) || part == "." || part == ".." {
			return Ref{}, fmt.Errorf("invalid repo %q, expected owner/name", repo)
		}
	}
	if branch == "" {
		branch = "main"
	}
	if !validBranch(branch) {
		return Ref{}, fmt.Errorf("invalid branch %q", branch)
	}
	return Ref{Owner: parts[0], Name: parts[1], Branch: branch}, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

const maxSeconds = math.MaxInt64 / int64(time.Second)

// secondsOr reads a positive-seconds env var, warning (and falling back to
// def) on anything unparseable rather than silently ignoring it.
func secondsOr(key string, def int) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return time.Duration(def) * time.Second
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 || int64(n) > maxSeconds {
		log.Printf("config: ignoring invalid %s=%q (want positive seconds); using %ds", key, v, def)
		return time.Duration(def) * time.Second
	}
	return time.Duration(n) * time.Second
}

func hoursOr(key string, def int) time.Duration {
	n := intEnv(key, def)
	if int64(n) > math.MaxInt64/int64(time.Hour) {
		log.Printf("config: %s exceeds maximum duration; using %dh", key, def)
		n = def
	}
	return time.Duration(n) * time.Hour
}

// intEnv reads a non-negative integer env var, warning (and falling back to
// def) on anything unparseable rather than silently ignoring it.
func intEnv(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		log.Printf("config: ignoring invalid %s=%q (want a non-negative integer); using %d", key, v, def)
		return def
	}
	return n
}

// floatEnv reads a positive-float env var, warning (and falling back to def) on
// anything unparseable rather than silently ignoring it.
func floatEnv(key string, def float64) float64 {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.ParseFloat(v, 64)
	if err != nil || !positiveFinite(n) {
		log.Printf("config: ignoring invalid %s=%q (want a positive number); using %g", key, v, def)
		return def
	}
	return n
}

func truthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// boolEnv reads a boolean env var, returning def when unset or unrecognized.
func boolEnv(key string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}
