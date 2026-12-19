package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/soypat/memci/internal"
	"github.com/soypat/memci/internal/jsonx"
	"github.com/soypat/memci/membrowse"
)

// This file is memci -publish FILE: it renders the report of the run in FILE,
// a memci.json -data wrote, and with MEMBROWSE_API_KEY set uploads the run's
// MemBrowse reports and benchmark metrics first, linking each report. It is
// memci/publish's job, a workflow_run job that runs after the measuring job is
// done. That job ran PR code and wrote FILE, so everything in it is data from
// an untrusted source:
//
//   - decodeRun bounds and checks it, and the report renders its strings as
//     text, never as Markdown.
//   - The API key is read from MEMBROWSE_API_KEY alone, never a flag, and is
//     never printed.
//   - In GitHub Actions it uploads from a workflow_run job only, and refuses to
//     send the key with a run from a fork: the project's key does not vouch for
//     a stranger's build. With MEMBROWSE_FORK_PR such a run is uploaded without a key,
//     as what it is: the portal checks with GitHub that the commit is of that
//     pull request, and files the report under it alone.
//   - Which commit, branch and pull request an upload is filed under comes
//     from the event GitHub wrote, not from FILE, and so do the commit's
//     message, author and time when the event has them.
//   - The bodies are memci's own, built from the run's typed fields.
//
// A link the portal sends is kept only if it is a plain URL on the portal's
// own domain, so the report, posted as the repository, links nowhere else.

const maxResponse = 1 << 20

// Bounds of the budget alerts a report's comment names, so no reply can grow
// the comment past what GitHub takes.
const (
	maxBudgets    = 8
	maxBudgetText = 128 // Bytes of a budget's name, and of its regions.
)

// retryWaits are the pauses between tries of a request the portal could not
// take yet, as the membrowse CLI makes them.
var retryWaits = []time.Duration{10 * time.Second, 30 * time.Second, 60 * time.Second, 120 * time.Second}

// identity is what an upload is filed under at the portal.
type identity struct {
	commit        membrowse.Hash
	branch        string
	repository    string
	defaultBranch string
	pr            int    // 0: not a pull request.
	fork          string // The fork the run is from, "" for none.
	// The commit's details, from the event's head_commit; message is "" when
	// the event has none for the commit, and the run's are kept.
	message, authorName, authorEmail string
	time                             time.Time
}

// apply files g under id. The parent is the run's: the base it measured
// against, which the event does not name.
func (id *identity) apply(g *membrowse.Git) {
	if anc := g.Ancestry.Hashes(); len(anc) > 0 && anc[0] != id.commit {
		// The portal takes an ancestry only from the commit filed.
		g.Ancestry.Reset()
	}
	g.Commit = id.commit
	g.Repository = id.repository
	if id.branch != "" {
		g.Branch = id.branch
	}
	if id.defaultBranch != "" {
		g.DefaultBranch = id.defaultBranch
	}
	if id.message != "" {
		g.Message, g.Time = id.message, id.time
		g.AuthorName, g.AuthorEmail = id.authorName, id.authorEmail
	}
	g.PRNumber = id.pr // A report names a pull request only with its number.
	if id.fork != "" {
		// Claims about the repository's history, and about who opened the
		// pull request, which are not a fork's to make.
		g.Ancestry.Reset()
		g.Tags, g.Forced = nil, false
		g.PRName, g.PRAuthor = "", ""
	}
}

// forkPR is what authenticates the uploads of a run from a fork, or zero.
func (id *identity) forkPR() membrowse.ForkPR {
	if id.fork == "" {
		return membrowse.ForkPR{}
	}
	return membrowse.ForkPR{Number: id.pr, Repository: id.repository, Fork: id.fork}
}

// runIdentity reads the identity of the run that wrote memci.json from the
// workflow_run event at path. It refuses a run of an event other than push and
// pull_request, and a run from a fork unless forkPR is the number of its pull
// request, which the event leaves out for a fork.
//
// A pull request run measured GitHub's merge of the head into the base, so its
// uploads are filed under the head commit, with that commit's message, author
// and time, and the base the run measured against as their parent, which is
// how the portal compares a pull request.
func runIdentity(path string, forkPR int) (identity, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return identity{}, fmt.Errorf("reading the workflow_run event: %w", err)
	}
	var ev struct {
		WorkflowRun struct {
			Event          string `json:"event"`
			HeadSHA        string `json:"head_sha"`
			HeadBranch     string `json:"head_branch"`
			HeadRepository struct {
				FullName string `json:"full_name"`
			} `json:"head_repository"`
			HeadCommit struct {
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
	fork := !strings.EqualFold(run.HeadRepository.FullName, ev.Repository.FullName)
	switch {
	case run.HeadSHA == "" || ev.Repository.FullName == "":
		return identity{}, errors.New("the event is not a workflow_run event")
	case fork && forkPR == 0:
		return identity{}, fmt.Errorf("refusing to upload a run from the fork %q", run.HeadRepository.FullName)
	case run.Event != "push" && run.Event != "pull_request":
		return identity{}, fmt.Errorf("refusing to upload a run of a %q event; only push and pull_request runs are uploaded", run.Event)
	case !fork && forkPR != 0:
		return identity{}, errors.New("MEMBROWSE_FORK_PR: the run is not from a fork")
	case fork && run.Event != "pull_request":
		return identity{}, fmt.Errorf("refusing to upload a %s run from the fork %q", run.Event, run.HeadRepository.FullName)
	case fork && run.HeadRepository.FullName == "":
		return identity{}, errors.New("MEMBROWSE_FORK_PR: the event does not name the fork, which may have been deleted")
	}
	head, err := membrowse.ParseHash(run.HeadSHA)
	if err != nil {
		return identity{}, fmt.Errorf("workflow_run head_sha: %w", err)
	}
	id := identity{
		commit:        head,
		branch:        run.HeadBranch,
		repository:    ev.Repository.FullName,
		defaultBranch: ev.Repository.DefaultBranch,
	}
	if c := &run.HeadCommit; strings.EqualFold(c.ID, run.HeadSHA) && c.Message != "" {
		if t, err := time.Parse(time.RFC3339, c.Timestamp); err == nil {
			id.message, id.time = c.Message, t
			id.authorName, id.authorEmail = c.Author.Name, c.Author.Email
		}
	}
	if run.Event == "pull_request" && len(run.PullRequests) > 0 {
		id.pr = run.PullRequests[0].Number
	}
	if fork {
		id.pr, id.fork = forkPR, run.HeadRepository.FullName
	}
	return id, nil
}

// publish renders the report of the run in cfg.publish to cfg.out, after
// uploading it to MemBrowse if MEMBROWSE_API_KEY is set, or MEMBROWSE_FORK_PR,
// the number memci/publish found for a fork's pull request. A failed upload
// still leaves the report written, without its link, and is returned.
func publish(cfg config, log io.Writer) error {
	r, err := readRun(cfg.publish)
	if err != nil {
		return err
	}
	var links map[string]string
	var errs []error
	key, fork := os.Getenv("MEMBROWSE_API_KEY"), os.Getenv("MEMBROWSE_FORK_PR")
	if key != "" || fork != "" {
		links, err = upload(cfg, r, key, fork, log)
		if err != nil {
			errs = append(errs, err)
		}
	}
	if err := writeReport(cfg.out, r, links); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// upload sends the MemBrowse reports and benchmark metrics of r to the
// portal, and returns the Markdown linking each report, by target name.
func upload(cfg config, r *Run, key, forkNumber string, log io.Writer) (map[string]string, error) {
	forkPR := 0
	if forkNumber != "" {
		if key != "" {
			return nil, errors.New("MEMBROWSE_FORK_PR uploads without an API key, and MEMBROWSE_API_KEY is set")
		}
		n, err := strconv.Atoi(forkNumber)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("MEMBROWSE_FORK_PR: %q is not a pull request number", forkNumber)
		}
		forkPR = n
	}
	var id *identity
	var fork membrowse.ForkPR
	if os.Getenv("GITHUB_EVENT_NAME") == "workflow_run" {
		got, err := runIdentity(os.Getenv("GITHUB_EVENT_PATH"), forkPR)
		if err != nil {
			return nil, err
		}
		id, fork = &got, got.forkPR()
	} else if forkPR != 0 {
		return nil, errors.New("MEMBROWSE_FORK_PR needs the workflow_run event of the fork's run")
	} else if os.Getenv("GITHUB_ACTIONS") == "true" {
		return nil, errors.New("in GitHub Actions memci uploads only from a workflow_run job, which runs no PR code; use memci/publish")
	}
	if r.Git == nil {
		fmt.Fprintln(log, "memci: no target has a MemBrowse report; nothing to upload")
		return nil, nil
	}
	git, err := r.Git.git()
	if err != nil {
		return nil, err
	}
	if id != nil {
		id.apply(&git)
	}
	api, err := url.Parse(cfg.membrowseURL)
	if err != nil {
		return nil, fmt.Errorf("-membrowse-url: %w", err)
	}
	u := uploader{key: key, log: log, sleep: time.Sleep, api: api}
	u.client.Configure(internal.HTTPClientConfig{
		RawBuf:         make([]byte, 32<<10),
		NumHeaderKVCap: 64,
		DialTimeout:    30 * time.Second,
	})
	if err := u.client.SetOrigin(cfg.membrowseURL); err != nil {
		return nil, fmt.Errorf("-membrowse-url: %w", err)
	}
	defer u.client.Close()

	links := make(map[string]string)
	var errs []error
	// The portal keeps metrics per target and commit: benchmarks are filed
	// under the first target reported.
	var first string
	for i := range r.Targets {
		t := &r.Targets[i]
		if !t.Membrowse {
			continue
		}
		if first == "" {
			first = t.Name
		}
		rep := membrowse.Report{
			Meta:     membrowse.Metadata{Target: t.Name, AnalysisVersion: r.Tool, Identical: t.Identical, Git: git, ForkPR: fork},
			Analysis: t.MemoryAnalysis,
		}
		u.body = rep.AppendJSON(u.body[:0])
		link, err := u.report(t.Name)
		if err != nil {
			errs = append(errs, fmt.Errorf("report of %s: %w", t.Name, err))
		} else if link != "" {
			links[t.Name] = link
		}
	}
	if r.Bench != nil {
		reqs := benchMetrics(r.Bench, first, git.Commit, log)
		for i := range reqs {
			reqs[i].ForkPR = fork
			u.body = reqs[i].AppendJSON(u.body[:0])
			if err := u.metrics(first, reqs[i].Len()); err != nil {
				errs = append(errs, fmt.Errorf("metrics of %s: %w", first, err))
			}
		}
	}
	return links, errors.Join(errs...)
}

// benchMetrics turns the head's benchmark medians into portal metrics of
// target named "<package>.<benchmark> B/op" and "... allocs/op", the package
// relative to the module, in requests of at most the portal's limit. A
// benchmark whose name is too long for the portal is left out with a warning,
// and so is every metric when there is no target to file them under.
func benchMetrics(b *Benchmarks, target string, commit membrowse.Hash, log io.Writer) []membrowse.MetricsRequest {
	if target == "" {
		fmt.Fprintln(log, "memci: no target has a MemBrowse report to attach benchmark metrics to")
		return nil
	}
	var reqs []membrowse.MetricsRequest
	add := func(name, unit string, v *float64) {
		if v == nil {
			return
		}
		if len(reqs) == 0 || reqs[len(reqs)-1].Full() {
			reqs = append(reqs, membrowse.MetricsRequest{})
			reqs[len(reqs)-1].Reset(target, commit)
		}
		if err := reqs[len(reqs)-1].Add(name, unit, *v); err != nil {
			fmt.Fprintf(log, "memci: leaving out metric %q: %v\n", name, err)
		}
	}
	for i := range b.Results {
		r := &b.Results[i]
		name := r.Name
		// The module's own root package, and a benchmark with none, need no
		// qualifier.
		if pkg := trimPkg(r.Package, b.Module); pkg != "." && pkg != "—" {
			name = pkg + "." + name
		}
		add(name+" B/op", "B/op", r.BytesHead)
		add(name+" allocs/op", "allocs/op", r.AllocsHead)
	}
	return reqs
}

type uploader struct {
	client internal.HTTPClient
	key    string // Empty when the requests have a [membrowse.ForkPR].
	log    io.Writer
	sleep  func(time.Duration)
	body   []byte // The request body to send.
	resp   []byte
	api    *url.URL // The portal's API origin, which links must belong to.
}

// report posts body, target's report, and returns the Markdown linking its
// comparison at the portal, or saying it is queued, and naming the budgets it
// exceeds; "" for none of them.
func (u *uploader) report(target string) (string, error) {
	status, resp, err := u.post(membrowse.PathUpload)
	if err != nil {
		return "", err
	}
	var r membrowse.Response[membrowse.UploadResult]
	if err := u.result(status, resp, &r.Success, &r.Error, func() error { return membrowse.DecodeResponse(resp, &r) }); err != nil {
		return "", err
	}
	d := &r.Data
	var text string
	link, linked := portalLink(d.ComparisonURL, u.api)
	switch {
	case d.Deferred():
		fmt.Fprintf(u.log, "memci: report of %q queued: %q\n", target, d.Reason)
		text = literal(target) + " queued until its base commit has a report"
	case linked:
		fmt.Fprintf(u.log, "memci: report of %q uploaded: %s\n", target, link)
		text = "[" + literal(target) + "](" + link + ")"
	case d.ComparisonURL != "":
		fmt.Fprintf(u.log, "::warning::MemBrowse sent %q a comparison link outside %s, which is left out: %q\n",
			target, u.api.Hostname(), d.ComparisonURL)
	default:
		fmt.Fprintf(u.log, "memci: report of %q uploaded\n", target)
	}
	if d.Alerts.Exceeded() {
		if text == "" {
			text = literal(target)
		}
		for i, b := range d.Alerts.Budgets {
			if i == maxBudgets {
				text += " (" + strconv.Itoa(len(d.Alerts.Budgets)-i) + " more budgets exceeded)"
				break
			}
			name, regions := truncate(b.Name, maxBudgetText), truncate(strings.Join(b.ExceededRegions, ", "), maxBudgetText)
			// Quoted, so no line of the portal's text can pass for a workflow
			// command, and rendered as text in the report.
			fmt.Fprintf(u.log, "::warning::MemBrowse budget %q of %q exceeded in %q\n", name, target, regions)
			text += " (budget " + literal(name) + " exceeded in " + literal(regions) + ")"
		}
	}
	return text, nil
}

// metrics posts body, n metrics of target.
func (u *uploader) metrics(target string, n int) error {
	status, resp, err := u.post(membrowse.PathMetrics)
	if err != nil {
		return err
	}
	var r membrowse.Response[membrowse.MetricsResult]
	if err := u.result(status, resp, &r.Success, &r.Error, func() error { return membrowse.DecodeResponse(resp, &r) }); err != nil {
		return err
	}
	fmt.Fprintf(u.log, "memci: %d of %d metrics of %q stored\n", len(r.Data.Stored), n, target)
	return nil
}

// result decodes a portal response and turns a failure into an error.
func (u *uploader) result(status int, resp []byte, success *bool, msg *string, decode func() error) error {
	err := decode()
	switch {
	case status == 401 && u.key != "":
		return errors.New("HTTP 401: the portal refused MEMBROWSE_API_KEY")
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

// post sends u.body to path, trying again while the portal is busy or
// unreachable, and returns the last response.
func (u *uploader) post(path string) (status int, resp []byte, err error) {
	for try := 0; ; try++ {
		status, resp, err = u.try(path)
		retry := err != nil || status == 429 || status == 502 || status == 503 || status == 504
		if !retry || try == len(retryWaits) {
			return status, resp, err
		}
		why := "HTTP " + strconv.Itoa(status)
		if err != nil {
			why = err.Error()
		}
		fmt.Fprintf(u.log, "memci: %s: %s; trying again in %v\n", path, why, retryWaits[try])
		u.client.Close()
		u.sleep(retryWaits[try])
	}
}

func (u *uploader) try(path string) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := &u.client
	c.NewRequest("POST", path)
	auth, credential := "Authorization", "Bearer "+u.key
	if u.key == "" {
		auth, credential = membrowse.HeaderAuthType, membrowse.AuthTokenless
	}
	if !c.SetHeader("Content-Type", "application/json") || !c.SetHeader(auth, credential) ||
		!c.SetHeader("User-Agent", "memci") {
		return 0, nil, internal.ErrRequestTooLarge
	}
	status, err := c.Do(ctx, u.body)
	if err == nil {
		u.resp, err = c.AppendBody(u.resp[:0], maxResponse)
	}
	if err != nil {
		// What the other end sent can reach the text, such as the names of a
		// certificate. Quoted, no line of it passes for a workflow command.
		return status, nil, errors.New(strconv.Quote(err.Error()))
	}
	return status, u.resp, nil
}

// portalLink returns raw, a link the portal sent, if it is a plain http or
// https URL on the portal's domain: the API's host, the site it serves
// ("api.membrowse.com" serves "membrowse.com"), or a subdomain of that site.
// https is required unless the API itself is reached over http. Plain means
// made of URL characters alone, and none of the brackets, parentheses and
// quotes that could end a Markdown link early.
func portalLink(raw string, api *url.URL) (string, bool) {
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			strings.IndexByte("-._~:/?#@!$&*+,;=%", c) >= 0) {
			return "", false
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Opaque != "" || raw == "" ||
		u.Scheme != "https" && (u.Scheme != "http" || api.Scheme != "http") {
		return "", false
	}
	host, apiHost := strings.ToLower(u.Hostname()), strings.ToLower(api.Hostname())
	site := strings.TrimPrefix(apiHost, "api.")
	if host != apiHost && host != site && !strings.HasSuffix(host, "."+site) {
		return "", false
	}
	return raw, true
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
