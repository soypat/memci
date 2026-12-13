package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/soypat/memci/internal"
	"github.com/soypat/memci/internal/jsonx"
	"github.com/soypat/memci/membrowse"
)

// This file is memci -membrowse-upload DIR: it sends the MemBrowse request
// bodies a measuring run wrote to -membrowse-dir. memci/publish runs it in a
// workflow_run job, after the measuring job is done. That job ran PR code and
// produced DIR, so everything in it is data from an untrusted source:
//
//   - The API key is read from MEMBROWSE_API_KEY alone, never a flag, and is
//     never printed.
//   - In GitHub Actions it runs from a workflow_run job only, and refuses a run
//     from a fork: the project's key does not vouch for a stranger's build.
//   - Which commit, branch and pull request a body is filed under comes from
//     the event GitHub wrote, not from the body, and so do the commit's
//     message, author and time, and the pull request's title and author when
//     memci/publish could ask GitHub for them. The body's base commit is kept:
//     the measuring run read it from the checkout it built, GitHub's merge of
//     the pull request, whose first parent the event does not name. Its forced
//     flag is kept for the first attempt of a push run only.
//   - A body holds the fields upload.md documents and nothing else, in files
//     of bounded number and size.

const (
	maxUploadFiles = 256
	maxUploadSize  = 64 << 20
	maxResponse    = 1 << 20
	maxTargetName  = 256
)

// retryWaits are the pauses between tries of a request the portal could not
// take yet, as the membrowse CLI makes them.
var retryWaits = []time.Duration{10 * time.Second, 30 * time.Second, 60 * time.Second, 120 * time.Second}

// Fields of the request bodies, as local/upload.md and local/metrics.md
// document them.
var (
	uploadKeys      = []string{"metadata", "memory_analysis"}
	uploadMetaKeys  = []string{"target_name", "analysis_version", "identical", "build_failed", "git"}
	uploadGitKeys   = []string{"commit_hash", "commit_message", "commit_timestamp", "base_commit_hash", "branch_name", "repository", "default_branch", "author_name", "author_email", "pr_number", "pr_name", "forced", "tags", "ancestry"}
	metricsKeys     = []string{"metadata", "metrics"}
	metricsMetaKeys = []string{"target_name", "git"}
	metricsGitKeys  = []string{"commit_hash"}
)

// identity is what a body is filed under at the portal, as GitHub tells it.
type identity struct {
	commit        string
	branch        string
	repository    string
	defaultBranch string
	pr            int // 0: not a pull request.
	// prName and prAuthor are the pull request's title and author's login,
	// from GitHub's API by way of memci/publish. "" keeps the body's title and
	// sends no author.
	prName, prAuthor string
	// The commit's details, from the event's head_commit. message is "" when
	// the event has none for the commit, and the body's are kept.
	message, timestamp, authorName, authorEmail string
	// push and firstAttempt describe the run: the first attempt of a push run
	// is the only one whose forced flag stands.
	push, firstAttempt bool
}

// runIdentity reads the identity of the run that wrote the bodies from the
// workflow_run event at path. It refuses a run from a fork, and a run of an
// event other than push and pull_request.
//
// A pull request run measured GitHub's merge of the head into the base, so its
// bodies are filed under the head commit, with that commit's details. Their
// parent stays the merge's first parent, the base the run built; the
// event's pull request base is where the branch started, which the base
// branch may have moved on from.
func runIdentity(path string) (identity, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return identity{}, fmt.Errorf("reading the workflow_run event: %w", err)
	}
	var ev struct {
		WorkflowRun struct {
			Event          string `json:"event"`
			HeadSHA        string `json:"head_sha"`
			HeadBranch     string `json:"head_branch"`
			RunAttempt     int    `json:"run_attempt"`
			HeadRepository struct {
				FullName string `json:"full_name"`
			} `json:"head_repository"`
			HeadCommit *struct {
				ID        string `json:"id"`
				Message   string `json:"message"`
				Timestamp string `json:"timestamp"`
				Author    struct {
					Name  string `json:"name"`
					Email string `json:"email"`
				} `json:"author"`
			} `json:"head_commit"`
			PullRequests []struct {
				Number int `json:"number"`
			} `json:"pull_requests"`
		} `json:"workflow_run"`
		Repository struct {
			FullName      string `json:"full_name"`
			DefaultBranch string `json:"default_branch"`
		} `json:"repository"`
	}
	if err := jsonx.Decode(data, &ev, 0); err != nil {
		return identity{}, fmt.Errorf("reading the workflow_run event: %w", err)
	}
	run := &ev.WorkflowRun
	switch {
	case run.HeadSHA == "" || ev.Repository.FullName == "":
		return identity{}, errors.New("the event is not a workflow_run event")
	case !strings.EqualFold(run.HeadRepository.FullName, ev.Repository.FullName):
		return identity{}, fmt.Errorf("refusing to upload a run from the fork %q", run.HeadRepository.FullName)
	case run.Event != "push" && run.Event != "pull_request":
		return identity{}, fmt.Errorf("refusing to upload a run of a %q event; only push and pull_request runs are uploaded", run.Event)
	}
	head, err := membrowse.ParseHash(run.HeadSHA)
	if err != nil {
		return identity{}, fmt.Errorf("workflow_run head_sha: %w", err)
	}
	id := identity{
		commit:        head.String(),
		branch:        run.HeadBranch,
		repository:    ev.Repository.FullName,
		defaultBranch: ev.Repository.DefaultBranch,
		push:          run.Event == "push",
		firstAttempt:  run.RunAttempt == 1,
	}
	if c := run.HeadCommit; c != nil && strings.EqualFold(c.ID, run.HeadSHA) && c.Message != "" {
		if ts, err := time.Parse(time.RFC3339, c.Timestamp); err == nil {
			id.message, id.timestamp = c.Message, ts.Format(time.RFC3339)
			id.authorName, id.authorEmail = c.Author.Name, c.Author.Email
		}
	}
	if run.Event == "pull_request" && len(run.PullRequests) > 0 {
		id.pr = run.PullRequests[0].Number
	}
	return id, nil
}

// maxPRText bounds the pull request title and author memci/publish passes on.
// GitHub's own limits are lower.
const maxPRText = 1024

// prDetails sets id's pull request title and author from MEMCI_PR_TITLE and
// MEMCI_PR_AUTHOR, which memci/publish reads from GitHub's API. A value that
// is empty, too long or holds a control character is not used.
func (id *identity) prDetails() {
	ok := func(s string) bool {
		return s != "" && len(s) <= maxPRText && !strings.ContainsFunc(s, func(r rune) bool { return r < ' ' || r == 0x7f })
	}
	if id.pr == 0 {
		return
	}
	if v := os.Getenv("MEMCI_PR_TITLE"); ok(v) {
		id.prName = v
	}
	if v := os.Getenv("MEMCI_PR_AUTHOR"); ok(v) {
		id.prAuthor = v
	}
}

// object decodes data as a JSON object holding no key outside allowed.
func object(data []byte, what string, allowed []string) (map[string]json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if err := jsonx.Decode(data, &obj, 0); err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if obj == nil {
		return nil, fmt.Errorf("%s: not an object", what)
	}
	for k := range obj {
		if !slices.Contains(allowed, k) {
			return nil, fmt.Errorf("%s: unexpected field %q", what, k)
		}
	}
	return obj, nil
}

// targetName returns the target_name of metadata, checked to be one memci
// could have written.
func targetName(meta map[string]json.RawMessage) (string, error) {
	var name string
	if err := json.Unmarshal(meta["target_name"], &name); err != nil || name == "" || len(name) > maxTargetName {
		return "", errors.New("metadata: target_name missing or not a short string")
	}
	for _, r := range name {
		if r < ' ' || r == 0x7f {
			return "", errors.New("metadata: target_name holds a control character")
		}
	}
	return name, nil
}

// isObject reports whether raw is a JSON object.
func isObject(raw json.RawMessage) bool {
	var obj map[string]json.RawMessage
	return jsonx.Decode(raw, &obj, 0) == nil && obj != nil
}

// isHash reports whether raw is a JSON string holding a commit hash.
func isHash(raw json.RawMessage) bool {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return false
	}
	_, err := membrowse.ParseHash(s)
	return err == nil
}

func setString(obj map[string]json.RawMessage, key, value string) {
	b, _ := json.Marshal(value)
	obj[key] = b
}

// isBool reports whether raw is a JSON boolean.
func isBool(raw json.RawMessage) bool {
	return string(raw) == "true" || string(raw) == "false"
}

// rewriteUpload checks an /upload body and, with id, files it under id. It
// returns the body to send and its target's name.
func rewriteUpload(body []byte, id *identity) ([]byte, string, error) {
	top, err := object(body, "upload body", uploadKeys)
	if err != nil {
		return nil, "", err
	}
	meta, err := object(top["metadata"], "metadata", uploadMetaKeys)
	if err != nil {
		return nil, "", err
	}
	target, err := targetName(meta)
	if err != nil {
		return nil, "", err
	}
	gitRaw := meta["git"]
	if gitRaw == nil {
		gitRaw = json.RawMessage("{}")
	}
	git, err := object(gitRaw, "metadata.git", uploadGitKeys)
	if err != nil {
		return nil, "", err
	}
	if id != nil {
		setString(git, "commit_hash", id.commit)
		setString(git, "repository", id.repository)
		if id.branch != "" {
			setString(git, "branch_name", id.branch)
		}
		if id.defaultBranch != "" {
			setString(git, "default_branch", id.defaultBranch)
		}
		if id.message != "" {
			setString(git, "commit_message", id.message)
			setString(git, "commit_timestamp", id.timestamp)
			setString(git, "author_name", id.authorName)
			setString(git, "author_email", id.authorEmail)
		}
		if id.pr > 0 {
			setString(git, "pr_number", strconv.Itoa(id.pr))
			if id.prName != "" {
				setString(git, "pr_name", id.prName)
			}
			if id.prAuthor != "" {
				setString(git, "pr_author_name", id.prAuthor)
			}
		} else {
			delete(git, "pr_number")
			delete(git, "pr_name")
		}
	}
	if f, ok := git["forced"]; ok && !isBool(f) {
		return nil, "", errors.New("metadata.git: forced is not a boolean")
	}
	if id != nil && !(id.push && id.firstAttempt) {
		delete(git, "forced")
	}
	if !isHash(git["commit_hash"]) {
		return nil, "", errors.New("metadata.git: commit_hash missing or not a commit hash")
	}
	if b, ok := git["base_commit_hash"]; ok && string(b) != "null" && !isHash(b) {
		return nil, "", errors.New("metadata.git: base_commit_hash is not a commit hash")
	}
	if b, ok := git["ancestry"]; ok {
		var hashes []json.RawMessage
		if err := json.Unmarshal(b, &hashes); err != nil || len(hashes) > membrowse.MaxAncestry ||
			slices.ContainsFunc(hashes, func(h json.RawMessage) bool { return !isHash(h) }) {
			return nil, "", errors.New("metadata.git: ancestry is not a list of commit hashes")
		}
	}
	if ma, ok := top["memory_analysis"]; ok && !isObject(ma) {
		return nil, "", errors.New("memory_analysis: not an object")
	}
	if meta["git"], err = json.Marshal(git); err != nil {
		return nil, "", err
	}
	if id != nil {
		// As the membrowse tool sends it, beside git's own copy.
		repo := struct {
			Name          string `json:"name"`
			DefaultBranch string `json:"default_branch,omitempty"`
		}{id.repository, id.defaultBranch}
		if meta["repository"], err = json.Marshal(repo); err != nil {
			return nil, "", err
		}
	}
	if top["metadata"], err = json.Marshal(meta); err != nil {
		return nil, "", err
	}
	// Values not rewritten pass through as they were: a raw message keeps an
	// address too large for a float64 exact.
	out, err := json.Marshal(top)
	return out, target, err
}

// rewriteMetrics checks a /metrics body and, with id, files it under id's
// commit. It returns the body to send and its target's name.
func rewriteMetrics(body []byte, id *identity) ([]byte, string, error) {
	top, err := object(body, "metrics body", metricsKeys)
	if err != nil {
		return nil, "", err
	}
	meta, err := object(top["metadata"], "metadata", metricsMetaKeys)
	if err != nil {
		return nil, "", err
	}
	target, err := targetName(meta)
	if err != nil {
		return nil, "", err
	}
	git, err := object(meta["git"], "metadata.git", metricsGitKeys)
	if err != nil {
		return nil, "", err
	}
	if id != nil {
		setString(git, "commit_hash", id.commit)
	}
	if !isHash(git["commit_hash"]) {
		return nil, "", errors.New("metadata.git: commit_hash missing or not a commit hash")
	}
	if !isObject(top["metrics"]) {
		return nil, "", errors.New("metrics: not an object")
	}
	if meta["git"], err = json.Marshal(git); err != nil {
		return nil, "", err
	}
	if top["metadata"], err = json.Marshal(meta); err != nil {
		return nil, "", err
	}
	out, err := json.Marshal(top)
	return out, target, err
}

// uploadFile is one body to send.
type uploadFile struct {
	path    string
	metrics bool // POST /metrics rather than /upload.
}

// uploadFiles lists the bodies in dir: <target>.upload.json and metrics*.json,
// uploads first. It refuses anything that is not a plain file of bounded size.
func uploadFiles(dir string) ([]uploadFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var uploads, metrics []uploadFile
	for _, e := range entries {
		name := e.Name()
		isUpload := strings.HasSuffix(name, ".upload.json")
		isMetrics := strings.HasPrefix(name, "metrics") && strings.HasSuffix(name, ".json")
		if !isUpload && !isMetrics {
			continue
		}
		info, err := e.Info() // Lstat: a link is not followed.
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || info.Size() > maxUploadSize {
			return nil, fmt.Errorf("%q is not a plain file of at most %d bytes", name, maxUploadSize)
		}
		f := uploadFile{path: filepath.Join(dir, name), metrics: isMetrics}
		if isUpload {
			uploads = append(uploads, f)
		} else {
			metrics = append(metrics, f)
		}
	}
	if len(uploads)+len(metrics) > maxUploadFiles {
		return nil, fmt.Errorf("%d bodies to upload, more than the %d allowed", len(uploads)+len(metrics), maxUploadFiles)
	}
	return append(uploads, metrics...), nil
}

// publish sends the bodies in cfg.membrowseUpload to the portal.
func publish(cfg config, out io.Writer) error {
	key := os.Getenv("MEMBROWSE_API_KEY")
	if key == "" {
		return errors.New("MEMBROWSE_API_KEY is not set")
	}
	var id *identity
	if os.Getenv("GITHUB_EVENT_NAME") == "workflow_run" {
		got, err := runIdentity(os.Getenv("GITHUB_EVENT_PATH"))
		if err != nil {
			return err
		}
		got.prDetails()
		id = &got
	} else if os.Getenv("GITHUB_ACTIONS") == "true" {
		return errors.New("-membrowse-upload runs in GitHub Actions only from a workflow_run job, which runs no PR code; use memci/publish")
	}
	files, err := uploadFiles(cfg.membrowseUpload)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		fmt.Fprintln(out, "memci: no MemBrowse bodies to upload")
		return nil
	}
	u := uploader{key: key, out: out, sleep: time.Sleep}
	u.client.Configure(internal.HTTPClientConfig{
		RawBuf:         make([]byte, 32<<10),
		NumHeaderKVCap: 64,
		DialTimeout:    30 * time.Second,
	})
	if err := u.client.SetOrigin(cfg.membrowseURL); err != nil {
		return fmt.Errorf("-membrowse-url: %w", err)
	}
	defer u.client.Close()

	var errs []error
	for _, f := range files {
		if err := u.send(f, id); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", filepath.Base(f.path), err))
		}
	}
	return errors.Join(errs...)
}

type uploader struct {
	client internal.HTTPClient
	key    string
	out    io.Writer
	sleep  func(time.Duration)
	resp   []byte
}

// send checks, rewrites and posts one body, and reports what the portal said.
func (u *uploader) send(f uploadFile, id *identity) error {
	body, err := os.ReadFile(f.path)
	if err != nil {
		return err
	}
	path, rewrite := membrowse.PathUpload, rewriteUpload
	if f.metrics {
		path, rewrite = membrowse.PathMetrics, rewriteMetrics
	}
	body, target, err := rewrite(body, id)
	if err != nil {
		return err
	}
	status, resp, err := u.post(path, body)
	if err != nil {
		return err
	}
	if status == 401 {
		return errors.New("HTTP 401: the portal refused MEMBROWSE_API_KEY")
	}
	if f.metrics {
		var r membrowse.Response[membrowse.MetricsResult]
		if err := u.result(status, resp, &r.Success, &r.Error, func() error { return membrowse.DecodeResponse(resp, &r) }); err != nil {
			return err
		}
		fmt.Fprintf(u.out, "memci: %d metrics of %q stored\n", len(r.Data.Stored), target)
		return nil
	}
	var r membrowse.Response[membrowse.UploadResult]
	if err := u.result(status, resp, &r.Success, &r.Error, func() error { return membrowse.DecodeResponse(resp, &r) }); err != nil {
		return err
	}
	d := &r.Data
	switch {
	case d.Deferred():
		fmt.Fprintf(u.out, "memci: report of %q queued: %q\n", target, d.Reason)
	case d.ComparisonURL != "":
		fmt.Fprintf(u.out, "memci: report of %q uploaded: %q\n", target, d.ComparisonURL)
	default:
		fmt.Fprintf(u.out, "memci: report of %q uploaded\n", target)
	}
	if d.Alerts != nil {
		for _, b := range d.Alerts.Budgets {
			// Quoted, so no line of the portal's text can pass for a workflow
			// command.
			fmt.Fprintf(u.out, "::warning::MemBrowse budget %q of %q exceeded in %q\n", b.Name, target, b.ExceededRegions)
		}
	}
	return nil
}

// result decodes a portal response and turns a failure into an error.
func (u *uploader) result(status int, resp []byte, success *bool, msg *string, decode func() error) error {
	err := decode()
	switch {
	case status < 200 || status > 299:
		if err == nil && *msg != "" {
			return fmt.Errorf("HTTP %d: %q", status, truncate(*msg, 200))
		}
		return fmt.Errorf("HTTP %d", status)
	case err != nil:
		return fmt.Errorf("reading the portal's response: %w", err)
	case !*success:
		return fmt.Errorf("the portal refused it: %q", truncate(*msg, 200))
	}
	return nil
}

// post sends body to path, trying again while the portal is busy or
// unreachable, and returns the last response.
func (u *uploader) post(path string, body []byte) (status int, resp []byte, err error) {
	for try := 0; ; try++ {
		status, resp, err = u.try(path, body)
		retry := err != nil || status == 429 || status == 502 || status == 503 || status == 504
		if !retry || try == len(retryWaits) {
			return status, resp, err
		}
		why := "HTTP " + strconv.Itoa(status)
		if err != nil {
			why = err.Error()
		}
		fmt.Fprintf(u.out, "memci: %s: %s; trying again in %v\n", path, why, retryWaits[try])
		u.client.Close()
		u.sleep(retryWaits[try])
	}
}

func (u *uploader) try(path string, body []byte) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := &u.client
	c.NewRequest("POST", path)
	if !c.SetHeader("Content-Type", "application/json") || !c.SetHeader("Authorization", "Bearer "+u.key) ||
		!c.SetHeader("User-Agent", "memci") {
		return 0, nil, internal.ErrRequestTooLarge
	}
	status, err := c.Do(ctx, body)
	if err != nil {
		return 0, nil, err
	}
	u.resp, err = c.AppendBody(u.resp[:0], maxResponse)
	return status, u.resp, err
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
