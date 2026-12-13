package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/soypat/memci/footprint"
	"github.com/soypat/memci/internal/jsonx"
	"github.com/soypat/memci/membrowse"
)

// Run is what a measuring run found: everything the report renders and the
// MemBrowse uploads are made of. -data writes it to memci.json, and -publish
// reads it back in memci/publish's job.
//
// That job runs in the base repository with its secrets, and the document
// comes from a job that ran the change's code, so [decodeRun] trusts nothing
// in it: it is bounded in size and in the number of everything it lists, has
// no field this memci does not know, and is the version this memci writes.
// The report renders each of its strings with [literal], as text.
type Run struct {
	Version int `json:"version"`
	// Tool is the version of memci that measured, sent as the portal's
	// analysis_version.
	Tool    string `json:"tool,omitempty"`
	Title   string `json:"title,omitempty"`
	Marker  string `json:"marker"`
	BaseRef string `json:"base_ref"`
	HeadRef string `json:"head_ref"`
	Top     int    `json:"top"` // Rows per table; 0 shows all.
	// Kind is the granularity Changes attribute bytes at: segment, section,
	// symbol, package, file or line.
	Kind    string      `json:"kind,omitempty"`
	Targets []TargetRun `json:"targets,omitempty"`
	Bench   *Benchmarks `json:"bench,omitempty"` // Nil when no benchmarks ran.
	// Git describes the head commit measured, as uploads are filed. It is
	// set when a target has a MemBrowse report.
	Git *GitRun `json:"git,omitempty"`
}

// TargetRun is one target's sizes on both revisions.
type TargetRun struct {
	Name  string `json:"name"`
	Build string `json:"build"`
	Mem   bool   `json:"mem,omitempty"`
	// HeadOnly marks a target the base revision's build list lacks, built on
	// the head alone. It has no Base, Changes or Regions.
	HeadOnly bool `json:"head_only,omitempty"`
	// Base and Head are the binary's sizes in bytes: of the file, or with
	// Mem of the memory it occupies.
	Base int64 `json:"base"`
	Head int64 `json:"head"`
	// Changes are the items whose size differs, in identity order.
	Changes []ChangeRun `json:"changes,omitempty"`
	// Regions are the MEMORY regions of the target's linker script.
	Regions []RegionRun `json:"regions,omitempty"`
	// Membrowse marks a target with a MemBrowse report. MemoryAnalysis is
	// the head build's memory_analysis, absent when Identical: the head's
	// footprint is its parent's, the base's, which the portal already has.
	Membrowse      bool            `json:"membrowse,omitempty"`
	Identical      bool            `json:"identical,omitempty"`
	MemoryAnalysis json.RawMessage `json:"memory_analysis,omitempty"`
}

// ChangeRun is an item whose size differs between the revisions: a
// [footprint.Entry] of each, joined by identity. A size of zero stands for an
// item absent from that revision.
type ChangeRun struct {
	Name    string `json:"name"`
	Section string `json:"section,omitempty"`
	Line    uint32 `json:"line,omitempty"`
	Base    int64  `json:"base"`
	Head    int64  `json:"head"`
}

// RegionRun is a MEMORY region of a linker script: its length, and the bytes
// each revision places in it. Zero stands for a region absent from that
// revision's script.
type RegionRun struct {
	Name  string `json:"name"`
	Limit uint64 `json:"limit"`
	Base  uint64 `json:"base"`
	Head  uint64 `json:"head"`
}

// Benchmarks are the benchmark results of both revisions.
type Benchmarks struct {
	TolBytes float64 `json:"tol_bytes"`
	TolPct   float64 `json:"tol_pct"`
	// Module is the head's module path, which packages are named relative to.
	Module  string        `json:"module,omitempty"`
	Results []BenchResult `json:"results"` // Sorted by package and name.
}

// BenchResult is one benchmark's medians on each revision: nil where the
// revision has no such benchmark, or it reported no such metric.
type BenchResult struct {
	Package    string   `json:"package"`
	Name       string   `json:"name"`
	BytesBase  *float64 `json:"bytes_base"`
	BytesHead  *float64 `json:"bytes_head"`
	AllocsBase *float64 `json:"allocs_base"`
	AllocsHead *float64 `json:"allocs_head"`
}

// GitRun is a [membrowse.Git] as memci.json holds it.
type GitRun struct {
	Commit        string    `json:"commit"`
	Parent        string    `json:"parent,omitempty"` // Empty for a root commit.
	Message       string    `json:"message"`
	Time          time.Time `json:"time"`
	Branch        string    `json:"branch,omitempty"`
	Repository    string    `json:"repository,omitempty"`
	DefaultBranch string    `json:"default_branch,omitempty"`
	AuthorName    string    `json:"author_name,omitempty"`
	AuthorEmail   string    `json:"author_email,omitempty"`
	PRNumber      int       `json:"pr_number,omitempty"`
	PRName        string    `json:"pr_name,omitempty"`
	PRAuthor      string    `json:"pr_author_name,omitempty"`
	Forced        bool      `json:"forced,omitempty"`
	Tags          []string  `json:"tags,omitempty"`
	Ancestry      []string  `json:"ancestry,omitempty"`
}

// runVersion is the version of memci.json this memci writes and reads. A
// change to the format that an older memci would misread bumps it.
const runVersion = 1

// Bounds of a memci.json.
const (
	maxRunSize    = 64 << 20
	maxRunTargets = 256
	maxRunItems   = 1 << 20 // Changes or regions of a target; benchmarks.
	maxTargetName = 256
	maxMarker     = 128
)

func gitRunOf(g *membrowse.Git) *GitRun {
	r := &GitRun{
		Commit: g.Commit.String(), Message: g.Message, Time: g.Time,
		Branch: g.Branch, Repository: g.Repository, DefaultBranch: g.DefaultBranch,
		AuthorName: g.AuthorName, AuthorEmail: g.AuthorEmail,
		PRNumber: g.PRNumber, PRName: g.PRName, PRAuthor: g.PRAuthor, Forced: g.Forced, Tags: g.Tags,
	}
	if !g.Parent.IsZero() {
		r.Parent = g.Parent.String()
	}
	for _, h := range g.Ancestry.Hashes() {
		r.Ancestry = append(r.Ancestry, h.String())
	}
	return r
}

// git returns r as a [membrowse.Git], checking its commit hashes.
func (r *GitRun) git() (membrowse.Git, error) {
	g := membrowse.Git{
		Message: r.Message, Time: r.Time,
		Branch: r.Branch, Repository: r.Repository, DefaultBranch: r.DefaultBranch,
		AuthorName: r.AuthorName, AuthorEmail: r.AuthorEmail,
		PRNumber: r.PRNumber, PRName: r.PRName, PRAuthor: r.PRAuthor, Forced: r.Forced, Tags: r.Tags,
	}
	var err error
	if g.Commit, err = membrowse.ParseHash(r.Commit); err != nil {
		return g, fmt.Errorf("git commit: %w", err)
	}
	if r.Parent != "" {
		if g.Parent, err = membrowse.ParseHash(r.Parent); err != nil {
			return g, fmt.Errorf("git parent: %w", err)
		}
	}
	for _, s := range r.Ancestry {
		h, err := membrowse.ParseHash(s)
		if err == nil {
			err = g.Ancestry.Push(h)
		}
		if err != nil {
			return g, fmt.Errorf("git ancestry: %w", err)
		}
	}
	return g, nil
}

// writeRun writes r to path as JSON.
func writeRun(path string, r *Run) error {
	b, err := jsonx.Encode(r)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

// readRun reads the memci.json at path, which must be a plain file.
func readRun(path string) (*Run, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxRunSize {
		return nil, fmt.Errorf("%s is not a plain file of at most %d bytes", path, maxRunSize)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	r, err := decodeRun(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return r, nil
}

// decodeRun decodes and checks a memci.json.
func decodeRun(data []byte) (*Run, error) {
	if len(data) > maxRunSize {
		return nil, fmt.Errorf("larger than %d bytes", maxRunSize)
	}
	// The version first, and leniently, so a newer format is reported as
	// one rather than as a field this memci does not know.
	var v struct {
		Version int `json:"version"`
	}
	if err := jsonx.Decode(data, &v, 0); err != nil {
		return nil, err
	}
	if v.Version != runVersion {
		return nil, fmt.Errorf("version %d; this memci reads version %d, so the run and memci/publish must be of one memci release", v.Version, runVersion)
	}
	var r Run
	if err := jsonx.Decode(data, &r, jsonx.DisallowUnknownFields); err != nil {
		return nil, err
	}
	return &r, r.check()
}

// check reports what in r memci would not have written.
func (r *Run) check() error {
	if !validMarker(r.Marker) {
		return fmt.Errorf("marker %q: want an HTML comment of at most %d bytes of letters, digits, spaces and -_.:/=", r.Marker, maxMarker)
	}
	if r.Top < 0 {
		return errors.New("top is negative")
	}
	if len(r.Targets) > maxRunTargets {
		return fmt.Errorf("%d targets, more than %d", len(r.Targets), maxRunTargets)
	}
	if len(r.Targets) > 0 {
		if _, err := footprint.ParseKind(r.Kind); err != nil {
			return fmt.Errorf("kind %q: %w", r.Kind, err)
		}
	}
	seen := make(map[string]bool, len(r.Targets))
	membrowseTargets := false
	for i := range r.Targets {
		t := &r.Targets[i]
		if !validTargetName(t.Name) {
			return fmt.Errorf("target %d: name %q: want at most %d bytes and no control character", i, t.Name, maxTargetName)
		}
		if seen[t.Name] {
			return fmt.Errorf("two targets named %q", t.Name)
		}
		seen[t.Name] = true
		switch {
		case len(t.Changes) > maxRunItems || len(t.Regions) > maxRunItems:
			return fmt.Errorf("target %q: more than %d changes or regions", t.Name, maxRunItems)
		case !t.Membrowse && (t.Identical || t.MemoryAnalysis != nil):
			return fmt.Errorf("target %q: a MemBrowse report of a target without one", t.Name)
		case t.Membrowse && !t.Identical && !bytes.HasPrefix(t.MemoryAnalysis, []byte("{")):
			return fmt.Errorf("target %q: memory_analysis is not an object", t.Name)
		}
		membrowseTargets = membrowseTargets || t.Membrowse
	}
	if r.Bench != nil && len(r.Bench.Results) > maxRunItems {
		return fmt.Errorf("more than %d benchmarks", maxRunItems)
	}
	switch {
	case membrowseTargets && r.Git == nil:
		return errors.New("MemBrowse reports without git metadata")
	case r.Git != nil:
		_, err := r.Git.git()
		return err
	}
	return nil
}

// validMarker reports whether m is an HTML comment of plain words, as memci
// writes it first in a report, and memci/publish looks for in the pull
// request's comments without quoting.
func validMarker(m string) bool {
	body, ok1 := cutAffixes(m, "<!--", "-->")
	if !ok1 || len(m) > maxMarker {
		return false
	}
	for i := 0; i < len(body); i++ {
		c := body[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == ' ' ||
			c == '-' || c == '_' || c == '.' || c == ':' || c == '/' || c == '=') {
			return false
		}
	}
	return true
}

func cutAffixes(s, prefix, suffix string) (string, bool) {
	if len(s) < len(prefix)+len(suffix) || s[:len(prefix)] != prefix || s[len(s)-len(suffix):] != suffix {
		return "", false
	}
	return s[len(prefix) : len(s)-len(suffix)], true
}

// validTargetName reports whether name can be a target's name, the portal's
// target_name: short, and of no control character.
func validTargetName(name string) bool { return printable(name, maxTargetName) }

// printable reports whether s is a nonempty line of at most max bytes, of no
// control character.
func printable(s string, max int) bool {
	if s == "" || len(s) > max {
		return false
	}
	for _, r := range s {
		if r < ' ' || r == 0x7f {
			return false
		}
	}
	return true
}
