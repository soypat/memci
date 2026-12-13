package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/soypat/memci/membrowse"
)

// gitEnv isolates git from the machine's configuration, as a CI runner's
// fresh home would.
func gitEnv(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, k := range []string{"GIT_AUTHOR", "GIT_COMMITTER"} {
		t.Setenv(k+"_NAME", "t")
		t.Setenv(k+"_EMAIL", "t@example.com")
		t.Setenv(k+"_DATE", "2026-01-01T00:00:00Z")
	}
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// commits appends n empty commits to HEAD of the repository at dir, each with
// its first parent the one before, and returns them newest first.
func commits(t *testing.T, dir string, n int) []string {
	t.Helper()
	tree := gitRun(t, dir, "hash-object", "-t", "tree", "-w", "--stdin")
	var line []string
	parent, _ := exec.Command("git", "-C", dir, "rev-parse", "--verify", "-q", "HEAD").Output()
	p := strings.TrimSpace(string(parent))
	for i := range n {
		args := []string{"commit-tree", tree, "-m", "c" + strconv.Itoa(i)}
		if p != "" {
			args = append(args, "-p", p)
		}
		p = gitRun(t, dir, args...)
		line = append(line, p)
	}
	gitRun(t, dir, "update-ref", "HEAD", p)
	slices.Reverse(line)
	return line
}

// origin makes a repository whose main branch is a line of n commits ending in
// a merge of a side branch, and whose other branch holds a commit main lacks.
// It returns the repository, main's first-parent line, the side commit and the
// other branch's commit.
func origin(t *testing.T, n int) (dir string, line []string, side, other string) {
	t.Helper()
	gitEnv(t)
	dir = t.TempDir()
	gitRun(t, dir, "init", "-q", "-b", "main")
	base := commits(t, dir, n-1)
	tree := gitRun(t, dir, "hash-object", "-t", "tree", "-w", "--stdin")
	side = gitRun(t, dir, "commit-tree", tree, "-m", "side", "-p", base[len(base)-1])
	merge := gitRun(t, dir, "commit-tree", tree, "-m", "merge", "-p", base[0], "-p", side)
	gitRun(t, dir, "update-ref", "refs/heads/main", merge)
	other = gitRun(t, dir, "commit-tree", tree, "-m", "other", "-p", merge)
	gitRun(t, dir, "update-ref", "refs/heads/other", other)
	return dir, append([]string{merge}, base...), side, other
}

// clone clones the main branch of the repository at src as actions/checkout
// does, at depth 1 unless full.
func clone(t *testing.T, src string, full bool) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "checkout")
	args := []string{"clone", "-q", "--single-branch", "-b", "main"}
	if !full {
		args = append(args, "--depth=1")
	}
	gitRun(t, ".", append(args, "file://"+src, dst)...)
	return dst
}

func TestAncestryLine(t *testing.T) {
	src, line, side, other := origin(t, 30)
	for _, c := range []struct {
		name   string
		full   bool
		commit string
		want   []string
	}{
		{"shallow", false, line[0], line},
		{"full", true, line[0], line},
		// The workflow_run job checks out the default branch, not the commit.
		{"elsewhere shallow", false, other, append([]string{other}, line...)},
		{"elsewhere full", true, other, append([]string{other}, line...)},
		{"uppercase", false, strings.ToUpper(line[3]), line[3:]},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := ancestrySource{dir: clone(t, src, c.full)}
			got := s.line(c.commit)
			if !slices.Equal(got, c.want) {
				t.Errorf("got %d commits %v\nwant %d %v", len(got), got, len(c.want), c.want)
			}
			if slices.Contains(got, side) {
				t.Error("the line holds a second parent")
			}
		})
	}
	s := ancestrySource{dir: clone(t, src, false)}
	for _, bad := range []string{"", "main", "HEAD", line[0][:39], strings.Repeat("0", 40)} {
		if got := s.line(bad); got != nil {
			t.Errorf("%q: %v", bad, got)
		}
	}
}

func TestAncestryLineCapped(t *testing.T) {
	src, line, _, _ := origin(t, membrowse.MaxAncestry+20)
	got := ancestrySource{dir: clone(t, src, false)}.line(line[0])
	if !slices.Equal(got, line[:membrowse.MaxAncestry]) {
		t.Errorf("got %d commits, want the newest %d", len(got), membrowse.MaxAncestry)
	}
}

// githubAPI is a fake of GitHub's commit listing over the commits of parents,
// newest first, a page of 100 at a time.
type githubAPI struct {
	order   []string
	parents map[string][]string
	token   string
	reqs    int
}

func (g *githubAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.reqs++
	if r.Header.Get("Authorization") != "Bearer "+g.token || r.URL.Path != "/repos/owner/repo/commits" {
		w.WriteHeader(404)
		return
	}
	start := slices.Index(g.order, r.URL.Query().Get("sha"))
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	type ref struct {
		SHA string `json:"sha"`
	}
	type commit struct {
		SHA     string `json:"sha"`
		Parents []ref  `json:"parents"`
	}
	list := []commit{}
	if start >= 0 {
		for _, sha := range g.order[min(start+(page-1)*100, len(g.order)):min(start+page*100, len(g.order))] {
			c := commit{SHA: sha, Parents: []ref{}}
			for _, p := range g.parents[sha] {
				c.Parents = append(c.Parents, ref{p})
			}
			list = append(list, c)
		}
	}
	json.NewEncoder(w).Encode(list)
}

// fakeHistory is a first-parent line of n commits, newest first, with a
// side commit merged into the newest, listed as GitHub orders commits.
func fakeHistory(n int) (api *githubAPI, line []string, side string) {
	api = &githubAPI{parents: map[string][]string{}, token: "gh-token"}
	for i := range n {
		line = append(line, fmt.Sprintf("%040x", 0xa000+i))
	}
	side = fmt.Sprintf("%040x", 0xb000)
	for i, sha := range line {
		if i+1 < len(line) {
			api.parents[sha] = []string{line[i+1]}
		}
	}
	api.parents[line[0]] = []string{line[1], side}
	api.parents[side] = []string{line[2]}
	api.order = append([]string{line[0], side}, line[1:]...)
	return api, line, side
}

func TestAncestryAPI(t *testing.T) {
	gitEnv(t)
	api, line, side := fakeHistory(150)
	srv := httptest.NewServer(api)
	defer srv.Close()
	// Not a checkout: neither git nor a fetch can help.
	s := ancestrySource{dir: t.TempDir(), api: srv.URL, repo: "owner/repo", token: api.token, out: io.Discard}
	got := s.line(line[0])
	if !slices.Equal(got, line) || slices.Contains(got, side) {
		t.Errorf("got %d commits, want the %d of the first-parent line", len(got), len(line))
	}
	if api.reqs != 2 {
		t.Errorf("%d requests, want both pages", api.reqs)
	}

	// Two pages hold 200 commits, less one the side branch takes.
	api, line, _ = fakeHistory(300)
	srv2 := httptest.NewServer(api)
	defer srv2.Close()
	s.api = srv2.URL
	if got := s.line(line[0]); !slices.Equal(got, line[:199]) {
		t.Errorf("got %d commits, want the 199 two pages hold", len(got))
	}

	s.token = "wrong"
	if got := s.line(line[0]); got != nil {
		t.Errorf("refused API: %v", got)
	}
	s.api = ""
	if got := s.line(line[0]); got != nil {
		t.Errorf("no API: %v", got)
	}
}

// The checkout's line wins over a shorter one from the API, and the API is
// not asked when the checkout's suffices.
func TestAncestryPrefersCheckout(t *testing.T) {
	src, line, _, _ := origin(t, 10)
	api, _, _ := fakeHistory(5)
	srv := httptest.NewServer(api)
	defer srv.Close()
	s := ancestrySource{dir: clone(t, src, false), api: srv.URL, repo: "owner/repo", token: api.token}
	if got := s.line(line[0]); !slices.Equal(got, line) || api.reqs != 0 {
		t.Errorf("got %v after %d API requests", got, api.reqs)
	}
}
