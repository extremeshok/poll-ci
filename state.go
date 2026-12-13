package main

// state.go — processed commits, interrupted runs and undelivered GitHub
// statuses, persisted together as one atomic JSON file.

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// seenRetention bounds the processed-commit set: entries older than this are
// pruned on save. Each branch's last-tested SHA is exempt, so an idle repo's
// tip is never re-run just because it aged out.
const seenRetention = 180 * 24 * time.Hour

// seenMap maps "owner/name@sha" to the unix time it was recorded. Older state
// files stored booleans; UnmarshalJSON migrates them transparently.
type seenMap map[string]int64

func (m *seenMap) UnmarshalJSON(data []byte) error {
	var v map[string]int64
	if err := json.Unmarshal(data, &v); err == nil {
		*m = v
		return nil
	}
	var legacy map[string]bool
	if err := json.Unmarshal(data, &legacy); err != nil {
		return err
	}
	now := time.Now().Unix()
	*m = make(map[string]int64, len(legacy))
	for k, ok := range legacy {
		if ok {
			(*m)[k] = now
		}
	}
	return nil
}

// delivery records a terminal result which GitHub has yet to acknowledge.
// Keep only the scrubbed, 140-character GitHub summary.
type delivery struct {
	Repo        string `json:"repo"`
	SHA         string `json:"sha"`
	Context     string `json:"context"`
	State       string `json:"state"`
	Description string `json:"description"`
	RetryAt     int64  `json:"retry_at"`
}

func (d delivery) key() string { return d.Repo + "@" + d.SHA + ":" + strings.ToLower(d.Context) }

// Store is safe for concurrent use and writes through to disk on every change.
type Store struct {
	mu     sync.Mutex
	path   string
	Schema int     `json:"schema"`
	Seen   seenMap `json:"seen"`
	// A PR run can suppress another PR run, but must never suppress the first
	// watched-branch run, which alone can prime the cache and promote.
	PRSeen seenMap `json:"pr_seen,omitempty"`
	// Last maps "owner/name@branch" to the branch's most recently tested SHA.
	Last map[string]string `json:"last,omitempty"`
	// Each interrupted run keeps a separate marker and the exact contexts it
	// owned. Old markers have no context list and no :sha suffix.
	InFlight map[string]string   `json:"in_flight,omitempty"`
	Contexts map[string][]string `json:"contexts,omitempty"`
	Outbox   map[string]delivery `json:"outbox,omitempty"`
}

// LoadStore reads an existing state file or starts empty.
func LoadStore(path string) (*Store, error) {
	s := &Store{path: path}
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, s); err != nil {
			return nil, err
		}
	}
	if s.Seen == nil {
		s.Seen = seenMap{}
	}
	if s.PRSeen == nil {
		s.PRSeen = seenMap{}
	}
	if s.Last == nil {
		s.Last = map[string]string{}
	}
	if s.InFlight == nil {
		s.InFlight = map[string]string{}
	}
	if s.Contexts == nil {
		s.Contexts = map[string][]string{}
	}
	if s.Outbox == nil {
		s.Outbox = map[string]delivery{}
	}
	switch s.Schema {
	case 0:
		// Legacy seen mixed PR results and sampled-but-untested tips with
		// completed branch runs. Trust the recorded last result per branch.
		// Other entries still suppress duplicate PRs, but qualify for one
		// branch run if they are pushed to a watched tip again.
		verified := s.lastKeys()
		for k, when := range s.Seen {
			if !verified[k] {
				s.PRSeen[k] = when
				delete(s.Seen, k)
			}
		}
		s.Schema = 1
	case 1:
		// Current state schema.
	default:
		return nil, fmt.Errorf("unsupported poll-ci state schema %d", s.Schema)
	}
	return s, nil
}

// key namespaces a SHA by repo so the same commit hash in two repos can't collide.
func key(ref Ref, sha string) string { return ref.Repo() + "@" + sha }

// Has reports whether a commit has already been processed.
func (s *Store) Has(ref Ref, sha string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := key(ref, sha)
	return s.Seen[k] != 0 || s.PRSeen[k] != 0
}

func (s *Store) HasBranch(ref Ref, sha string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Seen[key(ref, sha)] != 0
}

// Mark records a PR commit. Watched branches still have to test it as a branch.
func (s *Store) Mark(ref Ref, sha string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := key(ref, sha)
	prev := s.PRSeen[k]
	s.PRSeen[k] = time.Now().Unix()
	if err := s.save(); err != nil {
		restore(s.PRSeen, k, prev)
		return err
	}
	return nil
}

// MarkBranch remembers only the commit actually checked out. A sampled
// ls-remote tip can be different if the branch moves during clone.
func (s *Store) MarkBranch(ref Ref, sha string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := key(ref, sha)
	prev, pr, last := s.Seen[k], s.PRSeen[k], s.Last[ref.String()]
	s.Seen[k] = time.Now().Unix()
	delete(s.PRSeen, k)
	s.Last[ref.String()] = sha
	if err := s.save(); err != nil {
		restore(s.Seen, k, prev)
		restore(s.PRSeen, k, pr)
		restore(s.Last, ref.String(), last)
		return err
	}
	return nil
}

// A failed disk write must not make a commit look processed in memory.
func restore[T comparable](m map[string]T, k string, value T) {
	var zero T
	if value == zero {
		delete(m, k)
	} else {
		m[k] = value
	}
}

// LastTested returns the branch's most recently tested SHA ("" if none).
func (s *Store) LastTested(ref Ref) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Last[ref.String()]
}

// SetInFlight records that a run for key is starting on sha.
func (s *Store) SetInFlight(k, sha string, contexts ...string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.InFlight[k] = sha
	s.Contexts[k] = slices.Clone(contexts)
	if err := s.save(); err != nil {
		delete(s.InFlight, k)
		delete(s.Contexts, k)
		return err
	}
	return nil
}

// ClearInFlight removes a resolved run.
func (s *Store) ClearInFlight(k string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sha, ok := s.InFlight[k]
	if !ok {
		return nil
	}
	contexts := s.Contexts[k]
	delete(s.InFlight, k)
	delete(s.Contexts, k)
	if err := s.save(); err != nil {
		s.InFlight[k], s.Contexts[k] = sha, contexts
		return err
	}
	return nil
}

// InFlightSnapshot returns a copy of the in-flight runs.
func (s *Store) InFlightSnapshot() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]string, len(s.InFlight))
	for k, v := range s.InFlight {
		out[k] = v
	}
	return out
}

// ownsPending limits restart recovery to the interrupted run's own contexts.
// Legacy state did not record names, so only its reserved namespace is known.
func (s *Store) ownsPending(k, repo, sha, name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, queued := s.Outbox[(delivery{Repo: repo, SHA: sha, Context: name}).key()]; queued {
		return false
	}
	if names := s.Contexts[k]; len(names) > 0 {
		return slices.Contains(names, name)
	}
	return name == "ci" || strings.HasPrefix(name, "ci/")
}

// updateDelivery replaces the last failed result for a context. A newer run
// takes precedence, including when its first pending POST also failed.
func (s *Store) updateDelivery(d delivery, failed bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := d.key()
	if failed && d.State != StatePending {
		s.Outbox[k] = d
	} else if _, ok := s.Outbox[k]; ok {
		delete(s.Outbox, k)
	} else {
		return nil
	}
	// Keep a failed write queued in memory so subsequent saves can persist it.
	return s.save()
}

func (s *Store) dueDeliveries(now int64) []delivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	var due []delivery
	for _, d := range s.Outbox {
		if d.RetryAt <= now {
			due = append(due, d)
		}
	}
	return due
}

func (s *Store) lastKeys() map[string]bool {
	keep := map[string]bool{}
	for r, sha := range s.Last {
		if i := strings.Index(r, "@"); i > 0 {
			keep[r[:i]+"@"+sha] = true
		}
	}
	return keep
}

// save writes the state atomically, pruning seen entries past retention first.
// Callers hold s.mu.
func (s *Store) save() error {
	cutoff := time.Now().Add(-seenRetention).Unix()
	keep := s.lastKeys()
	for k, t := range s.Seen {
		if t < cutoff && !keep[k] {
			delete(s.Seen, k)
		}
	}
	for k, t := range s.PRSeen {
		if t < cutoff {
			delete(s.PRSeen, k)
		}
	}
	return writeJSONFile(s.path, s)
}

func (s *Store) pendingCount() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.Outbox)
}
