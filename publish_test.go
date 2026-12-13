package main

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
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

// runEvent writes a workflow_run event as GitHub would, for the first attempt
// of a run of the head commit, and returns its path.
func runEvent(t *testing.T, event, headRepo string, prs ...map[string]any) string {
	t.Helper()
	return writeEvent(t, map[string]any{
		"workflow_run": map[string]any{
			"event": event, "head_sha": headSHA, "head_branch": "feature", "run_attempt": 1,
			"head_repository": map[string]any{"full_name": headRepo},
			"head_commit": map[string]any{"id": headSHA, "message": "head message\n\nbody",
				"timestamp": "2026-12-01T10:00:00Z", "author": map[string]any{"name": "Head Author", "email": "head@example.com"}},
			"pull_requests": prs,
		},
		"repository": map[string]any{"full_name": "owner/repo", "default_branch": "main"},
	})
}

// headCommit is the commit details runEvent's event gives.
var headCommit = identity{message: "head message\n\nbody", timestamp: "2026-12-01T10:00:00Z",
	authorName: "Head Author", authorEmail: "head@example.com"}

// withRun returns id with the details of headCommit and of run.
func withRun(id identity, push, first bool) identity {
	id.message, id.timestamp = headCommit.message, headCommit.timestamp
	id.authorName, id.authorEmail = headCommit.authorName, headCommit.authorEmail
	id.push, id.firstAttempt = push, first
	return id
}

func writeEvent(t *testing.T, ev map[string]any) string {
	t.Helper()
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
			want: withRun(identity{commit: headSHA, branch: "feature", repository: "owner/repo", defaultBranch: "main"}, true, true)},
		{name: "pull request", path: func(t *testing.T) string { return runEvent(t, "pull_request", "owner/repo", pr(7)) },
			want: withRun(identity{commit: headSHA, branch: "feature", repository: "owner/repo", defaultBranch: "main", pr: 7}, false, true)},
		{name: "pull request unlisted", path: func(t *testing.T) string { return runEvent(t, "pull_request", "Owner/Repo") },
			want: withRun(identity{commit: headSHA, branch: "feature", repository: "owner/repo", defaultBranch: "main"}, false, true)},
		{name: "re-run, other head commit", path: func(t *testing.T) string {
			return writeEvent(t, map[string]any{
				"workflow_run": map[string]any{"event": "push", "head_sha": headSHA, "head_branch": "main", "run_attempt": 2,
					"head_repository": map[string]any{"full_name": "owner/repo"},
					"head_commit":     map[string]any{"id": mergeSHA, "message": "other", "timestamp": "2026-12-01T10:00:00Z"}},
				"repository": map[string]any{"full_name": "owner/repo"},
			})
		}, want: identity{commit: headSHA, branch: "main", repository: "owner/repo", push: true}},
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
	base, _ := membrowse.ParseHash(baseSHA)
	m := membrowse.Metadata{
		Target: "pico", AnalysisVersion: "v1",
		Git: membrowse.Git{Commit: merge, Parent: base, Message: "m", Time: time.Unix(0, 0).UTC(),
			Branch: "spoofed", Repository: "stranger/repo", DefaultBranch: "main", AuthorName: "a", AuthorEmail: "a@b",
			PRNumber: 999, PRName: "title", Forced: true, Tags: []string{"v1"}},
	}
	m.Git.Ancestry.Push(merge)
	// An entry point no float64 holds exactly.
	a := &membrowse.Analysis{Format: xobj.FormatELF, Entry: math.MaxUint64}
	return (&membrowse.Report{Meta: m, Analysis: a}).AppendJSON(nil)
}

func gitOf(t *testing.T, body []byte) map[string]any {
	t.Helper()
	return metaOf(t, body)["git"].(map[string]any)
}

func metaOf(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var doc struct {
		Metadata map[string]any `json:"metadata"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Metadata
}

func TestRewriteUpload(t *testing.T) {
	body := uploadBody(t)
	if !bytes.Contains(body, []byte("18446744073709551615")) {
		t.Fatal("fixture lacks the large address")
	}
	push := withRun(identity{commit: headSHA, branch: "main", repository: "owner/repo", defaultBranch: "main"}, true, true)
	rerun := push
	rerun.firstAttempt = false
	pull := withRun(identity{commit: headSHA, branch: "feature", repository: "owner/repo", defaultBranch: "main", pr: 7}, false, true)
	asked := pull
	asked.prName, asked.prAuthor = "GitHub's title", "octocat"
	bare := identity{commit: headSHA, branch: "feature", repository: "owner/repo", pr: 7}
	for _, c := range []struct {
		name string
		id   *identity
		want map[string]any // Fields of git; nil value: absent.
		repo any            // metadata.repository; nil: absent.
	}{
		// The base is the body's: the parent of the commit the run built.
		{"push", &push, map[string]any{"commit_hash": headSHA, "branch_name": "main", "repository": "owner/repo",
			"base_commit_hash": baseSHA, "pr_number": nil, "pr_name": nil, "pr_author_name": nil, "forced": true,
			"commit_message": "head message\n\nbody", "commit_timestamp": "2026-12-01T10:00:00Z",
			"author_name": "Head Author", "author_email": "head@example.com"},
			map[string]any{"name": "owner/repo", "default_branch": "main"}},
		{"push re-run", &rerun, map[string]any{"forced": nil}, map[string]any{"name": "owner/repo", "default_branch": "main"}},
		{"pull request", &pull, map[string]any{"commit_hash": headSHA, "branch_name": "feature", "repository": "owner/repo",
			"base_commit_hash": baseSHA, "pr_number": "7", "pr_name": "title", "pr_author_name": nil, "forced": nil,
			"commit_message": "head message\n\nbody", "author_name": "Head Author"},
			map[string]any{"name": "owner/repo", "default_branch": "main"}},
		{"pull request, GitHub asked", &asked, map[string]any{"pr_name": "GitHub's title", "pr_author_name": "octocat"},
			map[string]any{"name": "owner/repo", "default_branch": "main"}},
		// An event without the commit's details keeps the body's.
		{"no head commit", &bare, map[string]any{"commit_message": "m", "author_name": "a", "commit_timestamp": "1970-01-01T00:00:00Z"},
			map[string]any{"name": "owner/repo"}},
		{"local", nil, map[string]any{"commit_hash": mergeSHA, "branch_name": "spoofed", "pr_number": "999", "forced": true}, nil},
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
		if got, want := metaOf(t, out)["repository"], c.repo; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: metadata.repository = %v, want %v", c.name, got, want)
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
		"bad base":        edit(`"base_commit_hash":"`+baseSHA+`"`, `"base_commit_hash":"HEAD~1"`),
		"forced string":   edit(`"forced":true`, `"forced":"true"`),
		"repository":      edit(`"target_name":`, `"repository":{"name":"x"},"target_name":`),
		"pr author":       edit(`"commit_hash":`, `"pr_author_name":"x","commit_hash":`),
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
	t.Setenv("MEMCI_PR_TITLE", "GitHub's title")
	t.Setenv("MEMCI_PR_AUTHOR", "octo\ncat") // A control character: not used.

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
	if g := gitOf(t, p.got[1]); g["pr_number"] != "7" || g["base_commit_hash"] != baseSHA || g["repository"] != "owner/repo" ||
		g["pr_name"] != "GitHub's title" || g["pr_author_name"] != nil || g["commit_message"] != "head message\n\nbody" || g["forced"] != nil {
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
