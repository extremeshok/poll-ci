package main

import (
	_ "embed"
	"fmt"
	"html/template"
	"io"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"
)

//go:embed dashboard.html
var dashboardHTML string

func renderDashboard(out io.Writer, s snapshot) error {
	t, err := template.New("dashboard").Parse(dashboardHTML)
	if err != nil {
		return err
	}
	// html/template serializes the snapshot in JavaScript context, including
	// escaping closing script tags. The report only creates text nodes.
	return t.Execute(out, s)
}

func renderStatus(out io.Writer, s snapshot) error {
	// Never emit terminal escape codes from a snapshot, including when the
	// user points STATE_FILE at an untrusted export.
	clean := func(v string) string {
		return strings.Map(func(r rune) rune {
			if !unicode.IsPrint(r) {
				return '�'
			}
			return r
		}, v)
	}
	stamp := func(ms int64) string {
		if ms == 0 {
			return "—"
		}
		return time.UnixMilli(ms).UTC().Format("Jan 02 15:04:05")
	}
	w := tabwriter.NewWriter(out, 0, 4, 3, ' ', 0)
	fmt.Fprintf(w, "poll-ci %s  ·  %s  ·  %s UTC\n", clean(s.Version), clean(s.Phase), stamp(s.Updated))
	fmt.Fprintf(w, "Poll every %ds  ·  %d parallel checks per commit\n\n", s.Interval, s.Workers)
	if s.Undelivered > 0 {
		fmt.Fprintf(w, "! %d GitHub statuses awaiting delivery\n\n", s.Undelivered)
	}
	fmt.Fprintln(w, "WATCHING\tTIP\tLAST POLL (UTC)\tISSUE")
	for _, v := range s.Refs {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", clean(v.Ref), clean(short(v.SHA)), stamp(v.Polled), clean(v.Problem))
	}
	if len(s.Runs) == 0 {
		fmt.Fprintln(w, "\nNo runs recorded yet.")
	}
	for i, run := range s.Runs {
		if i >= 8 && run.State != StatePending {
			continue
		}
		tag := run.Ref
		if run.PR > 0 {
			repo, _, _ := strings.Cut(tag, "@")
			tag = fmt.Sprintf("%s#%d", repo, run.PR)
		}
		end := run.Ended
		if end == 0 {
			end = s.Updated
		}
		fmt.Fprintf(w, "\n%s  %s  %s  ·  %s  ·  %s UTC\n", strings.ToUpper(clean(run.State)), clean(tag), clean(short(run.SHA)), time.Duration(max(0, end-run.Started))*time.Millisecond, stamp(run.Started))
		for _, ck := range run.Checks {
			symbol := map[string]string{"success": "✓", "error": "!", "failure": "✗", "running": "▶", "queued": "○", "interrupted": "–"}[ck.State]
			fmt.Fprintf(w, "  %s %s\t%s\n", symbol, clean(ck.Name), clean(ck.State))
		}
	}
	return w.Flush()
}
