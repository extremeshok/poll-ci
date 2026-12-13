package main

// runner.go — the heart of poll-ci. For each watched ref it reads the branch
// HEAD via `git ls-remote`, and when the SHA is new it checks the commit out,
// reads .poll-ci.yml, runs each check in the repo-declared image via the host
// Docker socket, and reports the results as GitHub commit statuses.
//
// Sources reach the check container by streaming a tar of the checkout in over
// `docker cp` — so the canonical run needs nothing mounted but the Docker
// socket (no shared host work directory).

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Runner ties together config, the GitHub client, and the seen-SHA store.
type Runner struct {
	cfg           *RunnerConfig
	gh            *GitHub
	store         *Store
	monitor       *monitor
	authB64       string      // base64("x-access-token:" + token), for git's auth header
	secrets       []string    // every form of the token that must never reach a log line
	instance      string      // label value scoping this instance's containers for the orphan sweep
	cleanupNeeded atomic.Bool // a timed-out Docker operation may have left a container

	pullMu sync.Mutex           // guards pulled (PollOnce may run refs concurrently)
	pulled map[string]time.Time // image → last pull attempt, for IMAGE_REFRESH_HOURS

	cacheMu    sync.Mutex             // guards cacheLocks
	cacheLocks map[string]*sync.Mutex // golden-cache key → prime/harvest serializer
}

// NewRunner constructs a Runner.
func NewRunner(cfg *RunnerConfig, gh *GitHub, store *Store) *Runner {
	auth := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + cfg.Token))
	return &Runner{
		cfg: cfg, gh: gh, store: store,
		authB64:    auth,
		secrets:    []string{cfg.Token, auth},
		instance:   newID(), // the watcher supplies its persistent ID after locking state
		pulled:     map[string]time.Time{},
		cacheLocks: map[string]*sync.Mutex{},
	}
}

// PollOnce sweeps repositories in parallel. Branches of the same repo share
// commit statuses and PRs, so process those together and only list PRs once.
func (r *Runner) PollOnce(ctx context.Context) {
	if r.cleanupNeeded.Swap(false) {
		r.sweepOrphans(ctx)
	}
	r.retryDeliveries(ctx)
	r.reconcileInFlight(ctx)
	var repos []string
	groups := make(map[string][]Ref)
	for _, ref := range r.cfg.Refs {
		repo := strings.ToLower(ref.Repo())
		if len(groups[repo]) == 0 {
			repos = append(repos, repo)
		}
		groups[repo] = append(groups[repo], ref)
	}
	sem := make(chan struct{}, min(len(repos), max(1, r.cfg.Concurrency)))
	var wg sync.WaitGroup
	for _, repo := range repos {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(refs []Ref) {
			defer wg.Done()
			defer func() { <-sem }()
			for _, ref := range refs {
				if ctx.Err() != nil {
					return
				}
				if err := r.processBranch(ctx, ref); err != nil {
					log.Printf("[%s] %v", ref, err)
					r.recordProblem(ref, "branch")
				}
			}
			if r.cfg.PollPRs && ctx.Err() == nil {
				if err := r.processPRs(ctx, refs[0]); err != nil {
					log.Printf("[%s] pulls: %v", refs[0].Repo(), err)
					r.recordProblem(refs[0], "pulls")
				}
			}
		}(groups[repo])
	}
	wg.Wait()
}

// supersededError is the cancellation cause used when a newer commit appears
// mid-run; `by` is the short SHA of the newer tip.
type supersededError struct{ by string }

func (e *supersededError) Error() string { return "superseded by " + e.by }

// processBranch handles one watched branch: detect a new HEAD and run it. When
// short-circuiting is enabled (default) and a newer commit lands while a run is
// in flight, that run is aborted and the loop jumps straight to the newest tip —
// so a busy repo never wastes a full CI run on an already-superseded commit.
func (r *Runner) processBranch(ctx context.Context, ref Ref) error {
	for {
		superseded, err := r.processBranchOnce(ctx, ref)
		if err != nil {
			return err
		}
		if !superseded || ctx.Err() != nil {
			return nil
		}
		// A newer commit arrived mid-run — loop immediately to test it.
	}
}

// processBranchOnce processes the current tip once, returning superseded=true if
// the run was aborted because a newer commit appeared (the caller then loops).
func (r *Runner) processBranchOnce(ctx context.Context, ref Ref) (bool, error) {
	tip, err := r.gitLsRemote(ctx, ref)
	r.recordPoll(ref, tip, err)
	if err != nil {
		return false, fmt.Errorf("ls-remote: %w", err)
	}
	if r.store.HasBranch(ref, tip) {
		return false, nil // already processed this exact commit
	}
	log.Printf("[%s] new commit %s", ref, short(tip))

	dir, sha, err := r.cloneBranch(ctx, ref)
	if err != nil {
		return false, fmt.Errorf("clone: %w", err)
	}
	defer os.RemoveAll(dir)

	// The branch may have moved between ls-remote and clone; trust the cloned SHA.
	if r.store.HasBranch(ref, sha) {
		return false, nil
	}
	k := ref.String() + ":" + sha

	// Run under a cancellable context; a watcher aborts it if a newer tip lands.
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil) // leak-safety; the explicit cancel below stops the watcher promptly
	if r.cfg.ShortCircuit {
		go r.watchForNewerTip(runCtx, ref, "refs/heads/"+ref.Branch, sha, cancel)
	}
	r.recordRun(ref, sha, 0)
	passed, completed := r.runCommit(runCtx, ref, sha, dir, true, k)
	cancel(nil) // run finished — stop the watcher

	// Short-circuited: a newer commit superseded this run before it finished.
	// runCommit has already resolved the per-check and ci/trivy contexts to
	// "superseded"; here we resolve the `ci` rollup and signal the caller to
	// test the newer tip. The SHA is deliberately NOT marked processed: it is
	// only ever revisited if the branch tip returns to it (a force-push revert),
	// and then it should re-run for real instead of staying "superseded" forever.
	// A completed run keeps its real check results even when a newer tip
	// arrived at the very end. A stale green result must not promote.
	var se *supersededError
	superseded := errors.As(context.Cause(runCtx), &se)
	if superseded && !completed {
		log.Printf("[%s] %s %s — abandoning stale run", ref, short(sha), se.Error())
		r.setStatus(ctx, ref, sha, StateError, "ci", se.Error())
		r.clearInFlight(k)
		return true, nil
	}

	if ctx.Err() != nil {
		// Engine shutdown — leave unmarked (and in-flight) so the restart either
		// re-runs it (still the tip) or reconciles its statuses (tip moved on).
		return false, nil
	}
	if !completed {
		return false, fmt.Errorf("could not persist run state for %s", short(sha))
	}
	if passed {
		if !superseded {
			superseded, err = r.maybePromote(ctx, ref, sha, dir)
		}
		if ctx.Err() != nil {
			// Shutdown landed during promotion; leave the commit unmarked so it
			// re-runs (and re-promotes) on restart rather than stranding ci/promote.
			return false, nil
		}
		if superseded || err != nil {
			// Never mark a result with outstanding promotion work processed.
			// Re-test only if this SHA is still (or becomes) the watched tip.
			r.clearInFlight(k)
			return superseded, err
		}
	}
	prev := r.store.LastTested(ref) // baseline before this run overwrites it
	if err := r.store.MarkBranch(ref, sha); err != nil {
		r.recordProblem(ref, "state")
		return false, err
	}
	r.clearInFlight(k)
	if r.cfg.MarkSkipped {
		r.markSkipped(ctx, ref, prev, sha)
	}
	return superseded, nil
}

// markSkipped posts a terminal `ci` status on commits that were pushed but
// never tested because a newer tip superseded them before a poll sampled them
// (poll-ci tests branch HEADs only). State `error`, not `success`: a green
// status would let branch protection pass an untested commit. The SHAs are not
// marked seen, so a force-push back to one re-runs it for real. Opt-in via
// MARK_SKIPPED.
func (r *Runner) markSkipped(ctx context.Context, ref Ref, prev, tested string) {
	if prev == "" || prev == tested {
		return
	}
	shas, err := r.gh.CompareCommits(ctx, ref, prev, tested)
	if err != nil {
		log.Printf("[%s] mark-skipped: %v", ref, err)
		return
	}
	for _, s := range shas {
		if ctx.Err() != nil {
			return
		}
		if s == tested || r.store.Has(ref, s) {
			continue
		}
		log.Printf("[%s] %s skipped (never the tip at a poll)", ref, short(s))
		r.postStatus(ctx, ref, s, StateError, "ci", "not tested — superseded by "+short(tested))
	}
}

// watchForNewerTip polls a ref (branch head or PR head) during a run and
// cancels it (with a supersededError cause) the moment the tip differs from
// the commit under test, letting the engine abandon the stale run and jump to
// the newest commit.
func (r *Runner) watchForNewerTip(ctx context.Context, ref Ref, refspec, running string, cancel context.CancelCauseFunc) {
	ticker := time.NewTicker(r.cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tip, err := r.gitLsRemoteRef(ctx, ref, refspec)
			if err != nil || tip == "" || tip == running {
				continue // transient error, or tip unchanged — keep running
			}
			log.Printf("[%s] newer commit %s on %s during run of %s — short-circuiting", ref.Repo(), short(tip), refspec, short(running))
			cancel(&supersededError{by: short(tip)})
			return
		}
	}
}

// processPRs runs same-repo open PR heads. Fork PRs are intentionally skipped:
// running untrusted contributor code beside the Docker socket is dangerous.
func (r *Runner) processPRs(ctx context.Context, ref Ref) error {
	prs, err := r.gh.ListOpenPRs(ctx, ref)
	if err != nil {
		return err
	}
	for _, pr := range prs {
		if ctx.Err() != nil {
			return nil
		}
		if !strings.EqualFold(pr.HeadRepo, ref.Repo()) {
			continue // fork PR — skip for safety
		}
		if pr.HeadSHA == "" || r.store.Has(ref, pr.HeadSHA) {
			continue
		}
		log.Printf("[%s] PR #%d head %s", ref.Repo(), pr.Number, short(pr.HeadSHA))
		dir, err := r.cloneCommit(ctx, ref, pr.HeadSHA)
		if err != nil {
			log.Printf("[%s] PR #%d clone: %v", ref.Repo(), pr.Number, err)
			r.recordProblem(ref, "clone")
			continue
		}
		k := prKey(ref, pr.Number) + ":" + pr.HeadSHA

		// Same short-circuit treatment as branches: a force-push to the PR head
		// mid-run aborts the stale run instead of wasting the rest of it.
		runCtx, cancel := context.WithCancelCause(ctx)
		if r.cfg.ShortCircuit {
			go r.watchForNewerTip(runCtx, ref, fmt.Sprintf("refs/pull/%d/head", pr.Number), pr.HeadSHA, cancel)
		}
		r.recordRun(ref, pr.HeadSHA, pr.Number)
		_, completed := r.runCommit(runCtx, ref, pr.HeadSHA, dir, false, k)
		cancel(nil) // run finished — stop the watcher
		os.RemoveAll(dir)

		var se *supersededError
		if !completed && errors.As(context.Cause(runCtx), &se) {
			log.Printf("[%s] PR #%d %s %s — abandoning stale run", ref.Repo(), pr.Number, short(pr.HeadSHA), se.Error())
			r.setStatus(ctx, ref, pr.HeadSHA, StateError, "ci", se.Error())
			r.clearInFlight(k) // not marked seen: a force-push back re-runs it
			continue           // the new head is picked up on the next sweep
		}
		if ctx.Err() != nil {
			return nil // shutting down — leave unmarked (and in-flight) so the restart resolves it
		}
		if !completed {
			return fmt.Errorf("could not persist run state for PR #%d", pr.Number)
		}
		if err := r.store.Mark(ref, pr.HeadSHA); err != nil {
			r.recordProblem(ref, "state")
			return fmt.Errorf("state: %w", err)
		}
		r.clearInFlight(k)
	}
	return nil
}

// prKey is the in-flight key for a PR run.
func prKey(ref Ref, n int) string { return ref.Repo() + "#" + strconv.Itoa(n) }

// clearInFlight clears a resolved run, logging (not propagating) save errors.
func (r *Runner) clearInFlight(k string) {
	if err := r.store.ClearInFlight(k); err != nil {
		log.Printf("state: %v", err)
	}
}

// reconcileInFlight terminalizes statuses leaked by a previous process that
// died mid-run. A killed run leaves its commit unmarked so it re-runs — but if
// the branch moved on before the restart, the old SHA is never revisited and
// its pending contexts would stay yellow on GitHub forever. For each recorded
// in-flight run, resolve its own outstanding pending contexts. This also
// handles an interrupted run that still points at HEAD but can no longer be
// cloned. Any unmarked HEAD will be re-run in the normal sweep.
func (r *Runner) reconcileInFlight(ctx context.Context) {
	for k, sha := range r.store.InFlightSnapshot() {
		if ctx.Err() != nil {
			return
		}
		ref, ok := r.refForKey(k)
		if !ok {
			r.clearInFlight(k) // the watched set changed; we can no longer attribute the run
			continue
		}
		statuses, err := r.gh.ListStatuses(ctx, ref, sha)
		if err != nil {
			log.Printf("[%s] reconcile %s: %v", ref.Repo(), short(sha), err)
			r.recordProblem(ref, "reporting")
			continue // Keep this SHA's marker and retry on the next poll.
		}
		n := 0
		for _, st := range statuses {
			if ctx.Err() != nil {
				return
			}
			if st.State == StatePending && r.store.ownsPending(k, ref.Repo(), sha, st.Context) {
				r.postStatus(ctx, ref, sha, StateError, st.Context, "interrupted by restart")
				n++
			}
		}
		if n > 0 {
			log.Printf("[%s] reconciled %d leaked pending status(es) on %s", ref.Repo(), n, short(sha))
		}
		r.clearInFlight(k)
	}
}

// refForKey resolves an in-flight key ("owner/name@branch" or "owner/name#pr")
// back to its watched ref.
func (r *Runner) refForKey(k string) (Ref, bool) {
	k, _, _ = strings.Cut(k, ":") // Git ref names cannot contain colons.
	for _, ref := range r.cfg.Refs {
		if k == ref.String() || strings.HasPrefix(k, ref.Repo()+"#") {
			return ref, true
		}
	}
	return Ref{}, false
}

// RunOnce processes a single SHA without consulting or updating state — for the
// ad-hoc `--once <sha>` mode. Returns true if every check passed.
func (r *Runner) RunOnce(ctx context.Context, ref Ref, sha string) bool {
	dir, err := r.cloneCommit(ctx, ref, sha)
	if err != nil {
		log.Printf("[%s] clone %s: %v", ref.Repo(), short(sha), err)
		return false
	}
	defer os.RemoveAll(dir)
	passed, _ := r.runCommit(ctx, ref, sha, dir, false, "")
	return passed
}

// unit is one gate step (a check or the scan): the commit-status context it
// resolves, its CPU cost, and the work itself. run reports (passed, one-line
// description); it must observe ctx cancellation and return promptly.
type unit struct {
	sctx string
	cost float64
	run  func(ctx context.Context) (ok bool, desc string)
}

// runUnits enforces a count cap and a total scheduling weight. A check
// heavier than the budget runs alone. Units report completed checks and
// leave interrupted ones for the caller to resolve.
func (r *Runner) runUnits(ctx context.Context, ref Ref, sha string, units []unit, maxCount int, budget float64) (failed int, completed []bool) {
	completed = make([]bool, len(units))
	if maxCount < 1 {
		maxCount = 1
	}
	var (
		mu      sync.Mutex
		cond    = sync.NewCond(&mu)
		running int
		used    float64
		wg      sync.WaitGroup
	)
	for i := range units {
		u := units[i]
		cost := u.cost
		if cost > budget {
			cost = budget // clamp so an over-budget unit still runs (alone)
		}
		mu.Lock()
		for running > 0 && (running >= maxCount || used+cost > budget) {
			cond.Wait()
		}
		if ctx.Err() != nil { // cancelled — stop launching new units
			mu.Unlock()
			break
		}
		running++
		used += cost
		mu.Unlock()

		wg.Add(1)
		go func(i int, u unit, cost float64) {
			defer wg.Done()
			// Keep the slot until the terminal status returns. Otherwise quick
			// checks can create an unbounded number of concurrent HTTP requests.
			defer func() {
				mu.Lock()
				running--
				used -= cost
				cond.Signal()
				mu.Unlock()
			}()
			r.recordStarted(ref, sha, u.sctx)
			ok, desc := u.run(ctx)
			if ctx.Err() != nil {
				return // cancelled mid-unit — the caller terminalizes this context
			}
			state := StateSuccess
			if !ok {
				state = StateFailure
				mu.Lock()
				failed++
				mu.Unlock()
			}
			desc = scrub(oneLine(desc), r.secrets...)
			log.Printf("[%s] %s %s → %s (%s)", ref, short(sha), u.sctx, state, desc)
			r.setStatus(ctx, ref, sha, state, u.sctx, desc)
			mu.Lock()
			completed[i] = true
			mu.Unlock()
		}(i, u, cost)
	}
	wg.Wait()
	return failed, completed
}

// runCommit reads the repo's .poll-ci.yml and runs every check (plus the optional
// trivy scan), posting commit statuses throughout. With CHECK_CONCURRENCY > 1 the
// gate steps run concurrently, bounded by a count cap and CHECK_CPU_BUDGET (see
// runUnits). passed reports whether all checks passed; completed reports whether
// the run reached a terminal result (vs being cut short by cancellation) — a
// completed run's results stand even if a late cancel raced in after the last
// unit finished. canPrime is true only for watched-branch runs, which may
// (re)build the golden dependency cache; PR and --once runs read it but never
// write it.
func (r *Runner) runCommit(ctx context.Context, ref Ref, sha, dir string, canPrime bool, runKey string) (passed, completed bool) {
	rc, err := r.readRepoConfig(dir)
	if err != nil {
		// No usable config: report one error status so the commit isn't silently ignored.
		log.Printf("[%s] %s: %v", ref, short(sha), err)
		r.setStatus(ctx, ref, sha, StateError, "ci", err.Error())
		return false, true // terminal: the error rollup is this commit's result
	}
	contexts := []string{"ci"}
	for _, ck := range rc.Checks {
		contexts = append(contexts, "ci/"+ck.Name)
	}
	if rc.Scan != nil {
		contexts = append(contexts, "ci/trivy")
	}
	total := len(contexts) - 1
	if runKey != "" {
		owned := contexts
		if canPrime && rc.Promote != nil {
			owned = append(owned, "ci/promote")
		}
		// Persist ownership before announcing any pending status.
		if err := r.store.SetInFlight(runKey, sha, owned...); err != nil {
			log.Printf("[%s] state: %v", ref, err)
			r.recordProblem(ref, "state")
			r.recordStatus(ref, sha, StateError, "ci")
			return false, false
		}
	}

	// Announce work before potentially slow image pulls and cache priming.
	r.setStatus(ctx, ref, sha, StatePending, "ci", fmt.Sprintf("running %d checks", total))
	for _, name := range contexts[1:] {
		if ctx.Err() != nil {
			break
		}
		r.setStatus(ctx, ref, sha, StatePending, name, "queued")
	}
	image := rc.Image
	if image == "" {
		image = r.cfg.DefaultImage
	}
	r.ensureImage(ctx, image)
	var scanImage string
	if rc.Scan != nil {
		scanImage = rc.Scan.Image
		r.ensureImage(ctx, scanImage)
	}
	var mounts []cacheMount
	if ctx.Err() == nil {
		mounts = r.prepareCache(ctx, ref, image, dir, r.resolveCache(rc, dir), canPrime)
	}

	// Buffer per-step output into labeled blocks only when steps can actually
	// overlap; a single serial step keeps today's raw live streaming.
	parallel := r.cfg.CheckConcurrency > 1 && total > 1

	// Use each effective --cpus cap as the scheduling weight. Uncapped
	// containers cost one scheduling slot and share the available CPUs.
	units := make([]unit, 0, total)
	for _, ck := range rc.Checks {
		ck := ck
		units = append(units, unit{
			sctx: "ci/" + ck.Name,
			cost: Check{CPUs: r.effectiveCPUs(ck)}.cpuCost(),
			run: func(c context.Context) (bool, string) {
				return r.runCheck(c, image, dir, ck, mounts, parallel)
			},
		})
	}
	if rc.Scan != nil {
		sc := rc.Scan
		units = append(units, unit{
			sctx: "ci/trivy",
			cost: Check{CPUs: r.cfg.CheckCPUs}.cpuCost(),
			run: func(c context.Context) (bool, string) {
				return r.runScan(c, scanImage, dir, r.scanVolume(ref, sc.CacheVolume, canPrime), sc, parallel)
			},
		})
	}

	failed, done := r.runUnits(ctx, ref, sha, units, r.cfg.CheckConcurrency, r.cfg.CheckCPUBudget)

	allCompleted := true
	for _, c := range done {
		if !c {
			allCompleted = false
			break
		}
	}

	// Short-circuited by a newer commit before finishing: terminalize every
	// context runUnits left unresolved so none lingers `pending` on this
	// superseded SHA. Completed units keep their real results. The caller
	// resolves the matching ci rollup.
	var se *supersededError
	if !allCompleted && errors.As(context.Cause(ctx), &se) {
		// Bound the whole batch, even for a repo with many checks. Failed
		// terminal posts go to the outbox for delivery on the next poll.
		reportCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		for i, u := range units {
			if !done[i] {
				r.setStatus(reportCtx, ref, sha, StateError, u.sctx, se.Error())
			}
		}
		return false, false
	}
	if !allCompleted && ctx.Err() != nil {
		return false, false // engine shutdown — leave unresolved contexts pending; the commit re-runs on restart
	}

	if failed == 0 {
		r.setStatus(ctx, ref, sha, StateSuccess, "ci", fmt.Sprintf("all %d checks passed", total))
		return true, true
	}
	r.setStatus(ctx, ref, sha, StateFailure, "ci", fmt.Sprintf("%d of %d checks failed", failed, total))
	return false, true
}

// Reserve a distinct code for findings. A scanner or database failure can also exit 1.
const scanFindingsExit = 42

// runScan runs the configured trivy filesystem scan against the copied-in
// checkout and returns (passed, one-line description). It mirrors runCheck but
// uses Trivy's entrypoint with argv and a dedicated cache volume.
func (r *Runner) runScan(ctx context.Context, image, dir, volume string, sc *Scan, parallel bool) (ok bool, desc string) {
	var live io.Writer = os.Stdout
	if parallel {
		blk := &blockBuffer{max: 2 << 20}
		live = blk
		defer func() { blk.flush(os.Stdout, "ci/trivy — "+desc) }()
	}

	timeout := r.cfg.DefaultTimeout
	if sc.Timeout > 0 {
		timeout = time.Duration(sc.Timeout) * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()

	target := "/repo"
	if p := strings.TrimSpace(sc.Path); p != "" && p != "." {
		target = "/repo/" + strings.TrimPrefix(p, "/")
	}
	ignoreUnfixed := sc.IgnoreUnfixed == nil || *sc.IgnoreUnfixed
	// trivy --cache-dir and --quiet are global, so they precede the subcommand.
	// --quiet silences trivy's INFO logger (stderr); the findings report still
	// prints to stdout, so it's streamed to the engine logs for the operator.
	args := []string{"--cache-dir", "/trivy-cache", "--quiet",
		"fs", "--scanners", sc.Scanners, "--severity", sc.Severity,
		"--exit-code", strconv.Itoa(scanFindingsExit), "--no-progress"}
	if ignoreUnfixed {
		args = append(args, "--ignore-unfixed")
	}
	args = append(args, target)

	cid, err := r.dockerCreateScan(cctx, image, volume, args, r.cfg.CheckCPUs, r.cfg.CheckMemory)
	if err != nil {
		return false, r.setupError(cctx, timeout, "scan container create", err)
	}
	defer r.dockerRemove(cid)

	if err := r.dockerCopyIn(cctx, dir, cid); err != nil {
		return false, r.setupError(cctx, timeout, "copy sources", err)
	}

	_, _, startErr := r.dockerStart(cctx, cid, live) // streams trivy's report to the logs; blocks until exit
	if cctx.Err() == context.DeadlineExceeded {
		return false, fmt.Sprintf("timed out after %s", timeout)
	}
	if ctx.Err() != nil {
		return false, "cancelled"
	}
	code, err := r.dockerOutcome(cctx, cid, startErr)
	if cctx.Err() == context.DeadlineExceeded {
		return false, fmt.Sprintf("timed out after %s", timeout)
	}
	if ctx.Err() != nil {
		return false, "cancelled"
	}
	if err != nil {
		return false, "could not determine result: " + oneLine(err.Error())
	}
	return scanResult(code, sc.Severity, time.Since(start).Round(time.Second))
}

// Both findings and scanner failures block the gate. Keep full reports in
// the log and identify operational failures separately on GitHub.
func scanResult(exitCode int, severity string, dur time.Duration) (bool, string) {
	switch exitCode {
	case 0:
		return true, "no findings in " + dur.String()
	case scanFindingsExit:
		return false, "trivy found issues at " + severity + " — see ci/trivy logs"
	default:
		return false, fmt.Sprintf("trivy scan failed (exit %d) — see ci/trivy logs", exitCode)
	}
}

// maybePromote only runs after a green watched-branch run. A permanent
// refusal is a reported ci/promote error. A transient failure leaves the
// commit eligible to run again if it's still the branch tip on the next poll.
func (r *Runner) maybePromote(ctx context.Context, ref Ref, sha, dir string) (superseded bool, err error) {
	rc, err := r.readRepoConfig(dir)
	if err != nil {
		return false, err
	}
	if rc.Promote == nil || rc.Promote.Branch == ref.Branch {
		return false, nil
	}
	target := rc.Promote.Branch
	r.setStatus(ctx, ref, sha, StatePending, "ci/promote", "promoting to "+target)
	for attempt := 1; attempt <= 3; attempt++ {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if r.cfg.ShortCircuit {
			// A push can land after the last watcher tick or during retries.
			tip, lookupErr := r.gitLsRemote(ctx, ref)
			if lookupErr != nil {
				err = fmt.Errorf("recheck source branch: %w", lookupErr)
				break
			}
			if tip != sha {
				r.setStatus(ctx, ref, sha, StateError, "ci/promote", "superseded by "+short(tip))
				return true, nil
			}
		}
		// Let an in-flight ref update finish even on shutdown.
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		err = r.gh.FastForwardRef(pctx, ref, target, sha)
		cancel()
		if err == nil {
			log.Printf("[%s] promoted %s → %s", ref, short(sha), target)
			r.setStatus(ctx, ref, sha, StateSuccess, "ci/promote", "fast-forwarded "+target+" to "+short(sha))
			return false, nil
		}
		wait, ok := retryable(err)
		if attempt == 3 || !ok || wait > 10*time.Second {
			break
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(max(2*time.Second, wait)):
		}
	}
	log.Printf("[%s] %s: promote to %s failed: %v", ref, short(sha), target, err)
	r.setStatus(ctx, ref, sha, StateError, "ci/promote", "fast-forward "+target+" failed: "+oneLine(err.Error()))
	if _, transient := retryable(err); transient {
		return false, err
	}
	return false, nil
}

// Include creation and upload time in each check's timeout.
func (r *Runner) setupError(ctx context.Context, timeout time.Duration, phase string, err error) string {
	if ctx.Err() == context.DeadlineExceeded {
		return fmt.Sprintf("timed out after %s during %s", timeout, phase)
	}
	return phase + " failed: " + oneLine(scrub(err.Error(), r.secrets...))
}

// runCheck runs one check in a fresh container built from `image`, with the
// checkout copied to /repo and any golden caches copied in. Returns (passed,
// one-line description). When parallel, the check's live output is buffered and
// flushed as one labeled block so concurrent checks don't interleave; a serial
// check streams raw to stdout as before.
func (r *Runner) runCheck(ctx context.Context, image, dir string, ck Check, mounts []cacheMount, parallel bool) (ok bool, desc string) {
	var live io.Writer = os.Stdout
	if parallel {
		blk := &blockBuffer{max: 2 << 20}
		live = blk
		defer func() { blk.flush(os.Stdout, "ci/"+ck.Name+" — "+desc) }()
	}

	timeout := r.cfg.DefaultTimeout
	if ck.Timeout > 0 {
		timeout = time.Duration(ck.Timeout) * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()

	env := ck.Env
	if _, set := env["POLL_CI_TOOLS"]; !set && r.cfg.CheckTools != "" {
		env = map[string]string{"POLL_CI_TOOLS": r.cfg.CheckTools}
		maps.Copy(env, ck.Env)
	}
	cid, err := r.dockerCreate(cctx, image, ck.Run, r.effectiveCPUs(ck), r.effectiveMemory(ck), env)
	if err != nil {
		return false, r.setupError(cctx, timeout, "container create", err)
	}
	defer r.dockerRemove(cid)

	if err := r.dockerCopyIn(cctx, dir, cid); err != nil {
		return false, r.setupError(cctx, timeout, "copy sources", err)
	}
	// Each check gets its own private copy of the clean golden cache — never
	// written back, so it can't be poisoned. Best-effort: a failure runs colder.
	for _, m := range mounts {
		if err := r.dockerCopyDirIn(cctx, m.hostDir, cid, m.containerPath); err != nil {
			log.Printf("cache: copy %s into %s failed (continuing): %v", m.containerPath, ck.Name, oneLine(err.Error()))
		}
	}

	stdout, stderr, startErr := r.dockerStart(cctx, cid, live)
	if cctx.Err() == context.DeadlineExceeded {
		return false, fmt.Sprintf("timed out after %s", timeout)
	}
	if ctx.Err() != nil {
		return false, "cancelled"
	}

	code, err := r.dockerOutcome(cctx, cid, startErr)
	if cctx.Err() == context.DeadlineExceeded {
		return false, fmt.Sprintf("timed out after %s", timeout)
	}
	if ctx.Err() != nil {
		return false, "cancelled"
	}
	if err != nil {
		return false, "could not determine result: " + oneLine(err.Error())
	}
	dur := time.Since(start).Round(time.Second)
	if code == 0 {
		return true, "passed in " + dur.String()
	}
	// Prefer the last stderr line (where tools usually print the real error),
	// falling back to stdout.
	last := lastLine(stderr)
	if last == "" {
		last = lastLine(stdout)
	}
	if last == "" {
		last = "no output"
	}
	return false, fmt.Sprintf("exit %d: %s", code, last)
}

func (r *Runner) readRepoConfig(dir string) (*RepoConfig, error) {
	for _, name := range []string{".poll-ci.yml", ".poll-ci.yaml"} {
		rc, err := loadRepoConfig(filepath.Join(dir, name))
		if !os.IsNotExist(err) {
			return rc, err
		}
	}
	return nil, fmt.Errorf("no .poll-ci.yml at repo root")
}

// setStatus records an actual run transition locally, then reports to GitHub.
// Reconciliation and skipped commits bypass the live display.
func (r *Runner) setStatus(ctx context.Context, ref Ref, sha, state, sctx, desc string) {
	local := state
	if state == StateError && strings.HasPrefix(desc, "superseded by ") {
		local = "interrupted"
	}
	r.recordStatus(ref, sha, local, sctx)
	r.postStatus(ctx, ref, sha, state, sctx, desc)
}

func (r *Runner) postStatus(ctx context.Context, ref Ref, sha, state, sctx, desc string) {
	d := delivery{Repo: ref.Repo(), SHA: sha, State: state, Context: sctx, Description: truncate(scrub(oneLine(desc), r.secrets...), 140)}
	pctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		err = r.gh.SetStatus(pctx, ref, sha, state, sctx, d.Description)
		if err == nil || attempt == 3 || pctx.Err() != nil {
			break
		}
		wait, ok := retryable(err)
		// Respect the full server cooldown. Longer waits belong in the
		// outbox so other work and shutdown can proceed.
		if !ok || wait > 10*time.Second {
			break
		}
		wait = max(wait, time.Duration(attempt)*2*time.Second)
		log.Printf("[%s] %s: status %s=%s attempt %d failed (retrying in %s): %v", ref, short(sha), sctx, state, attempt, wait, err)
		select {
		case <-pctx.Done():
			r.finishDelivery(ref, d, err)
			return
		case <-time.After(wait):
		}
	}
	r.finishDelivery(ref, d, err)
}

func (r *Runner) finishDelivery(ref Ref, d delivery, err error) {
	if err != nil {
		log.Printf("[%s] %s: status %s=%s failed: %v", ref, short(d.SHA), d.Context, d.State, err)
		r.recordProblem(ref, "reporting")
		wait, transient := retryable(err)
		if !transient {
			wait = time.Hour // operator intervention, e.g. a token permission change
		}
		d.RetryAt = time.Now().Add(max(wait, r.cfg.PollInterval)).Unix()
	}
	if r.store != nil { // --once deliberately has no persistent state
		if err := r.store.updateDelivery(d, err != nil); err != nil {
			log.Printf("[%s] status outbox: %v", ref, err)
			r.recordProblem(ref, "state")
		}
	}
}

// retryDeliveries runs before the next sweep. Bound recovery work so an API
// outage doesn't prevent checking branches. Never send to a removed repo.
func (r *Runner) retryDeliveries(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	due := r.store.dueDeliveries(time.Now().Unix())
	for _, d := range due[:min(len(due), 20)] {
		if ctx.Err() != nil {
			return
		}
		var ref Ref
		for _, candidate := range r.cfg.Refs {
			if candidate.Repo() == d.Repo {
				ref = candidate
				break
			}
		}
		if ref.Owner == "" {
			if err := r.store.updateDelivery(d, false); err != nil {
				log.Printf("status outbox: %v", err)
			}
			continue
		}
		err := r.gh.SetStatus(ctx, ref, d.SHA, d.State, d.Context, d.Description)
		r.finishDelivery(ref, d, err)
	}
}

// --- Docker helpers (sibling containers via the host socket) ----------------

// ensureImage pulls the image if it isn't already present, so the per-check
// timeout never includes a first-time pull. With IMAGE_REFRESH_HOURS set, a
// present image is also re-pulled once the window lapses — otherwise a
// `:latest` tag stays frozen at whatever the first pull happened to fetch.
func (r *Runner) ensureImage(ctx context.Context, image string) {
	if ctx.Err() != nil {
		return
	}
	ictx, stop := context.WithTimeout(ctx, 30*time.Second)
	present := command(ictx, r.cfg.DockerBin, "image", "inspect", "--", image).Run() == nil
	stop()
	if ctx.Err() != nil {
		return
	}
	r.pullMu.Lock()
	need := needsPull(present, r.pulled[image], r.cfg.ImageRefresh)
	if need {
		r.pulled[image] = time.Now() // record the attempt; a failure falls through to create
	}
	r.pullMu.Unlock()
	if !need {
		return
	}
	log.Printf("pulling image %s", image)
	// Bound the pull so a hung registry can't stall the whole poll loop.
	pctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	cmd := command(pctx, r.cfg.DockerBin, "pull", "--", image)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	switch err := cmd.Run(); {
	case err != nil && present:
		log.Printf("refresh pull %s failed (keeping cached image): %v", image, err)
	case err != nil:
		log.Printf("pull %s failed (will let create surface it): %v", image, err)
	}
}

// needsPull decides whether ensureImage should pull: always when the image is
// absent; when present, only if a refresh window is configured and has lapsed
// since the last attempt.
func needsPull(present bool, last time.Time, refresh time.Duration) bool {
	if !present {
		return true
	}
	if refresh <= 0 {
		return false
	}
	return time.Since(last) >= refresh
}

// dockerCreate creates (but does not start) a container that runs the check,
// with the given per-container cpus/memory caps.
func (r *Runner) dockerCreate(ctx context.Context, image, run, cpus, memory string, env map[string]string) (string, error) {
	args := r.labelArgs()
	args = append(args, r.limitArgs(cpus, memory)...)
	// Always pass NAME=value, even for an empty string. A bare NAME would
	// copy a variable (possibly GITHUB_TOKEN) from the watcher into a check.
	for _, key := range slices.Sorted(maps.Keys(env)) {
		args = append(args, "--env", key+"="+env[key])
	}
	args = append(args, "-w", "/repo", "--", image, "sh", "-ec", run)
	return r.createContainer(ctx, args)
}

// labelArgs tags check containers: the generic poll-ci label plus an
// instance-scoped one the startup orphan sweep filters on.
func (r *Runner) labelArgs() []string {
	return []string{"--label", "poll-ci", "--label", "poll-ci.instance=" + r.instance}
}

// limitArgs returns the resource-limit flags for a check/scan container: the
// resolved per-container cpus/memory (from per-check hints or the CHECK_*
// globals) plus the global CHECK_PIDS. Empty values mean no limit.
func (r *Runner) limitArgs(cpus, memory string) []string {
	var args []string
	if memory != "" {
		args = append(args, "--memory", memory)
	}
	if cpus != "" {
		args = append(args, "--cpus", cpus)
	}
	if v := r.cfg.CheckPids; v != "" {
		args = append(args, "--pids-limit", v)
	}
	return args
}

// effectiveCPUs is a check's docker --cpus cap: its cpus: hint, else the global
// CHECK_CPUS, else unset. By default a parallel check is NOT pinned to a single
// core — CHECK_CONCURRENCY bounds how many run at once and the OS shares the host
// CPUs, so a CPU-heavy check (go test, a bundler) still uses several cores. A
// cpus: hint (which also becomes the check's scheduler cost) is how you cap a
// specific check and reserve its slice of CHECK_CPU_BUDGET.
func (r *Runner) effectiveCPUs(ck Check) string {
	if ck.CPUs != "" {
		return ck.CPUs
	}
	return r.cfg.CheckCPUs
}

// effectiveMemory is a check's docker --memory value: its memory: hint, else the
// global CHECK_MEMORY.
func (r *Runner) effectiveMemory(ck Check) string {
	if ck.Memory != "" {
		return ck.Memory
	}
	return r.cfg.CheckMemory
}

// sweepOrphans removes containers and checkout dirs left behind by a previous
// process that died between create and its deferred cleanup (kill -9, OOM).
// Run on startup and after failed cleanup, always between sweeps while no
// worker is active. Restrict both the label and checkout prefix to this instance.
func (r *Runner) sweepOrphans(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, _, err := r.dockerRun(ctx, "ps", "-aq", "--filter", "label=poll-ci.instance="+r.instance)
	if err == nil {
		for _, cid := range strings.Fields(out) {
			if ctx.Err() != nil {
				r.cleanupNeeded.Store(true)
				break
			}
			log.Printf("removing orphaned check container %s", cid)
			r.dockerRemove(cid)
		}
	} else {
		log.Printf("could not list orphaned containers: %v", err)
		r.cleanupNeeded.Store(true)
	}
	entries, err := os.ReadDir(r.cfg.WorkDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "co-"+r.instance+"-") {
			p := filepath.Join(r.cfg.WorkDir, e.Name())
			log.Printf("removing stale checkout %s", p)
			os.RemoveAll(p)
		}
	}
}

// The repo supplies a cache key, never a literal host volume name. Scope the
// writable database to this instance and watched branch. PRs and one-off runs
// receive anonymous volumes that docker rm -v removes with their containers.
func (r *Runner) scanVolume(ref Ref, key string, branchRun bool) string {
	if !branchRun {
		return ""
	}
	return "poll-ci-trivy-" + cacheKey(r.instance+"\x00"+ref.String(), key)
}

// dockerCreateScan uses the image entrypoint with argv, without a shell.
func (r *Runner) dockerCreateScan(ctx context.Context, image, cacheVolume string, trivyArgs []string, cpus, memory string) (string, error) {
	args := r.labelArgs()
	args = append(args, r.limitArgs(cpus, memory)...)
	mount := "/trivy-cache"
	if cacheVolume != "" {
		mount = cacheVolume + ":" + mount
	}
	args = append(args, "-w", "/repo", "-v", mount, "--", image)
	args = append(args, trivyArgs...)
	return r.createContainer(ctx, args)
}

func (r *Runner) createContainer(ctx context.Context, args []string) (string, error) {
	// A cancelled create may have already allocated a container before
	// returning its ID to the CLI. Give it an unambiguous cleanup handle.
	name := "poll-ci-" + newID()
	args = append([]string{"create", "--name", name}, args...)
	out, errb, err := r.dockerRun(ctx, args...)
	if err != nil {
		if ctx.Err() != nil {
			r.dockerRemove(name)
			r.cleanupNeeded.Store(true)
		}
		return "", fmt.Errorf("%v: %s", err, oneLine(errb))
	}
	if strings.TrimSpace(out) == "" {
		r.dockerRemove(name)
		return "", fmt.Errorf("docker create returned no container ID")
	}
	return strings.TrimSpace(out), nil
}

// dockerCopyIn streams the checkout into the container at /repo via `docker cp`.
func (r *Runner) dockerCopyIn(ctx context.Context, dir, cid string) error {
	return r.dockerCopyDirIn(ctx, dir, cid, "/repo")
}

// dockerStart starts + attaches the container, streaming output live to stdout
// while keeping the tail of each stream separately for the status description.
// startErr is the CLI's own error: a non-zero check exit also surfaces here, so
// it is only meaningful when the container never left the created state.
// live is where the container's output is streamed: os.Stdout for a serial step
// (raw, as before) or a blockBuffer for a parallel step (flushed as one labeled
// block by the caller). The 64 KiB tails are kept separately for the status
// description regardless.
func (r *Runner) dockerStart(ctx context.Context, cid string, live io.Writer) (stdout, stderr string, startErr error) {
	so := &tailBuffer{max: 64 << 10}
	se := &tailBuffer{max: 64 << 10}
	cmd := command(ctx, r.cfg.DockerBin, "start", "-a", cid)
	cmd.Stdout = io.MultiWriter(so, live)
	cmd.Stderr = io.MultiWriter(se, live)
	startErr = cmd.Run() // the real outcome comes from dockerOutcome
	return so.String(), se.String(), startErr
}

// dockerOutcome determines a finished check's exit code robustly. `docker start
// -a` returning is no guarantee the container exited: the attach stream can
// break while the check is still running, and a RUNNING container's inspect
// reports ExitCode 0 — which a naive read would score as a pass (and promote
// untested code). So: inspect the state; trust the code only once the container
// actually exited; if it is still running, block on `docker wait` under the
// check's remaining timeout; and if it never started, fail with the CLI error.
func (r *Runner) dockerOutcome(ctx context.Context, cid string, startErr error) (int, error) {
	ictx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, _, err := r.dockerRun(ictx, "inspect", "-f", "{{.State.Status}} {{.State.ExitCode}}", cid)
	if err != nil {
		return -1, fmt.Errorf("inspect: %v", err)
	}
	status, code, err := parseContainerState(out)
	if err != nil {
		return -1, err
	}
	switch status {
	case "exited":
		return code, nil
	case "created":
		return -1, fmt.Errorf("container never started: %v", startErr)
	case "running", "paused", "restarting":
		// Keep waiting under the check's original deadline.
	default:
		return -1, fmt.Errorf("unexpected container state %q", status)
	}
	// Still running — the attach broke under us. Wait out the real exit under
	// ctx (the per-check timeout); the caller maps ctx expiry to its timeout path.
	wout, werr, err := r.dockerRun(ctx, "wait", cid)
	if err != nil {
		return -1, fmt.Errorf("wait: %v: %s", err, oneLine(werr))
	}
	n, err := strconv.Atoi(strings.TrimSpace(wout))
	if err != nil {
		return -1, fmt.Errorf("wait: unexpected output %q", strings.TrimSpace(wout))
	}
	return n, nil
}

// parseContainerState parses `docker inspect -f "{{.State.Status}} {{.State.ExitCode}}"`.
func parseContainerState(s string) (status string, code int, err error) {
	fields := strings.Fields(s)
	if len(fields) != 2 {
		return "", 0, fmt.Errorf("unexpected inspect output %q", strings.TrimSpace(s))
	}
	code, err = strconv.Atoi(fields[1])
	if err != nil {
		return "", 0, fmt.Errorf("unexpected inspect output %q", strings.TrimSpace(s))
	}
	return fields[0], code, nil
}

// dockerRemove force-removes the container (kills it if still running).
func (r *Runner) dockerRemove(cid string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// -v removes anonymous image volumes. Named volumes (e.g. Trivy) survive.
	if err := command(ctx, r.cfg.DockerBin, "rm", "-f", "-v", cid).Run(); err != nil {
		log.Printf("removing check container %s: %v", cid, err)
		r.cleanupNeeded.Store(true)
	}
}

// Git starts transport helpers which can keep pipes open long after the
// parent is killed. Give each CLI its own process group and bound pipe waits.
func command(ctx context.Context, bin string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

func (r *Runner) dockerRun(ctx context.Context, args ...string) (stdout, stderr string, err error) {
	cmd := command(ctx, r.cfg.DockerBin, args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	return out.String(), errb.String(), err
}

// --- Git helpers (outbound only) --------------------------------------------

func (r *Runner) repoURL(ref Ref) string {
	return fmt.Sprintf("https://%s/%s/%s.git", r.cfg.GitHost, ref.Owner, ref.Name)
}

// gitLsRemote returns the HEAD SHA of the watched branch.
func (r *Runner) gitLsRemote(ctx context.Context, ref Ref) (string, error) {
	return r.gitLsRemoteRef(ctx, ref, "refs/heads/"+ref.Branch)
}

// gitLsRemoteRef returns the SHA an arbitrary refspec points at — branch heads
// (refs/heads/x) and PR heads (refs/pull/N/head, which GitHub advertises).
func (r *Runner) gitLsRemoteRef(ctx context.Context, ref Ref, refspec string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, err := r.git(ctx, "", "ls-remote", r.repoURL(ref), refspec)
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == refspec && validSHA(fields[0]) {
			return fields[0], nil
		}
	}
	return "", fmt.Errorf("ref %q not found", refspec)
}

// cloneBranch shallow-clones the branch tip and returns its directory and SHA.
func (r *Runner) cloneBranch(ctx context.Context, ref Ref) (dir, sha string, err error) {
	dir, err = os.MkdirTemp(r.cfg.WorkDir, "co-"+r.instance+"-")
	if err != nil {
		return "", "", err
	}
	args := []string{"clone", "--depth", "1", "--single-branch", "--branch", ref.Branch, r.repoURL(ref), dir}
	if _, err = r.git(ctx, "", args...); err != nil {
		os.RemoveAll(dir)
		return "", "", err
	}
	// --branch also accepts tags. Require a branch so a deleted branch can
	// never silently fall back to promoting a same-named tag.
	sha, err = r.git(ctx, dir, "rev-parse", "--verify", "refs/heads/"+ref.Branch)
	if err == nil && !validSHA(sha) {
		err = fmt.Errorf("git returned an invalid branch SHA")
	}
	if err != nil {
		os.RemoveAll(dir)
		return "", "", err
	}
	return dir, sha, nil
}

// cloneCommit fetches a specific commit (branch head, PR head, or arbitrary SHA).
func (r *Runner) cloneCommit(ctx context.Context, ref Ref, sha string) (string, error) {
	if !validSHA(sha) {
		return "", fmt.Errorf("expected a full commit SHA")
	}
	dir, err := os.MkdirTemp(r.cfg.WorkDir, "co-"+r.instance+"-")
	if err != nil {
		return "", err
	}
	steps := [][]string{
		{"init", "-q", dir},
		{"-C", dir, "fetch", "--depth", "1", r.repoURL(ref), sha},
		{"-C", dir, "checkout", "-q", "FETCH_HEAD"},
	}
	for _, s := range steps {
		if _, err := r.git(ctx, "", s...); err != nil {
			os.RemoveAll(dir)
			return "", err
		}
	}
	head, err := r.git(ctx, dir, "rev-parse", "--verify", "HEAD")
	if err != nil || !strings.EqualFold(head, sha) {
		os.RemoveAll(dir)
		if err != nil {
			return "", err
		}
		return "", fmt.Errorf("checked-out commit differs from requested SHA")
	}
	return dir, nil
}

// git runs a git command, scrubbing the token from any error output. The auth
// header rides in via GIT_CONFIG_* environment variables (equivalent to -c but
// invisible in process listings — argv is world-readable via ps for the life of
// every clone). It applies per-invocation only and is never persisted into the
// clone's .git/config, which we later tar into the check container.
// GIT_CONFIG_COUNT needs git >= 2.31 (2021).
func (r *Runner) git(ctx context.Context, workdir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	cmd := command(ctx, "git", args...)
	if workdir != "" {
		cmd.Dir = workdir
	}
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0", // never hang on a credential prompt
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.extraHeader",
		"GIT_CONFIG_VALUE_0=AUTHORIZATION: basic "+r.authB64,
	)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%v: %s", err, scrub(oneLine(errb.String()), r.secrets...))
	}
	return strings.TrimSpace(out.String()), nil
}
