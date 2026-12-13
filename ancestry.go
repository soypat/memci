package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/soypat/memci/internal"
	"github.com/soypat/memci/internal/jsonx"
	"github.com/soypat/memci/membrowse"
)

// The portal uses an upload's ancestry, the first-parent line from the
// reported commit, to link a report past commits that were never measured. It
// ignores a line that does not start at the reported commit.
//
// The measuring job cannot give the right one: it checks out GitHub's merge of
// a pull request rather than its head, at depth 1. So memci -membrowse-upload,
// which knows the commit from GitHub's event, collects the line itself, as the
// membrowse CLI does: from the publish job's checkout, deepened by a fetch of
// that one commit, and failing that from GitHub's REST API. Collecting it is
// best effort and never fails an upload; a line it cannot vouch for is left
// out.

// Bounds on collecting the line, which must never stall an upload.
const (
	ancestryFetchTimeout = 2 * time.Minute
	ancestryHTTPTimeout  = 15 * time.Second
	ancestryAPIPages     = 2       // Of 100 commits each.
	ancestryAPIMaxPage   = 8 << 20 // A page lists whole commits, messages and all.
)

// ancestrySource collects first-parent lines. The zero value walks the
// checkout in the working directory and its remote origin, without
// credentials and without the API.
type ancestrySource struct {
	dir string // Git checkout to walk; "" for the working directory.
	// server is the git server's origin, such as "https://github.com", and
	// token a token it accepts. With both, a fetch from it authenticates, as
	// a private repository needs: the publish job's checkout keeps no
	// credentials.
	server, token string
	// api is the REST API's origin, such as "https://api.github.com", and repo
	// the repository there, "owner/repo". Without them, or token, there is no
	// API fallback.
	api, repo string
	out       io.Writer // Where to say why a line came out short; nil: nowhere.
}

// sourceFromEnv returns the source a GitHub Actions job has: its checkout, its
// server and API, and the token in GH_TOKEN or GITHUB_TOKEN.
func sourceFromEnv(repo string, out io.Writer) ancestrySource {
	token := os.Getenv("GH_TOKEN")
	if token == "" {
		token = os.Getenv("GITHUB_TOKEN")
	}
	return ancestrySource{
		server: strings.TrimSuffix(os.Getenv("GITHUB_SERVER_URL"), "/"),
		api:    strings.TrimSuffix(os.Getenv("GITHUB_API_URL"), "/"),
		token:  token,
		repo:   repo,
		out:    out,
	}
}

// line returns the first-parent line from commit, newest first and starting
// at commit, of at most [membrowse.MaxAncestry] commits; nil if it can learn
// none.
//
// The checkout's own history is final when it is long enough or not shallow.
// Otherwise the commit is fetched, deepening a shallow checkout to the line's
// length, and failing that the API is asked. The longest line found wins.
func (s ancestrySource) line(commit string) []string {
	commit = strings.ToLower(commit)
	if !isHex40(commit) {
		return nil
	}
	line := s.revList(commit)
	shallow := s.shallow()
	if len(line) >= membrowse.MaxAncestry || len(line) > 0 && !shallow {
		return line
	}
	if err := s.fetch(commit, shallow); err != nil {
		s.logf("fetching the history of %s: %v", commit, err)
	} else {
		if deeper := s.revList(commit); len(deeper) > len(line) {
			line = deeper
		}
		if len(line) >= membrowse.MaxAncestry || len(line) > 0 && !s.shallow() {
			return line
		}
	}
	api, err := s.apiLine(commit)
	if err != nil {
		s.logf("reading the history of %s from the API: %v", commit, err)
	}
	if len(api) > len(line) {
		line = api
	}
	return line
}

func (s ancestrySource) logf(format string, args ...any) {
	if s.out != nil {
		fmt.Fprintf(s.out, "memci: ancestry: "+format+"\n", args...)
	}
}

// git runs git in the checkout. Its standard error is kept out of the log,
// which a failed walk of a shallow checkout would only clutter; the error
// carries the gist.
func (s ancestrySource) git(ctx context.Context, env []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = s.dir
	// Never wait on a credential prompt.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	cmd.Env = append(cmd.Env, env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if i := strings.IndexByte(msg, '\n'); i >= 0 {
			msg = msg[:i]
		}
		return nil, fmt.Errorf("git %s: %v: %s", args[0], err, truncate(msg, 200))
	}
	return out, nil
}

// revList returns the line git can walk from commit with the objects at hand.
func (s ancestrySource) revList(commit string) []string {
	out, err := s.git(context.Background(), nil, "rev-list", "--first-parent",
		"--max-count="+strconv.Itoa(membrowse.MaxAncestry), commit)
	if err != nil {
		return nil
	}
	line := strings.Fields(string(out))
	for _, h := range line {
		if !isHex40(h) {
			return nil
		}
	}
	if len(line) == 0 || line[0] != commit {
		return nil
	}
	return line
}

// shallow reports whether the checkout is shallow, so that a short line may
// be cut short rather than reach the first commit.
func (s ancestrySource) shallow() bool {
	out, err := s.git(context.Background(), nil, "rev-parse", "--is-shallow-repository")
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

// fetch fetches commit and, in a shallow checkout, the line leading to it. A
// full checkout fetches it whole, since a depth would make it shallow. Only
// FETCH_HEAD is written; no branch or tag moves.
func (s ancestrySource) fetch(commit string, shallow bool) error {
	args := []string{"fetch", "--no-tags", "--quiet"}
	if shallow {
		args = append(args, "--depth="+strconv.Itoa(membrowse.MaxAncestry))
	}
	args = append(args, "origin", commit)
	var env []string
	if s.server != "" && s.token != "" {
		// As actions/checkout authenticates, but by environment rather than a
		// config file or the command line, so the token is neither kept nor
		// shown in a process listing.
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + s.token))
		env = []string{
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=http." + s.server + "/.extraheader",
			"GIT_CONFIG_VALUE_0=AUTHORIZATION: basic " + basic,
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), ancestryFetchTimeout)
	defer cancel()
	_, err := s.git(ctx, env, args...)
	return err
}

// apiLine rebuilds the line from GitHub's commit listing, which is not
// first-parent only: each commit's first parent is followed through the pages
// read.
func (s ancestrySource) apiLine(commit string) ([]string, error) {
	if s.api == "" || s.repo == "" || s.token == "" {
		return nil, nil
	}
	var c internal.HTTPClient
	c.Configure(internal.HTTPClientConfig{
		RawBuf:         make([]byte, 32<<10),
		NumHeaderKVCap: 64,
		DialTimeout:    ancestryHTTPTimeout,
	})
	if err := c.SetOrigin(s.api); err != nil {
		return nil, err
	}
	defer c.Close()
	parent := make(map[string]string)
	var body []byte
	for page := 1; page <= ancestryAPIPages; page++ {
		target := "/repos/" + s.repo + "/commits?per_page=100&sha=" + commit + "&page=" + strconv.Itoa(page)
		var err error
		body, err = apiGet(&c, target, s.token, body[:0])
		if err != nil {
			return nil, err
		}
		var commits []struct {
			SHA     string `json:"sha"`
			Parents []struct {
				SHA string `json:"sha"`
			} `json:"parents"`
		}
		if err := jsonx.Decode(body, &commits, 0); err != nil {
			return nil, err
		}
		for _, cm := range commits {
			sha := strings.ToLower(cm.SHA)
			if !isHex40(sha) {
				continue
			}
			parent[sha] = ""
			if len(cm.Parents) > 0 {
				if p := strings.ToLower(cm.Parents[0].SHA); isHex40(p) {
					parent[sha] = p
				}
			}
		}
		if len(commits) < 100 {
			break
		}
	}
	var line []string
	for cur := commit; cur != "" && len(line) < membrowse.MaxAncestry; {
		p, ok := parent[cur]
		if !ok {
			break
		}
		line = append(line, cur)
		cur = p
	}
	return line, nil
}

func apiGet(c *internal.HTTPClient, target, token string, dst []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), ancestryHTTPTimeout)
	defer cancel()
	c.NewRequest("GET", target)
	if !c.SetHeader("Accept", "application/vnd.github+json") || !c.SetHeader("Authorization", "Bearer "+token) ||
		!c.SetHeader("User-Agent", "memci") || !c.SetHeader("X-GitHub-Api-Version", "2022-11-28") {
		return nil, internal.ErrRequestTooLarge
	}
	status, err := c.Do(ctx, nil)
	if err != nil {
		return nil, err
	}
	dst, err = c.AppendBody(dst, ancestryAPIMaxPage)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		return nil, fmt.Errorf("HTTP %d", status)
	}
	return dst, nil
}

// isHex40 reports whether s is a full commit hash in lowercase, as git prints
// them and the portal keys its commit graph.
func isHex40(s string) bool {
	_, err := membrowse.ParseHash(s)
	return err == nil && strings.ToLower(s) == s
}
