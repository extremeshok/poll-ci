package main

// github.go — the only GitHub API we use: the Commit Status API (and, when PR
// polling is enabled, listing open PRs). A plain fine-grained PAT with
// "Commit statuses: write" + "Contents: read" is enough — no GitHub App.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Commit status states, per the GitHub API.
const (
	StatePending = "pending"
	StateSuccess = "success"
	StateFailure = "failure"
	StateError   = "error"
)

// GitHub is a tiny client for the Commit Status API.
type GitHub struct {
	token   string
	apiBase string
	http    *http.Client

	// All concurrent workers share a token and consequently a rate limit.
	mu       sync.Mutex
	resumeAt time.Time
}

// apiError reports an unexpected GitHub response or an active rate limit.
type apiError struct {
	Code       int
	RetryAfter time.Duration
	Msg        string
}

func (e *apiError) Error() string { return e.Msg }

// apiErr bounds error bodies and honors both GitHub rate limit formats.
func apiErr(resp *http.Response, what string, secrets ...string) *apiError {
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	e := &apiError{Code: resp.StatusCode, Msg: scrub(oneLine(fmt.Sprintf("%s: %s: %s", what, resp.Status, msg)), secrets...)}
	if s := resp.Header.Get("Retry-After"); s != "" {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 && n <= maxSeconds {
			e.RetryAfter = time.Duration(n) * time.Second
		} else if when, err := http.ParseTime(s); err == nil {
			e.RetryAfter = max(time.Until(when), 0)
		}
	}
	if e.Code == http.StatusTooManyRequests || e.Code == http.StatusForbidden {
		exhausted := resp.Header.Get("X-RateLimit-Remaining") == "0"
		if exhausted {
			if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
				e.RetryAfter = max(e.RetryAfter, time.Until(time.Unix(reset, 0)))
			}
		}
		if e.RetryAfter == 0 && (exhausted || e.Code == http.StatusTooManyRequests ||
			strings.Contains(strings.ToLower(string(msg)), "secondary rate limit")) {
			e.RetryAfter = time.Minute
		}
	}
	return e
}

// retryable reports whether a failed API call is worth retrying, and any
// server-mandated wait. Transport errors and 5xx are transient; 429 and 403
// carrying Retry-After are rate limits. Other 4xx (401, 404, 422 — and a bare
// 403, which means token permissions) are permanent.
func retryable(err error) (wait time.Duration, ok bool) {
	var ae *apiError
	if !errors.As(err, &ae) {
		return 0, true // transport-level error — transient
	}
	switch {
	case ae.Code >= 500, ae.Code == http.StatusTooManyRequests:
		return ae.RetryAfter, true
	case ae.Code == http.StatusForbidden && ae.RetryAfter > 0:
		return ae.RetryAfter, true
	}
	return 0, false
}

// NewGitHub builds a client. apiBase is https://api.github.com (or a GHES base).
func NewGitHub(token, apiBase string) *GitHub {
	return &GitHub{
		token:   token,
		apiBase: strings.TrimRight(apiBase, "/"),
		http: &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
			// Never send the token to another origin, downgrade HTTPS, or
			// misinterpret a GET after a redirected PATCH as successful promotion.
			first := via[0]
			if len(via) >= 10 || req.Method != first.Method || req.URL.Scheme != first.URL.Scheme ||
				!strings.EqualFold(req.URL.Host, first.URL.Host) || req.URL.User != nil {
				return http.ErrUseLastResponse
			}
			return nil
		}},
	}
}

// request centralizes error handling and token-wide backoff. Returning the
// remaining delay lets the caller decide whether a retry fits its deadline.
func (g *GitHub) request(ctx context.Context, method, endpoint, what string, body []byte, want int, dst any) error {
	g.mu.Lock()
	wait := time.Until(g.resumeAt)
	g.mu.Unlock()
	if wait > 0 {
		return &apiError{Code: http.StatusTooManyRequests, RetryAfter: wait, Msg: "GitHub rate limited, retry in " + wait.Round(time.Second).String()}
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	g.setHeaders(req)
	resp, err := g.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		e := apiErr(resp, what, g.token, g.basicCredential())
		if (e.Code == http.StatusForbidden || e.Code == http.StatusTooManyRequests) && e.RetryAfter > 0 {
			until := time.Now().Add(e.RetryAfter)
			g.mu.Lock()
			if until.After(g.resumeAt) {
				g.resumeAt = until
			}
			g.mu.Unlock()
		}
		return e
	}
	if dst != nil {
		return json.NewDecoder(resp.Body).Decode(dst)
	}
	// Drain ordinary success responses for connection reuse.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return nil
}

func (g *GitHub) basicCredential() string {
	return base64.StdEncoding.EncodeToString([]byte("x-access-token:" + g.token))
}

// SetStatus posts a commit status: POST /repos/{owner}/{repo}/statuses/{sha}.
// context is the status "context" shown on GitHub (e.g. "ci/test").
func (g *GitHub) SetStatus(ctx context.Context, ref Ref, sha, state, statusContext, description string) error {
	body, _ := json.Marshal(map[string]string{
		"state":       state,
		"context":     statusContext,
		"description": truncate(scrub(oneLine(description), g.token, g.basicCredential()), 140), // GitHub caps description at 140 chars
	})
	url := fmt.Sprintf("%s/repos/%s/%s/statuses/%s", g.apiBase, ref.Owner, ref.Name, sha)
	return g.request(ctx, http.MethodPost, url, fmt.Sprintf("set status %s=%s", statusContext, state), body, http.StatusCreated, nil)
}

// Status is a commit status (the latest per context, after ListStatuses dedupes).
type Status struct {
	Context string `json:"context"`
	State   string `json:"state"`
}

// ListStatuses returns the latest status per context for a SHA. The endpoint
// lists every historical status newest-first. A busy SHA can exceed three
// pages even with very few distinct contexts.
func (g *GitHub) ListStatuses(ctx context.Context, ref Ref, sha string) ([]Status, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	seen := map[string]bool{}
	var out []Status
	for page := 1; ; page++ {
		url := fmt.Sprintf("%s/repos/%s/%s/commits/%s/statuses?per_page=100&page=%d", g.apiBase, ref.Owner, ref.Name, sha, page)
		var raw []Status
		if err := g.request(ctx, http.MethodGet, url, "list statuses", nil, http.StatusOK, &raw); err != nil {
			return nil, err
		}
		for _, st := range raw {
			key := strings.ToLower(st.Context)
			if !seen[key] {
				seen[key] = true
				out = append(out, st)
			}
		}
		if len(raw) < 100 {
			break
		}
	}
	return out, nil
}

// PR is the subset of an open pull request we care about.
type PR struct {
	Number   int
	HeadSHA  string
	HeadRepo string // "owner/name" of the head; empty for deleted forks
}

// ListOpenPRs returns open pull requests for a repo, paginated (capped at 10
// pages / 1000 PRs — far beyond any repo poll-ci should be watching).
func (g *GitHub) ListOpenPRs(ctx context.Context, ref Ref) ([]PR, error) {
	var prs []PR
	for page := 1; page <= 10; page++ {
		url := fmt.Sprintf("%s/repos/%s/%s/pulls?state=open&per_page=100&page=%d", g.apiBase, ref.Owner, ref.Name, page)
		var raw []struct {
			Number int `json:"number"`
			Head   struct {
				SHA  string `json:"sha"`
				Repo struct {
					FullName string `json:"full_name"`
				} `json:"repo"`
			} `json:"head"`
		}
		if err := g.request(ctx, http.MethodGet, url, "list PRs", nil, http.StatusOK, &raw); err != nil {
			return nil, err
		}
		for _, r := range raw {
			prs = append(prs, PR{Number: r.Number, HeadSHA: r.Head.SHA, HeadRepo: r.Head.Repo.FullName})
		}
		if len(raw) < 100 {
			break
		}
	}
	return prs, nil
}

// CompareCommits returns the commit SHAs reachable from head but not base,
// oldest first (GitHub caps the list at 250 — plenty for marking the skipped
// intermediates of a push).
func (g *GitHub) CompareCommits(ctx context.Context, ref Ref, base, head string) ([]string, error) {
	url := fmt.Sprintf("%s/repos/%s/%s/compare/%s...%s", g.apiBase, ref.Owner, ref.Name, base, head)
	var raw struct {
		Commits []struct {
			SHA string `json:"sha"`
		} `json:"commits"`
	}
	if err := g.request(ctx, http.MethodGet, url, fmt.Sprintf("compare %s...%s", short(base), short(head)), nil, http.StatusOK, &raw); err != nil {
		return nil, err
	}
	shas := make([]string, 0, len(raw.Commits))
	for _, c := range raw.Commits {
		shas = append(shas, c.SHA)
	}
	return shas, nil
}

// FastForwardRef points branch at sha as a fast-forward (force=false, so GitHub
// rejects a non-fast-forward update with 422). It creates the branch if it does
// not exist yet. Needs the token to have "Contents: write".
func (g *GitHub) FastForwardRef(ctx context.Context, ref Ref, branch, sha string) error {
	if !validBranch(branch) {
		return fmt.Errorf("invalid promotion branch %q", branch)
	}
	parts := strings.Split(branch, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/git/refs/heads/%s", g.apiBase, ref.Owner, ref.Name, strings.Join(parts, "/"))
	body, _ := json.Marshal(map[string]any{"sha": sha, "force": false})
	err := g.request(ctx, http.MethodPatch, endpoint, fmt.Sprintf("fast-forward %s to %s", branch, short(sha)), body, http.StatusOK, nil)
	var ae *apiError
	// Never fall back to creating on a non-fast-forward refusal.
	if errors.As(err, &ae) && ae.Code == http.StatusUnprocessableEntity && strings.Contains(strings.ToLower(ae.Msg), "reference does not exist") {
		endpoint = fmt.Sprintf("%s/repos/%s/%s/git/refs", g.apiBase, ref.Owner, ref.Name)
		body, _ = json.Marshal(map[string]string{"ref": "refs/heads/" + branch, "sha": sha})
		return g.request(ctx, http.MethodPost, endpoint, fmt.Sprintf("create %s at %s", branch, short(sha)), body, http.StatusCreated, nil)
	}
	return err
}

func (g *GitHub) setHeaders(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "poll-ci")
	if req.Body != nil && req.Body != http.NoBody {
		req.Header.Set("Content-Type", "application/json")
	}
}
