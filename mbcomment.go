package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"text/template"

	"github.com/soypat/memci/membrowse"
)

// This file is memci -membrowse-upload's -membrowse-comment: after the
// uploads it asks the portal for the summary of the commit they were filed
// under, and writes the pull request comment the membrowse tool would post
// for it. memci/publish posts the file; memci holds the MemBrowse key, not
// the GitHub token.

// updateOnlySuffix names the file written beside the comment when it is not
// worth a new comment under -membrowse-min-change: an existing one is still
// updated, so it never goes stale.
const updateOnlySuffix = ".update-only"

type commenter struct {
	path      string
	tmpl      *template.Template
	footer    bool
	threshold *membrowse.ChangeThreshold
}

// newCommenter reads the comment's options, before anything is uploaded, so a
// mistake in them sends nothing.
func newCommenter(cfg config) (*commenter, error) {
	c := &commenter{path: cfg.membrowseComment, footer: !cfg.membrowseNoFooter, tmpl: membrowse.DefaultCommentTemplate()}
	if cfg.membrowseTemplate != "" {
		text, err := os.ReadFile(cfg.membrowseTemplate)
		if err != nil {
			return nil, fmt.Errorf("-membrowse-comment-template: %w", err)
		}
		if c.tmpl, err = membrowse.ParseCommentTemplate(cfg.membrowseTemplate, string(text)); err != nil {
			return nil, fmt.Errorf("-membrowse-comment-template: %w", err)
		}
	}
	if s := strings.TrimSpace(cfg.membrowseMinChange); s != "" {
		t, err := membrowse.ParseChangeThreshold(s)
		if err != nil {
			return nil, fmt.Errorf("-membrowse-min-change: %w", err)
		}
		c.threshold = &t
	}
	return c, nil
}

// write fetches the summary of u's commit and writes the comment. A commit
// the portal has no report of yet, as when every upload was deferred, gets no
// comment, and no error.
func (c *commenter) write(u *uploader) error {
	for _, p := range []string{c.path, c.path + updateOnlySuffix} {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	q := membrowse.SummaryQuery{Commit: u.commit, Files: true}
	status, resp, err := u.request("GET", membrowse.PathSummary+"?"+string(q.AppendQuery(nil)), nil)
	if err != nil {
		return err
	}
	if status == 401 {
		return errors.New("HTTP 401: the portal refused MEMBROWSE_API_KEY")
	}
	var r membrowse.Response[membrowse.Summary]
	decodeErr := membrowse.DecodeResponse(resp, &r)
	if status == 404 && decodeErr == nil && strings.Contains(strings.ToLower(r.Error), "no reports found") {
		fmt.Fprintf(u.out, "memci: %v %s; no MemBrowse comment\n", membrowse.ErrNoReport, u.commit)
		return nil
	}
	if err := u.result(status, resp, &r.Success, &r.Error, func() error { return decodeErr }); err != nil {
		return err
	}
	ctx := membrowse.NewCommentContext(&r.Data)
	var b bytes.Buffer
	if err := membrowse.RenderComment(&b, c.tmpl, ctx, c.footer); err != nil {
		return err
	}
	if err := os.WriteFile(c.path, b.Bytes(), 0o644); err != nil {
		return err
	}
	if !ctx.ShouldCreate(c.threshold) {
		fmt.Fprintf(u.out, "memci: no region changed by at least %v and no budget is exceeded; the MemBrowse comment only updates an existing one\n", c.threshold)
		if err := os.WriteFile(c.path+updateOnlySuffix, nil, 0o644); err != nil {
			return err
		}
	}
	fmt.Fprintf(u.out, "memci: MemBrowse comment for %d targets written to %s\n", len(ctx.Targets), c.path)
	return nil
}
