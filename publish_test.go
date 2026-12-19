package main

import (
	"bytes"
	"encoding/json"
	"html"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/soypat/memci/footprint"
	"github.com/soypat/memci/internal/jsonx"
	"github.com/soypat/memci/membrowse"
	"github.com/soypat/tinyboot/build/xobj"
)

const (
	headSHA  = "0123456789abcdef0123456789abcdef01234567"
	baseSHA  = "89abcdef0123456789abcdef0123456789abcdef"
	mergeSHA = "fedcba9876543210fedcba9876543210fedcba98"
	// staleSHA is where a pull request started, which its base branch has
	// moved on from since.
	staleSHA = "1111111111111111111111111111111111111111"
)

// The head commit's details, as a workflow_run event carries them.
const (
	headMessage = "head message\n\nbody"
	headTime    = "2026-12-01T10:00:00Z"
)

// runEvent writes a workflow_run event as GitHub would and returns its path.
func runEvent(t *testing.T, event, headRepo string, prs ...map[string]any) string {
	t.Helper()
	return writeEvent(t, map[string]any{
		"workflow_run": map[string]any{
			"event": event, "head_sha": headSHA, "head_branch": "feature",
			"head_repository": map[string]any{"full_name": headRepo},
			"head_commit": map[string]any{"id": headSHA, "message": headMessage, "timestamp": headTime,
				"author": map[string]any{"name": "Head Author", "email": "head@example.com"}},
			"pull_requests": prs,
		},
		"repository": map[string]any{"full_name": "owner/repo", "default_branch": "main"},
	})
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

func hash(s string) membrowse.Hash {
	h, err := membrowse.ParseHash(s)
	if err != nil {
		panic(err)
	}
	return h
}

func pr(n int) map[string]any {
	return map[string]any{"number": n, "base": map[string]any{"sha": staleSHA}}
}

// withHead returns id with the details of runEvent's head commit.
func withHead(id identity) identity {
	ts, err := time.Parse(time.RFC3339, headTime)
	if err != nil {
		panic(err)
	}
	id.message, id.time, id.authorName, id.authorEmail = headMessage, ts, "Head Author", "head@example.com"
	return id
}

func TestRunIdentity(t *testing.T) {
	for _, c := range []struct {
		name   string
		path   func(t *testing.T) string
		forkPR int
		want   identity
		err    string
	}{
		{name: "push", path: func(t *testing.T) string { return runEvent(t, "push", "owner/repo") },
			want: withHead(identity{commit: hash(headSHA), branch: "feature", repository: "owner/repo", defaultBranch: "main"})},
		// The parent is the run's, not where the pull request started.
		{name: "pull request", path: func(t *testing.T) string { return runEvent(t, "pull_request", "owner/repo", pr(7)) },
			want: withHead(identity{commit: hash(headSHA), branch: "feature", repository: "owner/repo", defaultBranch: "main", pr: 7})},
		{name: "pull request unlisted", path: func(t *testing.T) string { return runEvent(t, "pull_request", "Owner/Repo") },
			want: withHead(identity{commit: hash(headSHA), branch: "feature", repository: "owner/repo", defaultBranch: "main"})},
		// Details of a commit other than the head are not the head's.
		{name: "other head commit", path: func(t *testing.T) string {
			return writeEvent(t, map[string]any{
				"workflow_run": map[string]any{"event": "push", "head_sha": headSHA, "head_branch": "main",
					"head_repository": map[string]any{"full_name": "owner/repo"},
					"head_commit":     map[string]any{"id": mergeSHA, "message": "other", "timestamp": headTime}},
				"repository": map[string]any{"full_name": "owner/repo"},
			})
		}, want: identity{commit: hash(headSHA), branch: "main", repository: "owner/repo"}},
		{name: "fork", path: func(t *testing.T) string { return runEvent(t, "pull_request", "stranger/repo", pr(7)) }, err: "fork"},
		// The event lists no pull request of a fork.
		{name: "fork pull request", path: func(t *testing.T) string { return runEvent(t, "pull_request", "stranger/repo") }, forkPR: 8,
			want: withHead(identity{commit: hash(headSHA), branch: "feature", repository: "owner/repo", defaultBranch: "main", pr: 8, fork: "stranger/repo"})},
		{name: "fork push", path: func(t *testing.T) string { return runEvent(t, "push", "stranger/repo") }, forkPR: 8, err: "push run from the fork"},
		{name: "fork deleted", path: func(t *testing.T) string { return runEvent(t, "pull_request", "") }, forkPR: 8, err: "deleted"},
		{name: "not a fork", path: func(t *testing.T) string { return runEvent(t, "pull_request", "Owner/Repo", pr(7)) }, forkPR: 7, err: "not from a fork"},
		{name: "dispatch", path: func(t *testing.T) string { return runEvent(t, "workflow_dispatch", "owner/repo") }, err: "workflow_dispatch"},
		{name: "not workflow_run", path: func(t *testing.T) string {
			p := filepath.Join(t.TempDir(), "event.json")
			os.WriteFile(p, []byte(`{"ref": "refs/heads/main", "repository": {"full_name": "owner/repo"}}`), 0o644)
			return p
		}, err: "not a workflow_run"},
		{name: "missing", path: func(t *testing.T) string { return filepath.Join(t.TempDir(), "nope.json") }, err: "reading"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := runIdentity(c.path(t), c.forkPR)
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

// fixtureRun is a run as a measuring job writes it, with what a pull request
// run measured: GitHub's merge commit, the base it measured against, and the
// event's PR details.
func fixtureRun() *Run {
	merge := hash(mergeSHA)
	g := membrowse.Git{Commit: merge, Parent: hash(baseSHA), Message: "m", Time: time.Unix(0, 0).UTC(),
		Branch: "spoofed", Repository: "stranger/repo", DefaultBranch: "main", AuthorName: "a", AuthorEmail: "a@b",
		PRNumber: 999, PRName: "title", PRAuthor: "octocat", Tags: []string{"v1"}}
	g.Ancestry.Push(merge)
	return &Run{
		Version: runVersion, Tool: "v1", Marker: defaultMarker, BaseRef: "main", HeadRef: "feature", Top: 25,
		Kind: "package",
		Targets: []TargetRun{
			{Name: "pico", Build: "tinygo build -o fw.elf", Mem: true, Base: 1000, Head: 1100,
				Changes:   []ChangeRun{{Name: "main", Base: 100, Head: 200}},
				Regions:   []RegionRun{{Name: "FLASH", Limit: 2 << 20, Base: 1000, Head: 1100}},
				Membrowse: true,
				// An entry point no float64 holds exactly.
				MemoryAnalysis: membrowse.AppendAnalysis(nil, &footprint.Analysis{Format: xobj.FormatELF, Entry: math.MaxUint64})},
			{Name: "host", Build: "go build", Base: 10, Head: 10},
		},
		Bench: &Benchmarks{TolBytes: 8, TolPct: 1, Module: "example.com/m", Results: []BenchResult{
			{Package: "example.com/m", Name: "BenchmarkAnalyze", BytesBase: ptr(0.0), BytesHead: ptr(0.0), AllocsBase: ptr(1.0), AllocsHead: ptr(0.0)},
		}},
		Git: gitRunOf(&g),
	}
}

// encodeRun encodes r as -data writes it.
func encodeRun(t *testing.T, r *Run) []byte {
	t.Helper()
	b, err := jsonx.Encode(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRunRoundTrip(t *testing.T) {
	want := fixtureRun()
	got, err := decodeRun(encodeRun(t, want))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("decoded\n%+v\nwant\n%+v", got, want)
	}
	g, err := got.Git.git()
	if err != nil || g.Commit != hash(mergeSHA) || len(g.Ancestry.Hashes()) != 1 || g.PRNumber != 999 {
		t.Errorf("git %+v, %v", g, err)
	}
}

// TestRunRefuses checks decodeRun refuses what memci would not have written.
func TestRunRefuses(t *testing.T) {
	data := encodeRun(t, fixtureRun())
	edit := func(from, to string) []byte {
		t.Helper()
		if !bytes.Contains(data, []byte(from)) {
			t.Fatalf("fixture lacks %q", from)
		}
		return bytes.Replace(data, []byte(from), []byte(to), 1)
	}
	mutate := func(f func(r *Run)) []byte {
		r := fixtureRun()
		f(r)
		return encodeRun(t, r)
	}
	for _, c := range []struct {
		name string
		data []byte
		err  string
	}{
		{"unknown field", edit(`"version":1,`, `"version":1,"github_context":{},`), "github_context"},
		{"unknown nested field", edit(`"name":"pico",`, `"name":"pico","token":"x",`), "token"},
		{"newer version", edit(`"version":1,`, `"version":2,"newer":true,`), "version 2"},
		{"trailing data", append(bytes.Clone(data), ` {}`...), "after"},
		{"oversize", append(bytes.Clone(data), bytes.Repeat([]byte(" "), maxRunSize)...), "larger"},
		{"not an object", []byte(`[]`), "cannot unmarshal"},
		{"marker", mutate(func(r *Run) { r.Marker = "<!-- x --> @owner <!-- -->" }), "marker"},
		{"marker quote", mutate(func(r *Run) { r.Marker = `<!-- x" -->` }), "marker"},
		{"marker not a comment", mutate(func(r *Run) { r.Marker = "## memci" }), "marker"},
		{"kind", mutate(func(r *Run) { r.Kind = "bytes" }), "kind"},
		{"top", mutate(func(r *Run) { r.Top = -1 }), "top"},
		{"target control", mutate(func(r *Run) { r.Targets[0].Name = "pi\nco" }), "control"},
		{"target empty", mutate(func(r *Run) { r.Targets[0].Name = "" }), "name"},
		{"target long", mutate(func(r *Run) { r.Targets[0].Name = strings.Repeat("x", maxTargetName+1) }), "name"},
		{"duplicate target", mutate(func(r *Run) { r.Targets[1].Name = "pico" }), "two targets"},
		{"many targets", mutate(func(r *Run) {
			for i := range maxRunTargets {
				r.Targets = append(r.Targets, TargetRun{Name: "t" + strconv.Itoa(i)})
			}
		}), "targets"},
		{"analysis list", mutate(func(r *Run) { r.Targets[0].MemoryAnalysis = json.RawMessage(`[{}]`) }), "not an object"},
		{"analysis missing", mutate(func(r *Run) { r.Targets[0].MemoryAnalysis = nil }), "not an object"},
		{"analysis of no report", mutate(func(r *Run) { r.Targets[1].MemoryAnalysis = json.RawMessage(`{}`) }), "without one"},
		{"no git", mutate(func(r *Run) { r.Git = nil }), "git"},
		{"bad commit", mutate(func(r *Run) { r.Git.Commit = "HEAD" }), "commit"},
		{"bad parent", mutate(func(r *Run) { r.Git.Parent = "HEAD~1" }), "parent"},
		{"bad ancestry", mutate(func(r *Run) { r.Git.Ancestry = []string{"main"} }), "ancestry"},
		{"long ancestry", mutate(func(r *Run) {
			for range membrowse.MaxAncestry {
				r.Git.Ancestry = append(r.Git.Ancestry, mergeSHA)
			}
		}), "ancestry"},
	} {
		if _, err := decodeRun(c.data); err == nil || !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: error %v, want one saying %q", c.name, err, c.err)
		}
	}
	// A run measuring nothing is still a report.
	if _, err := decodeRun([]byte(`{"version":1,"marker":"<!-- memci -->","base_ref":"","head_ref":"","top":0}`)); err != nil {
		t.Error(err)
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

// publishEnv sets the environment of a memci/publish job, its key aside.
func publishEnv(t *testing.T, event string) {
	t.Setenv("MEMBROWSE_API_KEY", testKey)
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("GITHUB_EVENT_NAME", "workflow_run")
	t.Setenv("GITHUB_EVENT_PATH", event)
	waits := retryWaits
	retryWaits = make([]time.Duration, len(waits))
	t.Cleanup(func() { retryWaits = waits })
}

// published runs memci -publish on r against the portal at api, and returns
// the comment it wrote, "" for none, what it printed, and its error.
func published(t *testing.T, r *Run, api string) (comment, log string, err error) {
	t.Helper()
	return publishedFork(t, r, api, "")
}

// publishedFork is published with MEMBROWSE_FORK_PR, unless it is empty.
func publishedFork(t *testing.T, r *Run, api, forkPR string) (comment, log string, err error) {
	t.Helper()
	dir := t.TempDir()
	cfg := config{publish: filepath.Join(dir, "memci.json"), out: filepath.Join(dir, "comment.md"), membrowseURL: api}
	t.Setenv("MEMBROWSE_FORK_PR", forkPR)
	if err := writeRun(cfg.publish, r); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = publish(cfg, &out)
	b, rerr := os.ReadFile(cfg.out)
	if rerr != nil && !os.IsNotExist(rerr) {
		t.Fatal(rerr)
	}
	log = out.String()
	if strings.Contains(log, testKey) || err != nil && strings.Contains(err.Error(), testKey) {
		t.Error("the key was printed")
	}
	return string(b), log, err
}

func okPortal(t *testing.T, upload string) (*portal, string) {
	p := &portal{statuses: map[string][]int{"/upload": {200}, "/metrics": {200}},
		bodies: map[string]string{"/upload": `{"success": true, "data": ` + upload + `}`,
			"/metrics": `{"success": true, "data": {"metrics_stored": ["BenchmarkAnalyze B/op"]}}`}}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	return p, srv.URL
}

func TestPublish(t *testing.T) {
	p := &portal{statuses: map[string][]int{"/upload": {503, 200}, "/metrics": {200}}}
	srv := httptest.NewServer(p)
	defer srv.Close()
	comparison := srv.URL + "/acme/fw/compare?head=" + headSHA + "&base=" + baseSHA
	p.bodies = map[string]string{
		"/upload": `{"success": true, "data": {"comparison_url": "` + comparison + `",
			"alerts": {"budgets": [{"budget_name": "flash\n::error::forged", "exceeded_regions": ["FLASH"]}]}}}`,
		"/metrics": `{"success": true, "data": {"metrics_stored": ["BenchmarkAnalyze B/op"]}}`,
	}
	publishEnv(t, runEvent(t, "pull_request", "owner/repo", pr(7)))

	comment, log, err := published(t, fixtureRun(), srv.URL)
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	t.Logf("\n%s\n%s", log, comment)
	if !strings.HasPrefix(comment, defaultMarker+"\n") || !strings.Contains(comment, "✨ **MemBrowse:** [<code>pico</code>]("+comparison+")") {
		t.Errorf("the comment does not link the report:\n%s", comment)
	}
	// The exceeded budget is named beside the link, as text.
	if !strings.Contains(html.UnescapeString(comment), "(budget <code>flash\uFFFD::error::forged</code> exceeded in <code>FLASH</code>)") ||
		strings.Contains(comment, "\n::") {
		t.Errorf("the comment does not name the exceeded budget as text:\n%s", comment)
	}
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
	if !bytes.Contains(p.got[1], []byte(`"target_name":"pico"`)) || !bytes.Contains(p.got[2], []byte(`"BenchmarkAnalyze B/op"`)) {
		t.Errorf("bodies:\n%s\n%s", p.got[1], p.got[2])
	}
	if !strings.Contains(log, comparison) || !strings.Contains(log, "trying again") {
		t.Errorf("output does not report the retry and the upload:\n%s", log)
	}
	for _, line := range strings.Split(log, "\n") {
		if strings.HasPrefix(line, "::") && !strings.HasPrefix(line, "::warning::MemBrowse budget ") {
			t.Errorf("the portal's text made a workflow command: %q", line)
		}
	}
}

// TestUploadIdentity checks an upload is filed under the event's identity,
// not the one the run claims, unless memci runs outside GitHub Actions.
func TestUploadIdentity(t *testing.T) {
	// The run's ancestry starts at the merge commit it measured, which a
	// report filed under the head cannot carry.
	for _, c := range []struct {
		name     string
		event    func(t *testing.T)
		want     map[string]any // Fields of git; nil value: absent.
		ancestry bool
	}{
		{"push", func(t *testing.T) { publishEnv(t, runEvent(t, "push", "owner/repo")) },
			map[string]any{"commit_hash": headSHA, "branch_name": "feature", "repository": "owner/repo",
				"base_commit_hash": baseSHA, "pr_number": nil, "pr_name": nil, "pr_author_name": nil, "commit_message": headMessage,
				"commit_timestamp": headTime, "author_name": "Head Author", "author_email": "head@example.com"}, false},
		{"pull request", func(t *testing.T) { publishEnv(t, runEvent(t, "pull_request", "owner/repo", pr(7))) },
			map[string]any{"commit_hash": headSHA, "branch_name": "feature", "repository": "owner/repo",
				"base_commit_hash": baseSHA, "pr_number": "7", "pr_name": "title", "pr_author_name": "octocat",
				"commit_message": headMessage}, false},
		{"local", func(t *testing.T) {
			publishEnv(t, "")
			t.Setenv("GITHUB_ACTIONS", "")
			t.Setenv("GITHUB_EVENT_NAME", "")
		}, map[string]any{"commit_hash": mergeSHA, "branch_name": "spoofed", "pr_number": "999", "commit_message": "m"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, api := okPortal(t, `{}`)
			c.event(t)
			if _, log, err := published(t, fixtureRun(), api); err != nil || len(p.got) != 2 {
				t.Fatalf("%d requests, %v\n%s", len(p.got), err, log)
			}
			git := gitOf(t, p.got[0])
			for k, want := range c.want {
				if got, ok := git[k]; want == nil && ok || want != nil && got != want {
					t.Errorf("%s = %v, want %v", k, got, want)
				}
			}
			if _, ok := git["ancestry"]; ok != c.ancestry {
				t.Errorf("ancestry sent: %v, want %v", ok, c.ancestry)
			}
			// The repository is named again beside git, alike.
			var doc struct {
				Metadata struct {
					Repository struct {
						Name string `json:"name"`
					} `json:"repository"`
				} `json:"metadata"`
			}
			if err := json.Unmarshal(p.got[0], &doc); err != nil || doc.Metadata.Repository.Name != git["repository"] {
				t.Errorf("metadata.repository %q, git.repository %v, %v", doc.Metadata.Repository.Name, git["repository"], err)
			}
			if !bytes.Contains(p.got[0], []byte(`"entry_point":18446744073709551615`)) {
				t.Errorf("the analysis did not pass through exactly:\n%s", p.got[0])
			}
		})
	}
}

// TestPublishFork checks the run of a pull request from a fork is uploaded
// without a key, under the pull request and commit GitHub names, with none of
// what the run claims of the repository's history.
func TestPublishFork(t *testing.T) {
	p := &portal{statuses: map[string][]int{"/upload": {503, 200}, "/metrics": {200}}}
	srv := httptest.NewServer(p)
	defer srv.Close()
	comparison := srv.URL + "/c/1"
	p.bodies = map[string]string{"/upload": `{"success": true, "data": {"comparison_url": "` + comparison + `"}}`,
		"/metrics": `{"success": true, "data": {"metrics_stored": []}}`}
	publishEnv(t, runEvent(t, "pull_request", "stranger/repo"))
	t.Setenv("MEMBROWSE_API_KEY", "")

	r := fixtureRun()
	r.Git.Forced = true
	r.Git.Ancestry = []string{headSHA, baseSHA} // From the commit filed, as a run may claim.
	comment, log, err := publishedFork(t, r, srv.URL, "8")
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	if !strings.Contains(comment, "]("+comparison+")") {
		t.Errorf("the comment does not link the report:\n%s", comment)
	}
	if len(p.reqs) != 3 || p.reqs[1].URL.Path != "/upload" || p.reqs[2].URL.Path != "/metrics" {
		t.Fatalf("%d requests; want /upload refused once, then /upload and /metrics", len(p.reqs))
	}
	want := map[string]any{"pr_number": 8.0, "repository": "owner/repo", "fork_repository": "stranger/repo", "commit_sha": headSHA}
	for i, req := range p.reqs {
		if _, ok := req.Header["Authorization"]; ok || req.Header.Get("X-Auth-Type") != "github-tokenless" {
			t.Errorf("request %d: headers %v", i, req.Header)
		}
		var doc struct {
			Metadata struct {
				Context map[string]any `json:"github_context"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(p.got[i], &doc); err != nil || !reflect.DeepEqual(doc.Metadata.Context, want) {
			t.Errorf("request %d: github_context %v, %v, want %v", i, doc.Metadata.Context, err, want)
		}
		if c := gitOf(t, p.got[i])["commit_hash"]; c != headSHA {
			t.Errorf("request %d filed under %v, want the event's head %s", i, c, headSHA)
		}
	}
	git := gitOf(t, p.got[1])
	if git["pr_number"] != "8" || git["repository"] != "owner/repo" || git["base_commit_hash"] != baseSHA {
		t.Errorf("git %v", git)
	}
	for _, k := range []string{"ancestry", "tags", "forced", "pr_name", "pr_author_name"} {
		if v, ok := git[k]; ok {
			t.Errorf("a fork's claim was sent: %s = %v", k, v)
		}
	}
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

// TestPublishRefuses checks every refusal to upload happens before the key is
// sent, and leaves the report to post.
func TestPublishRefuses(t *testing.T) {
	for _, c := range []struct {
		name   string
		setup  func(t *testing.T)
		forkPR string
		err    string // "" for none.
	}{
		{name: "fork", setup: func(t *testing.T) {
			t.Setenv("GITHUB_EVENT_PATH", runEvent(t, "pull_request", "stranger/repo", pr(7)))
		}, err: "fork"},
		{name: "fork with key", setup: func(t *testing.T) {
			t.Setenv("GITHUB_EVENT_PATH", runEvent(t, "pull_request", "stranger/repo"))
		}, forkPR: "8", err: "MEMBROWSE_API_KEY is set"},
		{name: "fork in the measuring job", setup: func(t *testing.T) {
			t.Setenv("MEMBROWSE_API_KEY", "")
			t.Setenv("GITHUB_EVENT_NAME", "pull_request")
		}, forkPR: "8", err: "workflow_run"},
		{name: "not a fork", setup: func(t *testing.T) {
			t.Setenv("MEMBROWSE_API_KEY", "")
			t.Setenv("GITHUB_EVENT_PATH", runEvent(t, "pull_request", "owner/repo", pr(7)))
		}, forkPR: "7", err: "not from a fork"},
		{name: "bad pull request number", setup: func(t *testing.T) {
			t.Setenv("MEMBROWSE_API_KEY", "")
			t.Setenv("GITHUB_EVENT_PATH", runEvent(t, "pull_request", "stranger/repo"))
		}, forkPR: "x", err: "not a pull request number"},
		{name: "measuring job", setup: func(t *testing.T) { t.Setenv("GITHUB_EVENT_NAME", "pull_request") }, err: "workflow_run"},
		{name: "no key", setup: func(t *testing.T) { t.Setenv("MEMBROWSE_API_KEY", "") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, api := okPortal(t, `{}`)
			publishEnv(t, runEvent(t, "push", "owner/repo"))
			c.setup(t)
			comment, _, err := publishedFork(t, fixtureRun(), api, c.forkPR)
			if c.err == "" && err != nil || c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
				t.Errorf("error %v, want one saying %q", err, c.err)
			}
			if len(p.reqs) != 0 {
				t.Errorf("%d requests sent", len(p.reqs))
			}
			if !strings.HasPrefix(comment, defaultMarker) || strings.Contains(comment, "MemBrowse") {
				t.Errorf("comment:\n%s", comment)
			}
		})
	}
}

// TestPublishUnreadable checks a memci.json that does not read is neither
// uploaded nor rendered.
func TestPublishUnreadable(t *testing.T) {
	for name, setup := range map[string]func(path string) error{
		"link": func(path string) error { return os.Symlink("/etc/passwd", path) },
		"forged": func(path string) error {
			return os.WriteFile(path, bytes.Replace(encodeRun(t, fixtureRun()), []byte(`"name":"pico",`), []byte(`"name":"pico","token":"x",`), 1), 0o644)
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, api := okPortal(t, `{}`)
			publishEnv(t, runEvent(t, "push", "owner/repo"))
			dir := t.TempDir()
			cfg := config{publish: filepath.Join(dir, "memci.json"), out: filepath.Join(dir, "comment.md"), membrowseURL: api}
			if err := setup(cfg.publish); err != nil {
				t.Skip(err)
			}
			if err := publish(cfg, io.Discard); err == nil {
				t.Error("published")
			}
			if _, err := os.Stat(cfg.out); !os.IsNotExist(err) || len(p.reqs) != 0 {
				t.Errorf("wrote a comment (%v) or sent %d requests", err, len(p.reqs))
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
		r := fixtureRun()
		r.Bench = nil
		comment, _, err := published(t, r, srv.URL)
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), c.err) || len(p.reqs) != c.tries {
			t.Errorf("HTTP %d: %v after %d tries, want %q after %d", c.status, err, len(p.reqs), c.err, c.tries)
		}
		// The report is still posted, without the link.
		if !strings.HasPrefix(comment, defaultMarker) || strings.Contains(comment, "MemBrowse") {
			t.Errorf("HTTP %d: comment:\n%s", c.status, comment)
		}
	}
}

// TestPublishForkRefused checks the portal's reason for refusing a fork's
// upload is reported, not a key there is none of.
func TestPublishForkRefused(t *testing.T) {
	p := &portal{statuses: map[string][]int{"/upload": {401}},
		bodies: map[string]string{"/upload": `{"success": false, "error": "PR validation failed"}`}}
	srv := httptest.NewServer(p)
	defer srv.Close()
	publishEnv(t, runEvent(t, "pull_request", "stranger/repo"))
	t.Setenv("MEMBROWSE_API_KEY", "")
	r := fixtureRun()
	r.Bench = nil
	comment, _, err := publishedFork(t, r, srv.URL, "8")
	if err == nil || !strings.Contains(err.Error(), `HTTP 401: "PR validation failed"`) {
		t.Error(err)
	}
	if !strings.HasPrefix(comment, defaultMarker) {
		t.Errorf("comment:\n%s", comment)
	}
}

// TestPublishLinks checks which of the portal's answers the comment links.
func TestPublishLinks(t *testing.T) {
	for _, c := range []struct {
		name, data, want string
		warn             bool
	}{
		{"deferred", `{"status": "deferred", "reason": "parent_not_yet_available"}`,
			"\n✨ **MemBrowse:** <code>pico</code> queued until its base commit has a report\n", false},
		{"elsewhere", `{"comparison_url": "https://membrowse.example/c/1"}`, "", true},
		{"script", `{"comparison_url": "javascript:alert(1)"}`, "", true},
		{"no link", `{}`, "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, api := okPortal(t, c.data)
			publishEnv(t, runEvent(t, "push", "owner/repo"))
			comment, log, err := published(t, fixtureRun(), api)
			if err != nil {
				t.Fatal(err)
			}
			if c.want == "" && strings.Contains(comment, "MemBrowse") || c.want != "" && !strings.Contains(comment, c.want) {
				t.Errorf("comment:\n%s\nwant %q", comment, c.want)
			}
			if warned := strings.Contains(log, "::warning::"); warned != c.warn {
				t.Errorf("warned %v:\n%s", warned, log)
			}
		})
	}
}

func TestBenchMetrics(t *testing.T) {
	b := &Benchmarks{Module: "example.com/m", Results: []BenchResult{
		{Package: "example.com/m", Name: "BenchmarkB", BytesHead: ptr(0.0), AllocsHead: ptr(0.0)},
		{Package: "example.com/m", Name: "Benchmark" + strings.Repeat("X", 100), AllocsHead: ptr(3.0)},
		{Package: "example.com/m/pkg", Name: "BenchmarkA", BytesBase: ptr(9.0), BytesHead: ptr(11.0), AllocsHead: ptr(1.0)},
		{Package: "example.com/m/pkg", Name: "BenchmarkGone", BytesBase: ptr(9.0), AllocsBase: ptr(1.0)},
	}}
	var log strings.Builder
	reqs := benchMetrics(b, "fw", membrowse.Hash{1}, &log)
	if len(reqs) != 1 {
		t.Fatalf("%d requests", len(reqs))
	}
	r := &reqs[0]
	var names []string
	for i := range r.Len() {
		names = append(names, string(r.Metric(i).Name())+"="+string(r.Metric(i).Unit()))
	}
	// The name too long for the portal is left out, and so is what the head
	// did not measure; the rest come in order.
	want := "BenchmarkB B/op=B/op,BenchmarkB allocs/op=allocs/op,pkg.BenchmarkA B/op=B/op,pkg.BenchmarkA allocs/op=allocs/op"
	if got := strings.Join(names, ","); got != want {
		t.Errorf("metrics %s\nwant    %s", got, want)
	}
	if v := r.Metric(2).Value; v != 11 {
		t.Errorf("head's median %v", v)
	}
	if r.Target != "fw" || r.Commit != (membrowse.Hash{1}) || !strings.Contains(log.String(), "leaving out") {
		t.Errorf("target %q commit %v, log %q", r.Target, r.Commit, log.String())
	}

	// The portal's limit per request splits the metrics.
	many := &Benchmarks{Module: "m"}
	for i := range 150 {
		many.Results = append(many.Results, BenchResult{Package: "m", Name: "Benchmark" + strconv.Itoa(i), BytesHead: ptr(1.0), AllocsHead: ptr(1.0)})
	}
	reqs = benchMetrics(many, "fw", membrowse.Hash{}, io.Discard)
	if len(reqs) != 2 || reqs[0].Len() != membrowse.MaxMetrics || reqs[1].Len() != 300-membrowse.MaxMetrics {
		t.Errorf("%d requests", len(reqs))
	}
	// Metrics are filed under a target: with none, there are none.
	if reqs := benchMetrics(many, "", membrowse.Hash{}, io.Discard); len(reqs) != 0 {
		t.Errorf("%d requests without a target", len(reqs))
	}
}

func TestPortalLink(t *testing.T) {
	api, _ := url.Parse("https://api.membrowse.com")
	for _, c := range []struct {
		link string
		ok   bool
	}{
		{"https://membrowse.com/acme/fw/compare?head=" + headSHA + "&base=" + baseSHA, true},
		{"https://api.membrowse.com/c/1", true},
		{"https://app.membrowse.com/c/1#regions", true},
		{"https://MEMBROWSE.com/c/1", true},
		{"http://membrowse.com/c/1", false}, // The API is reached over https.
		{"https://membrowse.com.example/c/1", false},
		{"https://evilmembrowse.com/c/1", false},
		{"https://example.com/?u=https://membrowse.com", false},
		{"https://user@membrowse.com/c/1", false},
		{"javascript:alert(1)", false},
		{"//membrowse.com/c/1", false},
		{"https://membrowse.com/c/1)[x](https://example.com", false},
		{"https://membrowse.com/c/<b>", false},
		{"https://membrowse.com/c/1 x", false},
		{"https://membrowse.com/c/1\n::error::x", false},
		{"https://membrowse.com/c/\u00e9", false},
		{"", false},
	} {
		if got, ok := portalLink(c.link, api); ok != c.ok || ok && got != c.link {
			t.Errorf("portalLink(%q) = %q, %v; want ok %v", c.link, got, ok, c.ok)
		}
	}
	local, _ := url.Parse("http://127.0.0.1:8080")
	if _, ok := portalLink("http://127.0.0.1:9090/c/1", local); !ok {
		t.Error("an http API's own host refused")
	}
}

// TestRenderInert renders a run whose every string a change could choose
// is hostile, and checks the report holds none of it as Markdown or HTML.
func TestRenderInert(t *testing.T) {
	const evil = "x|y\\|z `@owner` [a](https://evil.example) www.evil.example #1 <!-- --> <b>*_~\n## h"
	r := fixtureRun()
	r.Title, r.BaseRef, r.HeadRef = evil, evil, evil
	r.Kind = "symbol"
	r.Targets[0].Name = evil
	r.Targets[0].Mem = false
	r.Targets[0].Build = evil
	r.Targets[0].Regions[0].Name = evil
	r.Targets[0].Changes = append(r.Targets[0].Changes, ChangeRun{Name: evil, Section: evil, Base: 1})
	r.Targets[1].Name = evil + "2"
	r.Targets[1].Head = 11
	r.Targets = append(r.Targets, TargetRun{Name: evil + "3", HeadOnly: true})
	r.Bench.Module = ""
	r.Bench.Results = append(r.Bench.Results, BenchResult{Package: evil, Name: evil, AllocsBase: ptr(1.0), AllocsHead: ptr(2.0)})
	if err := r.check(); err == nil {
		t.Fatal("a target name with a newline passed")
	}
	var b strings.Builder
	if err := render(&b, r, nil); err != nil {
		t.Fatal(err)
	}
	got := b.String()
	t.Logf("\n%s", got)
	// What is left once the character references are gone is markup, and
	// must be memci's alone.
	markup := regexp.MustCompile(`&#[0-9]+;`).ReplaceAllString(got, "")
	for _, bad := range []string{"@owner", "](", "evil.example", "<b>", "## h", "#1", "`", "*_", "~", "\\", "&"} {
		if strings.Contains(markup, bad) {
			t.Errorf("the report holds %q", bad)
		}
	}
	if strings.Count(got, "<!--") != 1 || !strings.HasPrefix(got, defaultMarker) {
		t.Error("the report holds a comment other than its marker")
	}
	assertRectangular(t, got)
	// All of it is shown, as text.
	text := html.UnescapeString(got)
	shown := strings.ReplaceAll(evil, "\n", "\uFFFD")
	if n := strings.Count(text, "<code>"+shown); n < 6 {
		t.Errorf("the hostile text is shown %d times", n)
	}
}

func TestLiteral(t *testing.T) {
	for _, c := range []struct{ s, want string }{
		{"pico", "<code>pico</code>"},
		{"a b", "<code>a b</code>"},
		{"@o|x", "<code>&#64;o&#124;x</code>"},
		{"a\nb\x7f", "<code>a\uFFFDb\uFFFD</code>"},
		{"é\xff", "<code>é\uFFFD</code>"},
	} {
		if got := literal(c.s); got != c.want {
			t.Errorf("literal(%q) = %q, want %q", c.s, got, c.want)
		}
	}
	for c := rune(0x20); c < 0x7f; c++ {
		s := string(c)
		if got := literal(s); html.UnescapeString(got) != "<code>"+s+"</code>" {
			t.Errorf("literal(%q) = %q", s, got)
		}
	}
}
