package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"sync"
	"time"
)

// The monitor holds only display metadata. Its snapshot can be deleted
// without affecting whether a commit runs, reports or promotes.
type snapshot struct {
	Version     string      `json:"version"`
	Started     int64       `json:"started"`
	Updated     int64       `json:"updated"`
	Interval    int64       `json:"interval"`
	Workers     int         `json:"workers"`
	Undelivered int         `json:"undelivered"`
	Phase       string      `json:"phase"`
	Refs        []refStatus `json:"refs"`
	Runs        []runStatus `json:"runs"`
}

type refStatus struct {
	Ref     string `json:"ref"`
	SHA     string `json:"sha"`
	Polled  int64  `json:"polled"`
	Problem string `json:"problem,omitempty"`
}

type runStatus struct {
	Ref     string        `json:"ref"`
	SHA     string        `json:"sha"`
	PR      int           `json:"pr,omitempty"`
	State   string        `json:"state"`
	Started int64         `json:"started"`
	Ended   int64         `json:"ended,omitempty"`
	Checks  []checkStatus `json:"checks"`
}

type checkStatus struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Started int64  `json:"started,omitempty"`
	Ended   int64  `json:"ended,omitempty"`
}

const (
	historyLimit      = 40
	heartbeatInterval = 15 * time.Second
)

type monitor struct {
	mu      sync.Mutex
	view    snapshot
	store   *Store
	path    string
	dirty   chan struct{}
	done    chan struct{}
	stopped chan struct{}
}

func readSnapshot(path string) (snapshot, error) {
	var s snapshot
	data, err := os.ReadFile(path + ".status")
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return s, err
	}
	if s.Updated <= 0 || s.Started <= 0 || len(s.Refs) == 0 || s.Runs == nil {
		return s, errors.New("invalid watcher snapshot")
	}
	for _, run := range s.Runs {
		if run.Checks == nil {
			return s, errors.New("invalid check history")
		}
	}
	return s, nil
}

// startMonitor carries recent runs across restarts, excluding repositories
// removed from the configuration. A previous process cannot still be running
// once we own its exclusive state lock.
func startMonitor(cfg *RunnerConfig, store *Store) (*monitor, error) {
	s := snapshot{
		Version: version, Started: time.Now().UnixMilli(), Phase: "starting",
		Interval: int64(cfg.PollInterval / time.Second), Workers: cfg.CheckConcurrency,
		Runs: []runStatus{},
	}
	watched := make(map[string]bool, len(cfg.Refs))
	for _, ref := range cfg.Refs {
		s.Refs = append(s.Refs, refStatus{Ref: ref.String()})
		watched[ref.String()] = true
	}
	prev, err := readSnapshot(cfg.StateFile)
	if err == nil {
		prev.interrupt()
		for _, run := range prev.Runs {
			if watched[run.Ref] && len(s.Runs) < historyLimit {
				s.Runs = append(s.Runs, run)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		log.Printf("discarding unreadable activity history: %v", err)
	}
	m := &monitor{view: s, store: store, path: cfg.StateFile, dirty: make(chan struct{}, 1), done: make(chan struct{}), stopped: make(chan struct{})}
	if err := m.flush(false); err != nil {
		return nil, err
	}
	go m.publish()
	return m, nil
}

func (s *snapshot) interrupt() {
	for i := range s.Runs {
		r := &s.Runs[i]
		if r.State == StatePending {
			r.State = "interrupted"
			r.Ended = s.Updated
		}
		for j := range r.Checks {
			c := &r.Checks[j]
			if c.State == "running" || c.State == "queued" {
				c.State = "interrupted"
				c.Ended = s.Updated
			}
		}
	}
}

func (m *monitor) flush(stopping bool) error {
	undelivered := m.store.pendingCount()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.view.Updated = time.Now().UnixMilli()
	m.view.Undelivered = undelivered
	if stopping {
		m.view.Phase = "stopped"
		m.view.interrupt()
	}
	return writeJSONFile(m.path+".status", &m.view)
}

// Coalesce bursts of check transitions. Keep publishing during a long check
// and even while the poll loop sleeps between sweeps.
func (m *monitor) publish() {
	defer close(m.stopped)
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	for {
		stop := false
		select {
		case <-m.done:
			stop = true
		case <-ticker.C:
		case <-m.dirty:
			time.Sleep(100 * time.Millisecond)
		}
		if err := m.flush(stop); err != nil {
			log.Printf("activity snapshot: %v", err)
		}
		if stop {
			return
		}
	}
}

func (m *monitor) close() {
	close(m.done)
	<-m.stopped
}

func (m *monitor) update(fn func(*snapshot)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	fn(&m.view)
	m.mu.Unlock()
	select {
	case m.dirty <- struct{}{}:
	default:
	}
}

func (m *monitor) phase(phase string) {
	m.update(func(s *snapshot) {
		s.Phase = phase
		if phase == "polling" {
			for i := range s.Refs {
				s.Refs[i].Problem = ""
			}
		}
	})
}

func (r *Runner) recordPoll(ref Ref, sha string, err error) {
	r.monitor.update(func(s *snapshot) {
		for i := range s.Refs {
			v := &s.Refs[i]
			if v.Ref == ref.String() {
				v.Polled = time.Now().UnixMilli()
				if err != nil {
					v.Problem = "branch"
				} else {
					v.SHA = sha
				}
				return
			}
		}
	})
}

func (r *Runner) recordProblem(ref Ref, area string) {
	r.monitor.update(func(s *snapshot) {
		for i := range s.Refs {
			if s.Refs[i].Ref == ref.String() {
				s.Refs[i].Problem = area
				return
			}
		}
	})
}

func (r *Runner) recordRun(ref Ref, sha string, pr int) {
	r.monitor.update(func(s *snapshot) {
		run := runStatus{Ref: ref.String(), SHA: sha, PR: pr, State: StatePending, Started: time.Now().UnixMilli(), Checks: []checkStatus{}}
		s.Runs = slices.Insert(s.Runs, 0, run)
		// A busy set of refs must never evict another active run.
		for i := len(s.Runs) - 1; i >= historyLimit; i-- {
			if s.Runs[i].State != StatePending {
				s.Runs = slices.Delete(s.Runs, i, i+1)
			}
		}
	})
}

func (r *Runner) recordStarted(ref Ref, sha, sctx string) {
	r.recordStatus(ref, sha, "running", sctx)
}

func (r *Runner) recordStatus(ref Ref, sha, state, sctx string) {
	r.monitor.update(func(s *snapshot) {
		i := slices.IndexFunc(s.Runs, func(v runStatus) bool { return v.Ref == ref.String() && v.SHA == sha })
		if i < 0 {
			return
		}
		run := &s.Runs[i]
		now := time.Now().UnixMilli()
		if sctx == "ci" {
			run.State = state
			if state != StatePending {
				run.Ended = now
			}
			return
		}
		j := slices.IndexFunc(run.Checks, func(v checkStatus) bool { return v.Name == sctx })
		if j < 0 {
			j = len(run.Checks)
			run.Checks = append(run.Checks, checkStatus{Name: sctx})
		}
		c := &run.Checks[j]
		if sctx == "ci/promote" && state == StatePending {
			state = "running"
			run.State = StatePending
			run.Ended = 0
		}
		switch state {
		case StatePending:
			state = "queued"
		case "running":
			c.Started = now
		default:
			c.Ended = now
			if sctx == "ci/promote" {
				run.State = state
				run.Ended = now
			}
		}
		c.State = state
	})
}

func inspectWatcher(path string) (snapshot, error) {
	s, err := readSnapshot(path)
	if err != nil {
		return s, fmt.Errorf("cannot read watcher status (start poll-ci first): %w", err)
	}
	active, err := watcherActive(path)
	if err != nil {
		return s, err
	}
	age := time.Since(time.UnixMilli(s.Updated))
	if !active {
		s.Phase = "stopped"
		s.interrupt()
	} else if age > 3*heartbeatInterval || age < -heartbeatInterval {
		s.Phase = "stale"
	}
	return s, nil
}
