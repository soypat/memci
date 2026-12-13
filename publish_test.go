package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/soypat/memci/membrowse"
	"github.com/soypat/tinyboot/build/xobj"
)

const (
	headSHA  = "0123456789abcdef0123456789abcdef01234567"
	baseSHA  = "89abcdef0123456789abcdef0123456789abcdef"
	mergeSHA = "fedcba9876543210fedcba9876543210fedcba98"
)

// runEvent writes a workflow_run event as GitHub would and returns its path.
func runEvent(t *testing.T, event, headRepo string, prs ...map[string]any) string {
	t.Helper()
	ev := map[string]any{
		"workflow_run": map[string]any{
			"event": event, "head_sha": headSHA, "head_branch": "feature",
			"head_repository": map[string]any{"full_name": headRepo},
			"pull_requests":   prs,
		},
		"repository": map[string]any{"full_name": "owner/repo", "default_branch": "main"},
	}
	b, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "event.json")
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func pr(n int) map[string]any {
	return map[string]any{"number": n, "base": map[string]any{"sha": baseSHA}}
}

func TestRunIdentity(t *testing.T) {
	for _, c := range []struct {
		name string
		path func(t *testing.T) string
		want identity
		err  string
	}{
		{name: "push", path: func(t *testing.T) string { return runEvent(t, "push", "owner/repo") },
			want: identity{commit: headSHA, branch: "feature", repository: "owner/repo", defaultBranch: "main"}},
		{name: "pull request", path: func(t *testing.T) string { return runEvent(t, "pull_request", "owner/repo", pr(7)) },
			want: identity{commit: headSHA, branch: "feature", repository: "owner/repo", defaultBranch: "main", pr: 7, base: baseSHA}},
		{name: "pull request unlisted", path: func(t *testing.T) string { return runEvent(t, "pull_request", "Owner/Repo") },
			want: identity{commit: headSHA, branch: "feature", repository: "owner/repo", defaultBranch: "main"}},
		{name: "fork", path: func(t *testing.T) string { return runEvent(t, "pull_request", "stranger/repo", pr(7)) }, err: "fork"},
		{name: "dispatch", path: func(t *testing.T) string { return runEvent(t, "workflow_dispatch", "owner/repo") }, err: "workflow_dispatch"},
		{name: "not workflow_run", path: func(t *testing.T) string {
			p := filepath.Join(t.TempDir(), "event.json")
			os.WriteFile(p, []byte(`{"ref": "refs/heads/main", "repository": {"full_name": "owner/repo"}}`), 0o644)
			return p
		}, err: "not a workflow_run"},
		{name: "missing", path: func(t *testing.T) string { return filepath.Join(t.TempDir(), "nope.json") }, err: "reading"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := runIdentity(c.path(t))
			switch {
			case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
				t.Errorf("error %v, want one saying %q", err, c.err)
			case c.err == "" && err != nil:
				t.Error(err)
			case c.err == "" && got != c.want:
				t.Errorf("%+v, want %+v", got, c.want)
			}
		})
	}
}

// uploadBody is a body as a measuring run writes it, with what a pull
// request run measured: the merge commit, and the event's PR details.
func uploadBody(t *testing.T) []byte {
	t.Helper()
	merge, _ := membrowse.ParseHash(mergeSHA)
	m := membrowse.Metadata{
		Target: "pico", AnalysisVersion: "v1",
		Git: membrowse.Git{Commit: merge, Parent: merge, Message: "m", Time: time.Unix(0, 0).UTC(),
			Branch: "spoofed", Repository: "stranger/repo", DefaultBranch: "main", AuthorName: "a", AuthorEmail: "a@b",
			PRNumber: 999, PRName: "title", Tags: []string{"v1"}},
	}
	m.Git.Ancestry.Push(merge)
	// An entry point no float64 holds exactly.
	a := &membrowse.Analysis{Format: xobj.FormatELF, Entry: math.MaxUint64}
	return (&membrowse.Report{Meta: m, Analysis: a}).AppendJSON(nil)
}

func gitOf(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var doc struct {
		Metadata struct {
			Git map[string]any `json:"git"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Metadata.Git
}

func TestRewriteUpload(t *testing.T) {
	body := uploadBody(t)
	if !bytes.Contains(body, []byte("18446744073709551615")) {
		t.Fatal("fixture lacks the large address")
	}
	push := identity{commit: headSHA, branch: "main", repository: "owner/repo", defaultBranch: "main"}
	pull := identity{commit: headSHA, branch: "feature", repository: "owner/repo", defaultBranch: "main", pr: 7, base: baseSHA}
	for _, c := range []struct {
		name string
		id   *identity
		want map[string]any // Fields of git; nil value: absent.
	}{
		{"push", &push, map[string]any{"commit_hash": headSHA, "branch_name": "main", "repository": "owner/repo",
			"base_commit_hash": mergeSHA, "pr_number": nil, "pr_name": nil, "commit_message": "m"}},
		{"pull request", &pull, map[string]any{"commit_hash": headSHA, "branch_name": "feature", "repository": "owner/repo",
			"base_commit_hash": baseSHA, "pr_number": "7", "pr_name": "title"}},
		{"local", nil, map[string]any{"commit_hash": mergeSHA, "branch_name": "spoofed", "pr_number": "999"}},
	} {
		out, target, err := rewriteUpload(body, c.id)
		if err != nil || target != "pico" {
			t.Fatalf("%s: %q, %v", c.name, target, err)
		}
		git := gitOf(t, out)
		for k, want := range c.want {
			if got, ok := git[k]; want == nil && ok || want != nil && got != want {
				t.Errorf("%s: %s = %v, want %v", c.name, k, got, want)
			}
		}
		if !bytes.Contains(out, []byte(`"entry_point":18446744073709551615`)) {
			t.Errorf("%s: the analysis did not pass through exactly", c.name)
		}
	}

	// Anything memci would not have written is refused.
	edit := func(from, to string) []byte { return bytes.Replace(body, []byte(from), []byte(to), 1) }
	for name, bad := range map[string][]byte{
		"top field":       edit(`{"metadata":`, `{"github_context":{},"metadata":`),
		"metadata field":  edit(`"target_name":`, `"github_context":{},"target_name":`),
		"git field":       edit(`"commit_hash":`, `"token":"x","commit_hash":`),
		"no target":       edit(`"target_name":"pico",`, ``),
		"target control":  edit(`"target_name":"pico"`, `"target_name":"pi\nco"`),
		"bad ancestry":    edit(`"ancestry":["`+mergeSHA+`"]`, `"ancestry":["main"]`),
		"bad base":        edit(`"base_commit_hash":"`+mergeSHA+`"`, `"base_commit_hash":"HEAD~1"`),
		"analysis list":   edit(`"memory_analysis":{`, `"memory_analysis":[{`),
		"trailing data":   append(bytes.Clone(body), ` {}`...),
		"not an object":   []byte(`[]`),
		"null":            []byte(`null`),
		"metadata absent": []byte(`{"memory_analysis":{}}`),
	} {
		if _, _, err := rewriteUpload(bad, &push); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Without an identity to impose, the body's commit must still be one.
	if _, _, err := rewriteUpload(edit(`"commit_hash":"`+mergeSHA+`"`, `"commit_hash":"x"`), nil); err == nil {
		t.Error("bad commit_hash accepted")
	}
}

func metricsBody(t *testing.T) []byte {
	t.Helper()
	var m membrowse.MetricsRequest
	merge, _ := membrowse.ParseHash(mergeSHA)
	m.Reset("pico", merge)
	m.Add("BenchmarkAnalyze B/op", "B/op", 0)
	return m.AppendJSON(nil)
}

func TestRewriteMetrics(t *testing.T) {
	body := metricsBody(t)
	out, target, err := rewriteMetrics(body, &identity{commit: headSHA})
	if err != nil || target != "pico" || gitOf(t, out)["commit_hash"] != headSHA ||
		!bytes.Contains(out, []byte(`"BenchmarkAnalyze B/op"`)) {
		t.Fatalf("%q %v:\n%s", target, err, out)
	}
	for name, bad := range map[string][]byte{
		"top field": bytes.Replace(body, []byte(`{"metadata":`), []byte(`{"x":1,"metadata":`), 1),
		"git field": bytes.Replace(body, []byte(`"commit_hash":`), []byte(`"branch_name":"main","commit_hash":`), 1),
		"metrics":   bytes.Replace(body, []byte(`"metrics":{`), []byte(`"metrics":[{`), 1),
	} {
		if _, _, err := rewriteMetrics(bad, &identity{commit: headSHA}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// portal is a fake MemBrowse portal answering each path with the statuses
// given, the last repeated.
type portal struct {
	mu       sync.Mutex
	statuses map[string][]int
	bodies   map[string]string
	reqs     []*http.Request
	got      [][]byte
}

func (p *portal) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reqs = append(p.reqs, r)
	p.got = append(p.got, body)
	st := p.statuses[r.URL.Path]
	status := st[0]
	if len(st) > 1 {
		p.statuses[r.URL.Path] = st[1:]
	}
	w.WriteHeader(status)
	io.WriteString(w, p.bodies[r.URL.Path])
}

const testKey = "mb-secret-key-0123"

// publishEnv sets the environment of a memci/publish upload step.
func publishEnv(t *testing.T, event string) {
	t.Setenv("MEMBROWSE_API_KEY", testKey)
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("GITHUB_EVENT_NAME", "workflow_run")
	t.Setenv("GITHUB_EVENT_PATH", event)
	waits := retryWaits
	retryWaits = make([]time.Duration, len(waits))
	t.Cleanup(func() { retryWaits = waits })
}

func bodiesDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"pico.upload.json": string(uploadBody(t)),
		"metrics.json":     string(metricsBody(t)),
		"notes.txt":        "not a body",
	})
	return dir
}

func TestPublish(t *testing.T) {
	p := &portal{
		statuses: map[string][]int{"/upload": {503, 200}, "/metrics": {200}},
		bodies: map[string]string{
			"/upload": `{"success": true, "data": {"comparison_url": "https://membrowse.com/c/1",
				"alerts": {"budgets": [{"budget_name": "flash\n::error::forged", "exceeded_regions": ["FLASH"]}]}}}`,
			"/metrics": `{"success": true, "data": {"metrics_stored": ["BenchmarkAnalyze B/op"]}}`,
		},
	}
	srv := httptest.NewServer(p)
	defer srv.Close()
	publishEnv(t, runEvent(t, "pull_request", "owner/repo", pr(7)))

	var out bytes.Buffer
	if err := publish(config{membrowseUpload: bodiesDir(t), membrowseURL: srv.URL}, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	t.Logf("\n%s", out.String())
	if len(p.reqs) != 3 || p.reqs[0].URL.Path != "/upload" || p.reqs[1].URL.Path != "/upload" || p.reqs[2].URL.Path != "/metrics" {
		t.Fatalf("%d requests; want /upload refused once, then /upload and /metrics", len(p.reqs))
	}
	for i, r := range p.reqs {
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer "+testKey || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("request %d: %s %s %q", i, r.Method, r.URL.Path, r.Header.Get("Content-Type"))
		}
		if c := gitOf(t, p.got[i])["commit_hash"]; c != headSHA {
			t.Errorf("request %d filed under %v, want the event's head %s", i, c, headSHA)
		}
	}
	if g := gitOf(t, p.got[1]); g["pr_number"] != "7" || g["base_commit_hash"] != baseSHA || g["repository"] != "owner/repo" {
		t.Errorf("upload git: %v", g)
	}
	text := out.String()
	if strings.Contains(text, testKey) {
		t.Error("the key was printed")
	}
	if !strings.Contains(text, "https://membrowse.com/c/1") || !strings.Contains(text, "trying again") {
		t.Errorf("output does not report the retry and the upload:\n%s", text)
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "::") && !strings.HasPrefix(line, "::warning::MemBrowse budget ") {
			t.Errorf("the portal's text made a workflow command: %q", line)
		}
	}
}

// TestPublishRefuses checks every refusal happens before the key is sent.
func TestPublishRefuses(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, dir string)
		err   string
	}{
		{name: "fork", setup: func(t *testing.T, dir string) {
			t.Setenv("GITHUB_EVENT_PATH", runEvent(t, "pull_request", "stranger/repo", pr(7)))
		}, err: "fork"},
		{name: "measuring job", setup: func(t *testing.T, dir string) { t.Setenv("GITHUB_EVENT_NAME", "pull_request") }, err: "workflow_run"},
		{name: "no key", setup: func(t *testing.T, dir string) { t.Setenv("MEMBROWSE_API_KEY", "") }, err: "MEMBROWSE_API_KEY"},
		{name: "link", setup: func(t *testing.T, dir string) {
			if err := os.Symlink("/etc/passwd", filepath.Join(dir, "x.upload.json")); err != nil {
				t.Skip(err)
			}
		}, err: "plain file"},
		{name: "forged body", setup: func(t *testing.T, dir string) {
			writeFiles(t, dir, map[string]string{"x.upload.json": `{"metadata": {"target_name": "x", "github_context": {}}}`})
		}, err: "github_context"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := &portal{statuses: map[string][]int{"/upload": {200}, "/metrics": {200}},
				bodies: map[string]string{"/upload": `{"success": true}`, "/metrics": `{"success": true}`}}
			srv := httptest.NewServer(p)
			defer srv.Close()
			publishEnv(t, runEvent(t, "push", "owner/repo"))
			dir := bodiesDir(t)
			c.setup(t, dir)
			var out bytes.Buffer
			err := publish(config{membrowseUpload: dir, membrowseURL: srv.URL}, &out)
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Fatalf("error %v, want one saying %q", err, c.err)
			}
			// A forged body fails alone: the honest ones still go.
			want := 0
			if c.name == "forged body" {
				want = 2
			}
			if len(p.reqs) != want {
				t.Errorf("%d requests sent, want %d", len(p.reqs), want)
			}
			if strings.Contains(err.Error()+out.String(), testKey) {
				t.Error("the key was printed")
			}
		})
	}
}

func TestPublishPortalErrors(t *testing.T) {
	for _, c := range []struct {
		status int
		tries  int
		err    string
	}{
		{401, 1, "refused MEMBROWSE_API_KEY"},
		{400, 1, `HTTP 400: "bad target"`},
		{503, len(retryWaits) + 1, "HTTP 503"},
	} {
		p := &portal{statuses: map[string][]int{"/upload": {c.status}},
			bodies: map[string]string{"/upload": `{"success": false, "error": "bad target"}`}}
		srv := httptest.NewServer(p)
		publishEnv(t, runEvent(t, "push", "owner/repo"))
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{"pico.upload.json": string(uploadBody(t))})
		var out bytes.Buffer
		err := publish(config{membrowseUpload: dir, membrowseURL: srv.URL}, &out)
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), c.err) || len(p.reqs) != c.tries {
			t.Errorf("HTTP %d: %v after %d tries, want %q after %d", c.status, err, len(p.reqs), c.err, c.tries)
		}
		if strings.Contains(err.Error()+out.String(), testKey) {
			t.Error("the key was printed")
		}
	}
}

func summaryBody(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "membrowse-comment", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestPublishComment(t *testing.T) {
	alerts := `{"success": true, "data": {"alerts": {"budgets": [{"budget_name": "b", "exceeded_regions": ["FLASH"]}]}}}`
	for _, c := range []struct {
		name       string
		cfg        func(cfg *config)
		upload     string
		summary    int
		body       string
		want       string // Golden comment file; "" for none written.
		updateOnly bool
		exit       int
	}{
		{name: "default", upload: `{"success": true}`, summary: 200, body: summaryBody(t, "summary.json"), want: "comment.md"},
		{name: "no footer", cfg: func(cfg *config) { cfg.membrowseNoFooter = true },
			upload: `{"success": true}`, summary: 200, body: summaryBody(t, "summary-noalerts.json"), want: "comment-noalerts-nofooter.md"},
		{name: "below threshold", cfg: func(cfg *config) { cfg.membrowseMinChange = "1MB" },
			upload: `{"success": true}`, summary: 200, body: summaryBody(t, "summary-noalerts.json"), want: "comment-noalerts.md", updateOnly: true},
		{name: "alerts reach any threshold", cfg: func(cfg *config) { cfg.membrowseMinChange = "1MB" },
			upload: `{"success": true}`, summary: 200, body: summaryBody(t, "summary.json"), want: "comment.md"},
		{name: "alerts warn", upload: alerts, summary: 200, body: summaryBody(t, "summary.json"), want: "comment.md"},
		{name: "alerts fail", cfg: func(cfg *config) { cfg.membrowseFailOnAlerts = true },
			upload: alerts, summary: 200, body: summaryBody(t, "summary.json"), want: "comment.md", exit: exitAlerts},
		{name: "no report", upload: `{"success": true}`, summary: 404, body: `{"success": false, "error": "No reports found for commit"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := &portal{
				statuses: map[string][]int{"/upload": {200}, "/metrics": {200}, "/summary": {c.summary}},
				bodies:   map[string]string{"/upload": c.upload, "/metrics": `{"success": true}`, "/summary": c.body},
			}
			srv := httptest.NewServer(p)
			defer srv.Close()
			publishEnv(t, runEvent(t, "pull_request", "owner/repo", pr(7)))
			path := filepath.Join(t.TempDir(), "comment.md")
			// A stale marker from an earlier run must not survive.
			writeFiles(t, filepath.Dir(path), map[string]string{"comment.md" + updateOnlySuffix: ""})
			cfg := config{membrowseUpload: bodiesDir(t), membrowseURL: srv.URL, membrowseComment: path}
			if c.cfg != nil {
				c.cfg(&cfg)
			}
			var out bytes.Buffer
			err := publish(cfg, &out)
			var ec exitError
			switch {
			case c.exit == 0 && err != nil:
				t.Fatalf("%v\n%s", err, out.String())
			case c.exit != 0 && (!errors.As(err, &ec) || ec.code != c.exit):
				t.Fatalf("error %v, want exit status %d", err, c.exit)
			}
			last := p.reqs[len(p.reqs)-1]
			if last.Method != "GET" || last.URL.Path != "/summary" || last.URL.RawQuery != "commit="+headSHA+"&files=true" ||
				last.Header.Get("Authorization") != "Bearer "+testKey || last.Header.Get("Content-Type") != "" {
				t.Errorf("last request %s %s", last.Method, last.URL)
			}
			got, err := os.ReadFile(path)
			if c.want == "" {
				if err == nil {
					t.Errorf("a comment was written:\n%s", got)
				}
			} else if err != nil {
				t.Fatal(err)
			} else if want := summaryBody(t, c.want); string(got) != want {
				t.Errorf("comment:\n%s\nwant %s:\n%s", got, c.want, want)
			}
			if _, err := os.Stat(path + updateOnlySuffix); (err == nil) != c.updateOnly {
				t.Errorf("update-only marker: %v, want present %v", err, c.updateOnly)
			}
			if strings.Contains(out.String(), testKey) {
				t.Error("the key was printed")
			}
		})
	}
}

// TestPublishCommentOptions checks bad options fail before anything is sent.
func TestPublishCommentOptions(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "bad.tmpl")
	writeFiles(t, filepath.Dir(bad), map[string]string{"bad.tmpl": "{{range}}"})
	for _, cfg := range []config{
		{membrowseComment: "c.md", membrowseMinChange: "5 parsecs"},
		{membrowseComment: "c.md", membrowseTemplate: bad},
		{membrowseComment: "c.md", membrowseTemplate: filepath.Join(t.TempDir(), "missing.tmpl")},
	} {
		p := &portal{statuses: map[string][]int{"/upload": {200}}, bodies: map[string]string{"/upload": `{"success": true}`}}
		srv := httptest.NewServer(p)
		publishEnv(t, runEvent(t, "push", "owner/repo"))
		cfg.membrowseUpload, cfg.membrowseURL = bodiesDir(t), srv.URL
		var out bytes.Buffer
		err := publish(cfg, &out)
		srv.Close()
		if err == nil || len(p.reqs) != 0 {
			t.Errorf("%+v: %v after %d requests", cfg, err, len(p.reqs))
		}
	}
}
