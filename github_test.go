package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGitHubBackoffSharedAcrossOperations(t *testing.T) {
	var hits atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", fmt.Sprint(time.Now().Add(time.Hour).Unix()))
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer s.Close()
	g := NewGitHub("test-token", s.URL)
	ref := Ref{Owner: "org", Name: "name"}
	err := g.SetStatus(t.Context(), ref, "abc", StateSuccess, "ci", "ok")
	if wait, retry := retryable(err); !retry || wait < 59*time.Minute || wait > time.Hour {
		t.Fatalf("unexpected initial rate limit %s, %v (%v)", wait, retry, err)
	}
	_, err = g.ListOpenPRs(t.Context(), ref)
	if wait, retry := retryable(err); !retry || wait < 59*time.Minute || hits.Load() != 1 {
		t.Fatal("a second operation bypassed the token-wide cooldown")
	}
}

func TestGitHubStatusSanitization(t *testing.T) {
	const token = "my-secret-value"
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data map[string]string
		if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
			t.Error(err)
		}
		if data["description"] != "failed *** ***" {
			t.Error("unexpected status description")
		}
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, "secondary rate limit\n%s %s", token, basic)
	}))
	defer s.Close()
	g := NewGitHub(token, s.URL)
	err := g.SetStatus(t.Context(), Ref{Owner: "o", Name: "n"}, "sha", StateFailure, "ci/test", "\x1b[31mfailed\x1b[0m\n"+token+" "+basic)
	if err == nil || strings.Contains(err.Error(), token) || strings.Contains(err.Error(), basic) || strings.Contains(err.Error(), "\n") {
		t.Fatal("API error leaked sensitive data or multiline output")
	}
	if wait, retry := retryable(err); !retry || wait != time.Minute {
		t.Fatalf("expected secondary rate limit with a minute's backoff, got %v, %s", retry, wait)
	}
}

func TestGitHubPromotion(t *testing.T) {
	const branch = "release/v1#2%done"
	var creates atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data map[string]any
		if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
			t.Error(err)
		}
		switch r.Method {
		case http.MethodPatch:
			if r.URL.Path != "/api/v3/repos/o/n/git/refs/heads/"+branch || data["force"] != false {
				t.Errorf("wrong promotion path or force flag: %s", r.URL.Path)
			}
			w.WriteHeader(http.StatusUnprocessableEntity)
			if data["sha"] == "new" {
				fmt.Fprint(w, "Reference does not exist")
			} else {
				fmt.Fprint(w, "Update is not a fast forward")
			}
		case http.MethodPost:
			creates.Add(1)
			if r.URL.Path != "/api/v3/repos/o/n/git/refs" || data["ref"] != "refs/heads/"+branch || data["sha"] != "new" {
				t.Error("wrong create path or payload")
			}
			w.WriteHeader(http.StatusCreated)
		default:
			t.Error("unexpected method", r.Method)
		}
	}))
	defer s.Close()
	g := NewGitHub("test-token", s.URL+"/api/v3/")
	ref := Ref{Owner: "o", Name: "n"}
	if err := g.FastForwardRef(t.Context(), ref, branch, "new"); err != nil {
		t.Fatal(err)
	}
	if err := g.FastForwardRef(t.Context(), ref, branch, "diverged"); err == nil || creates.Load() != 1 {
		t.Fatal("must only create a missing branch")
	}
}

func TestGitHubRedirectPolicy(t *testing.T) {
	unexpected := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("followed unsafe redirect") })
	other := httptest.NewServer(unexpected)
	defer other.Close()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPatch:
			http.Redirect(w, r, "/read-only", http.StatusFound)
		case http.MethodPost:
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
		default:
			unexpected(w, r)
		}
	}))
	defer s.Close()
	g := NewGitHub("test-token", s.URL)
	ref := Ref{Owner: "o", Name: "n"}
	if err := g.FastForwardRef(t.Context(), ref, "release", "sha"); err == nil {
		t.Fatal("method-changing redirect reported successful promotion")
	}
	if err := g.SetStatus(t.Context(), ref, "sha", StateSuccess, "ci", "ok"); err == nil {
		t.Fatal("cross-origin redirect was accepted")
	}
}

func TestGitHubHistoricalStatusPagination(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := []Status{{Context: "ci/Test", State: StatePending}, {Context: "ci/lint", State: StatePending}}
		switch r.URL.Query().Get("page") {
		case "1", "2", "3":
			raw = make([]Status, 100)
			for i := range raw {
				raw[i] = Status{Context: "ci/test", State: StateSuccess}
			}
		case "4":
		default:
			t.Error("unexpected page")
		}
		json.NewEncoder(w).Encode(raw)
	}))
	defer s.Close()
	g := NewGitHub("test-token", s.URL)
	statuses, err := g.ListStatuses(t.Context(), Ref{Owner: "o", Name: "n"}, "sha")
	if err != nil || len(statuses) != 2 || statuses[0].State != StateSuccess || statuses[1].Context != "ci/lint" {
		t.Errorf("wrong latest statuses %v, %v", statuses, err)
	}
}
