package main

// cache.go — opt-in dependency caching. A clean "golden" cache is built once by
// an ecosystem-detected (or repo-declared) prime command in an isolated
// container, then copied into every check container. Checks never write the
// golden back, so it cannot be poisoned by a run or a PR; it only ever makes
// runs faster, never changes their result (a check must still pass from cold).

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ecoPreset is one ecosystem's cache rule: the marker file that identifies a
// module, the global cache paths to persist, and the command that populates them
// from inside a module directory.
type ecoPreset struct {
	marker string
	paths  []string
	cmd    string
}

// ecoPresets maps common ecosystems to cache presets. Detection is
// monorepo-aware (detectCachePlan walks the tree), so a repo with several
// modules — or a polyglot repo — gets every module primed, not just the root.
// Commands assume the repo's image has the toolchain; override with an explicit
// cache: block when a preset doesn't fit.
var ecoPresets = []ecoPreset{
	{"go.mod", []string{"/go/pkg/mod", "/root/.cache/go-build"}, "go mod download"},
	{"package-lock.json", []string{"/root/.npm"}, "npm ci"},
	{"yarn.lock", []string{"/usr/local/share/.cache/yarn", "/root/.cache/yarn"}, "yarn install --frozen-lockfile"},
	{"pnpm-lock.yaml", []string{"/root/.local/share/pnpm/store"}, "pnpm install --frozen-lockfile"},
	{"requirements.txt", []string{"/root/.cache/pip"}, "pip download -r requirements.txt -d /tmp/poll-ci-pip"},
	{"poetry.lock", []string{"/root/.cache/pypoetry", "/root/.cache/pip"}, "poetry install --no-root --no-interaction"},
	{"Cargo.lock", []string{"/root/.cargo/registry", "/root/.cargo/git"}, "cargo fetch"},
}

// cachePlan is the resolved caching for a run. Empty paths ⇒ no caching.
type cachePlan struct {
	paths   []string
	prime   string
	markers []string
}

// cacheMount is a golden host directory to copy into a check container at a path.
type cacheMount struct {
	hostDir       string
	containerPath string
}

// resolveCache decides what (if anything) to cache for this run: global CACHE
// off or `cache: false` ⇒ nothing; explicit `cache:` ⇒ as declared; otherwise
// auto-detect by ecosystem marker files in the checkout.
func (r *Runner) resolveCache(rc *RepoConfig, dir string) cachePlan {
	if !r.cfg.CacheEnabled {
		return cachePlan{}
	}
	if rc.Cache != nil && rc.Cache.Disabled {
		return cachePlan{}
	}
	plan := detectCachePlan(dir)
	if rc.Cache != nil && rc.Cache.Explicit {
		// Explicit commands can still depend on the repository lockfiles.
		plan.paths, plan.prime = dedupe(rc.Cache.Paths), rc.Cache.Prime
	}
	return plan
}

// detectCachePlan walks the checkout (bounded depth, skipping vcs/vendor/deps
// directories) for ecosystem markers and builds a plan that primes EVERY module
// found — so a monorepo's nested Go modules and JS workspaces are all warmed, not
// just the repo root. The prime runs each module's populate command in its own
// directory; try every module, but only publish a complete prime.
func detectCachePlan(dir string) cachePlan {
	const maxDepth = 4
	idx := make(map[string]int, len(ecoPresets))
	for i, p := range ecoPresets {
		idx[p.marker] = i
	}
	dirsFor := make([][]string, len(ecoPresets))
	var plan cachePlan
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		if d.IsDir() {
			if rel == "." {
				return nil
			}
			switch d.Name() {
			case ".git", "vendor", "node_modules", "testdata":
				return filepath.SkipDir
			}
			if strings.Count(rel, string(filepath.Separator))+1 > maxDepth {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if i, ok := idx[d.Name()]; ok {
			dirsFor[i] = append(dirsFor[i], filepath.Dir(rel))
			plan.markers = append(plan.markers, rel)
		} else {
			switch d.Name() {
			case "go.sum", "go.work", "go.work.sum", "package.json", "pyproject.toml", "Cargo.toml":
				plan.markers = append(plan.markers, rel)
			}
		}
		return nil
	})
	seen := map[string]bool{}
	var primes []string
	for i, p := range ecoPresets {
		if len(dirsFor[i]) == 0 {
			continue
		}
		for _, path := range p.paths {
			if !seen[path] {
				seen[path] = true
				plan.paths = append(plan.paths, path)
			}
		}
		for _, rd := range dirsFor[i] {
			if strings.HasPrefix(rd, "-") {
				rd = "./" + rd
			}
			if rd == "." {
				primes = append(primes, p.cmd+" || failed=1")
			} else {
				primes = append(primes, "(cd "+shQuote(rd)+" && "+p.cmd+") || failed=1")
			}
		}
	}
	if len(primes) > 0 {
		// Some presets use only one of several paths depending on the tool
		// version. Create the others empty so harvest can distinguish a real
		// copy failure from an optional directory.
		plan.prime = "mkdir -p " + strings.Join(plan.paths, " ") + "; failed=0; " + strings.Join(primes, "; ") + `; exit "$failed"`
	}
	return plan
}

// shQuote single-quotes s for safe inclusion in a /bin/sh command.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// cacheMeta records what the golden cache was primed from, so it can be
// re-primed exactly when dependencies change. Stored beside the cache.
type cacheMeta struct {
	InputHash string `json:"input_hash"`
	Primed    int64  `json:"primed_unix"`
}

// prepareCache makes the golden cache for this run current (re-priming when this
// is a prime-eligible branch run and the lockfiles changed or the refresh window
// lapsed) and returns the host dirs to copy into each check container. It is
// best-effort: any failure logs and falls back to whatever golden exists (the
// affected checks just run colder), never failing the run.
func (r *Runner) prepareCache(ctx context.Context, ref Ref, image, dir string, plan cachePlan, canPrime bool) []cacheMount {
	if len(plan.paths) == 0 {
		return nil
	}
	root := filepath.Join(r.cfg.WorkDir, "cache", cacheKey(ref.Repo(), ref.Branch))
	lk := r.cacheLock(root)
	lk.Lock()
	defer lk.Unlock()

	if canPrime && plan.prime != "" {
		hash := plan.inputHash(dir, image)
		if r.cacheNeedsPrime(root, plan, hash) {
			log.Printf("[%s] priming cache: %s", ref, strings.Join(plan.paths, ", "))
			if err := r.primeCache(ctx, image, dir, root, plan, hash); err != nil {
				log.Printf("[%s] cache prime failed (using previous cache if available): %v", ref, oneLine(scrub(err.Error(), r.secrets...)))
			}
		}
	}

	var mounts []cacheMount
	for _, p := range plan.paths {
		gdir := cachePathDir(root, p)
		if fi, err := os.Lstat(gdir); err == nil && fi.IsDir() {
			mounts = append(mounts, cacheMount{hostDir: gdir, containerPath: p})
		}
	}
	return mounts
}

// Changes to the image reference, prime recipe, paths or lockfiles invalidate
// a previous prime, even with CACHE_REFRESH_HOURS=0.
func (plan cachePlan) inputHash(dir, image string) string {
	inputs := []string{image, plan.prime, lockfileHash(dir, plan.markers)}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(append(inputs, plan.paths...), "\x00"))))
}

func (r *Runner) cacheNeedsPrime(root string, plan cachePlan, hash string) bool {
	for _, p := range plan.paths {
		if fi, err := os.Lstat(cachePathDir(root, p)); err != nil || !fi.IsDir() {
			return true
		}
	}
	meta := r.readCacheMeta(root)
	return meta == nil || meta.InputHash != hash ||
		(r.cfg.CacheRefresh > 0 && time.Since(time.Unix(meta.Primed, 0)) >= r.cfg.CacheRefresh)
}

// primeCache runs the plan's prime command in a clean container (seeded with any
// existing golden so it updates incrementally rather than re-downloading), then
// stages every cache path together before replacing the previous cache.
func (r *Runner) primeCache(ctx context.Context, image, dir, root string, plan cachePlan, hash string) error {
	cctx, cancel := context.WithTimeout(ctx, r.cfg.DefaultTimeout)
	defer cancel()

	cid, err := r.dockerCreate(cctx, image, plan.prime, r.cfg.CheckCPUs, r.cfg.CheckMemory, nil)
	if err != nil {
		return fmt.Errorf("create: %v", err)
	}
	defer r.dockerRemove(cid)

	if err := r.dockerCopyIn(cctx, dir, cid); err != nil {
		return fmt.Errorf("copy sources: %v", err)
	}
	for _, p := range plan.paths {
		gdir := cachePathDir(root, p)
		if fi, err := os.Lstat(gdir); err == nil && fi.IsDir() {
			if err := r.dockerCopyDirIn(cctx, gdir, cid, p); err != nil {
				log.Printf("cache: seed %s: %v", p, oneLine(err.Error()))
			}
		}
	}

	_, _, startErr := r.dockerStart(cctx, cid, os.Stdout)
	code, err := r.dockerOutcome(cctx, cid, startErr)
	if err != nil {
		return fmt.Errorf("run: %v", err)
	}
	if code != 0 {
		return fmt.Errorf("prime command exited %d", code)
	}

	return r.harvestCache(cctx, cid, root, plan.paths, hash)
}

// Keep the previous cache and metadata together if any harvest step fails.
func (r *Runner) harvestCache(ctx context.Context, cid, root string, paths []string, hash string) error {
	tmp := root + ".tmp"
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	for _, p := range paths {
		dst := cachePathDir(tmp, p)
		if err := os.MkdirAll(dst, 0o700); err != nil {
			return err
		}
		if _, errb, err := r.dockerRun(ctx, "cp", cid+":"+p+"/.", dst); err != nil {
			return fmt.Errorf("harvest %s: %v: %s", p, err, oneLine(errb))
		}
	}
	meta := cacheMeta{InputHash: hash, Primed: time.Now().Unix()}
	if err := writeJSONFile(filepath.Join(tmp, "meta.json"), meta); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	old := root + ".old"
	if err := os.RemoveAll(old); err != nil {
		return err
	}
	if err := os.Rename(root, old); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(tmp, root); err != nil {
		os.Rename(old, root) // best-effort restore
		return err
	}
	return os.RemoveAll(old)
}

// dockerCopyDirIn streams a host directory into a container at containerPath via
// `docker cp -` (a tar extracted at /), mirroring dockerCopyIn for the checkout.
func (r *Runner) dockerCopyDirIn(ctx context.Context, hostDir, cid, containerPath string) error {
	cmd := command(ctx, r.cfg.DockerBin, "cp", "-", cid+":/")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	var errb bytes.Buffer
	cmd.Stderr = &errb
	if err := cmd.Start(); err != nil {
		return err
	}
	// Names are prefixed with the (slash-stripped) container path, so extracting
	// at "/" lands them at containerPath and creates intermediate dirs.
	tarErr := writeTar(stdin, hostDir, strings.TrimPrefix(containerPath, "/"))
	stdin.Close()
	waitErr := cmd.Wait()
	if tarErr != nil {
		return tarErr
	}
	if waitErr != nil {
		return fmt.Errorf("%v: %s", waitErr, oneLine(errb.String()))
	}
	return nil
}

func (r *Runner) readCacheMeta(root string) *cacheMeta {
	data, err := os.ReadFile(filepath.Join(root, "meta.json"))
	if err != nil {
		return nil
	}
	var m cacheMeta
	if json.Unmarshal(data, &m) != nil {
		return nil
	}
	return &m
}

// cacheLock returns the per-cache-key mutex, serializing prime/harvest so two
// runs sharing a golden never write it at once.
func (r *Runner) cacheLock(key string) *sync.Mutex {
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	m := r.cacheLocks[key]
	if m == nil {
		m = &sync.Mutex{}
		r.cacheLocks[key] = m
	}
	return m
}
