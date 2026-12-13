// Command poll-ci is a dead-simple, single-container CI for GitHub. It watches
// one or more repositories by polling (outbound only — no webhooks, no inbound
// ports), runs each repo's .poll-ci.yml checks in Docker, and reports results
// as native GitHub commit statuses. One process, one container, no database.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func main() {
	log.SetFlags(log.LstdFlags)
	log.SetOutput(os.Stderr)
	if err := run(os.Args[1:], os.Stdout); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		log.Print(err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("poll-ci", flag.ContinueOnError)
	once := flags.String("once", "", "process a single full commit SHA and exit")
	showVer := flags.Bool("version", false, "print version and exit")
	validate := flags.String("validate", "", "validate a repository check file without Docker or credentials")
	checkConfig := flags.Bool("check-config", false, "validate watcher environment and repository list without polling")
	status := flags.Bool("status", false, "show watcher activity and recent checks")
	jsonStatus := flags.Bool("status-json", false, "print the same activity metadata as JSON")
	dashboard := flags.Bool("dashboard", false, "write a self-contained HTML activity report to stdout")
	health := flags.Bool("health", false, "check watcher liveness without connecting to GitHub")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "Usage: poll-ci [option]\n\nWith no options, watch branches from REPO or REPOS_FILE.\n\nOptions:")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || flags.NFlag() > 1 {
		return errors.New("expected one mode and no extra arguments (try --help)")
	}
	switch {
	case *showVer:
		_, err := fmt.Fprintln(out, "poll-ci", version)
		return err
	case *validate != "":
		rc, err := loadRepoConfig(*validate)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "Valid %s · %d checks", *validate, len(rc.Checks))
		if rc.Scan != nil {
			fmt.Fprint(out, " · Trivy")
		}
		if rc.Promote != nil {
			fmt.Fprint(out, " · promote to ", rc.Promote.Branch)
		}
		fmt.Fprintln(out)
		return nil
	case *status || *jsonStatus || *health || *dashboard:
		s, err := inspectWatcher(defaultStatePath())
		if err != nil {
			return err
		}
		switch {
		case *jsonStatus:
			return json.NewEncoder(out).Encode(s)
		case *dashboard:
			return renderDashboard(out, s)
		case *health:
			switch s.Phase {
			case "polling", "waiting", "starting":
				_, err := fmt.Fprintln(out, "poll-ci", s.Phase)
				return err
			default:
				return fmt.Errorf("watcher is %q", s.Phase)
			}
		default:
			return renderStatus(out, s)
		}
	case *once != "":
		if !validSHA(*once) {
			return errors.New("--once requires a full commit SHA")
		}
	case !*checkConfig && flags.NFlag() != 0:
		return errors.New("empty or disabled mode (try --help)")
	}

	cfg, err := LoadRunnerConfig()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if *checkConfig {
		_, err := fmt.Fprintf(out, "Valid watcher configuration · %d refs · poll every %s\n", len(cfg.Refs), cfg.PollInterval)
		return err
	}

	gh := NewGitHub(cfg.Token, cfg.APIBase)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *once != "" {
		if len(cfg.Refs) != 1 {
			return errors.New("--once needs exactly one configured repo")
		}
		runner := NewRunner(cfg, gh, nil)
		if !runner.RunOnce(ctx, cfg.Refs[0], strings.ToLower(*once)) {
			return errors.New("single run failed")
		}
		return nil
	}

	lock, id, err := lockState(cfg.StateFile)
	if err != nil {
		return fmt.Errorf("state lock: %w", err)
	}
	defer lock.Close()
	store, err := LoadStore(cfg.StateFile)
	if err != nil {
		return fmt.Errorf("state: %w", err)
	}
	runner := NewRunner(cfg, gh, store)
	runner.instance = id
	runner.monitor, err = startMonitor(cfg, store)
	if err != nil {
		return fmt.Errorf("activity snapshot: %w", err)
	}
	defer runner.monitor.close()

	log.Printf("poll-ci %s starting; interval %s; work dir %s", version, cfg.PollInterval, cfg.WorkDir)
	for _, ref := range cfg.Refs {
		log.Printf("watching %s", ref)
	}
	if cfg.PollPRs {
		log.Printf("also polling open same-repo PR heads")
	}
	if cfg.CheckConcurrency > 1 {
		log.Printf("checks run up to %d at a time (CHECK_CONCURRENCY); CPU budget %g (CHECK_CPU_BUDGET)", cfg.CheckConcurrency, cfg.CheckCPUBudget)
		if cfg.CheckMemory == "" {
			log.Printf("note: set CHECK_MEMORY (or per-check memory:) to bound RAM — parallel checks can OOM-kill (exit 137), which looks like a test failure")
		}
	}
	if cfg.CacheEnabled {
		log.Printf("dependency caching enabled (CACHE=true)")
	}

	// Clean up after any previous process that died mid-run: stale containers
	// and checkouts first, then statuses it left pending on GitHub.
	runner.sweepOrphans(ctx)

	// Poll loop: sweep all refs, then wait POLL_INTERVAL (or exit on signal).
	for {
		runner.monitor.phase("polling")
		runner.PollOnce(ctx)
		runner.monitor.phase("waiting")
		select {
		case <-ctx.Done():
			log.Printf("shutting down")
			return nil
		case <-time.After(cfg.PollInterval):
		}
	}
}
