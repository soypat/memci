package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/soypat/archive/zlib"
	"github.com/soypat/memci/internal/jsonx"
	"github.com/soypat/memci/membrowse"
	"github.com/soypat/tinyboot/build/elfutil"
	"github.com/soypat/tinyboot/build/xld"
)

// mbWriter writes the request bodies of a MemBrowse upload to -membrowse-dir:
// one report per target with "membrowse": true, and the benchmark metrics.
// memci -membrowse-upload, which memci/publish runs, sends them.
//
// A report describes the head build alone: the portal compares it with the
// report of the commit it names as its parent, so the base build memci diffs
// against plays no part. One Builder, Script and Analysis serve every target,
// so analyzing many targets costs the memory of the largest.
type mbWriter struct {
	dir     string
	builder membrowse.Builder
	script  xld.Script
	head    membrowse.Analysis
	meta    membrowse.Metadata
	// target is the first target reported, which benchmark metrics are
	// attached to: the portal keeps metrics per target and commit.
	target string
	buf    []byte
}

func newMBWriter(cfg config) (*mbWriter, error) {
	if err := os.MkdirAll(cfg.membrowseDir, 0o755); err != nil {
		return nil, err
	}
	w := &mbWriter{dir: cfg.membrowseDir}
	git, err := gitMetadata(cfg, cfg.headDir)
	if err != nil {
		return nil, fmt.Errorf("reading %s's commit: %w", cfg.headRef, err)
	}
	w.meta = membrowse.Metadata{Git: git, Identical: cfg.membrowseIdentical}
	if info, ok := debug.ReadBuildInfo(); ok {
		w.meta.AnalysisVersion = info.Main.Version
	}
	return w, nil
}

// report writes the report of a target's head build, the binary at headPath.
// With -membrowse-identical the report says the footprint is its parent's and
// carries no analysis, and the binary is not read: headPath may be "".
func (w *mbWriter) report(cfg config, t target, headPath string) error {
	if w.target == "" {
		w.target = t.Name
	}
	w.meta.Target = t.Name
	r := membrowse.Report{Meta: w.meta}
	if !w.meta.Identical {
		var layout *xld.Script
		if t.LD != "" {
			if err := loadScript(&w.script, t, cfg.headDir); err != nil {
				return fmt.Errorf("linker script of %s at %s: %w", t.Name, cfg.headRef, err)
			}
			layout = &w.script
		}
		if err := analyzeBinary(cfg, &w.builder, layout, cfg.headDir, headPath, &w.head); err != nil {
			return fmt.Errorf("analyzing %s at %s: %w", t.Name, cfg.headRef, err)
		}
		r.Analysis = &w.head
	}
	w.buf = r.AppendJSON(w.buf[:0])
	return os.WriteFile(filepath.Join(w.dir, fileSafe(t.Name)+".upload.json"), w.buf, 0o644)
}

// metrics writes the benchmark medians as metrics of the first target, in as
// many requests as the portal's limit per request needs: metrics.json,
// metrics.2.json and so on.
func (w *mbWriter) metrics(head map[key]*Metrics, module string) error {
	if w.target == "" {
		fmt.Fprintln(os.Stderr, "memci: no target to attach benchmark metrics to; skipping metrics.json")
		return nil
	}
	reqs := benchMetrics(head, module, w.target, w.meta.Git.Commit)
	for i := range reqs {
		name := "metrics.json"
		if i > 0 {
			name = "metrics." + strconv.Itoa(i+1) + ".json"
		}
		w.buf = reqs[i].AppendJSON(w.buf[:0])
		if err := os.WriteFile(filepath.Join(w.dir, name), w.buf, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// fileSafe makes a target name usable as a file name.
func fileSafe(name string) string {
	return strings.Map(func(r rune) rune {
		if r == '/' || r == os.PathSeparator || r < ' ' {
			return '_'
		}
		return r
	}, name)
}

// analyzeBinary analyzes the binary at elf, built from the checkout at dir,
// into dst, placing its sections in the regions of layout if not nil.
func analyzeBinary(cfg config, b *membrowse.Builder, layout *xld.Script, dir, elf string, dst *membrowse.Analysis) error {
	f, err := os.Open(elf)
	if err != nil {
		return err
	}
	defer f.Close()
	// Source paths are reported relative to the checkout, so that both
	// revisions name a file alike and an unchanged build compares equal.
	root, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	b.SourceRoot = filepath.ToSlash(root)
	if err := b.Analyze(dst, f, layout); err != nil {
		return err
	}
	if errors.Is(b.LinesErr(), elfutil.ErrNoZlib) && b.Zlib == nil {
		// Go's gc toolchain compresses DWARF; TinyGo does not. The inflater is
		// configured once a binary proves to need it, and kept.
		zr := new(zlib.Reader)
		if err := zr.Configure(zlib.DefaultConfig()); err != nil {
			return err
		}
		b.Zlib = zr
		if err := b.Analyze(dst, f, layout); err != nil {
			return err
		}
	}
	if err := b.LinesErr(); err != nil && cfg.verbose {
		fmt.Fprintf(os.Stderr, "memci: %s: no source positions: %v\n", elf, err)
	}
	return nil
}

// loadScript reads t's linker script, as the checkout at dir has it, with the
// scripts it includes. An INCLUDE is looked for beside the script, in the
// directory above it -- TinyGo's targets include each other as
// "targets/arm.ld" -- and in the checkout. One found in none of them is left
// out; resolving the regions then fails if they needed it.
func loadScript(sc *xld.Script, t target, dir string) error {
	path := os.ExpandEnv(t.LD)
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	sc.Reset(nil)
	for _, d := range t.Defsym {
		if err := sc.Defsym(d); err != nil {
			return fmt.Errorf("defsym %q: %w", d, err)
		}
	}
	parse := func(path string) error {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := sc.Parse(bytes.NewReader(data)); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		return nil
	}
	if err := parse(path); err != nil {
		return err
	}
	scriptDir := filepath.Dir(path)
	for i := 0; i < sc.NumIncludes(); i++ {
		name := string(sc.Include(i))
		for _, base := range []string{scriptDir, filepath.Dir(scriptDir), dir} {
			p := name
			if !filepath.IsAbs(p) {
				p = filepath.Join(base, name)
			}
			if _, err := os.Stat(p); err == nil {
				if err := parse(p); err != nil {
					return err
				}
				break
			}
		}
	}
	if err := sc.Resolve(); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// gitMetadata describes the commit checked out at dir, from git and, in a
// GitHub Actions run, from the workflow's environment and event.
func gitMetadata(cfg config, dir string) (membrowse.Git, error) {
	var g membrowse.Git
	out, err := command(cfg, dir, []string{"git", "log", "-1", "--format=%H%n%P%n%cI%n%an%n%ae%n%B"})
	if err != nil {
		return g, err
	}
	f := strings.SplitN(string(out), "\n", 6)
	if len(f) < 6 {
		return g, fmt.Errorf("unexpected git log output %q", out)
	}
	if g.Commit, err = membrowse.ParseHash(f[0]); err != nil {
		return g, err
	}
	if parents := strings.Fields(f[1]); len(parents) > 0 {
		if g.Parent, err = membrowse.ParseHash(parents[0]); err != nil {
			return g, err
		}
	}
	if g.Time, err = time.Parse(time.RFC3339, f[2]); err != nil {
		return g, err
	}
	g.AuthorName, g.AuthorEmail = f[3], f[4]
	g.Message = strings.TrimRight(f[5], "\n")

	// A shallow clone, as CI makes, has only as much history as it fetched.
	out, err = command(cfg, dir, []string{"git", "rev-list", "--first-parent",
		"--max-count=" + strconv.Itoa(membrowse.MaxAncestry), "HEAD"})
	if err != nil {
		return g, err
	}
	for _, line := range strings.Fields(string(out)) {
		h, err := membrowse.ParseHash(line)
		if err != nil {
			return g, err
		}
		if g.Ancestry.Push(h) != nil {
			break
		}
	}
	if out, err = command(cfg, dir, []string{"git", "tag", "--points-at", "HEAD"}); err == nil {
		g.Tags = strings.Fields(string(out))
	}

	g.Repository = os.Getenv("GITHUB_REPOSITORY")
	g.Branch = os.Getenv("GITHUB_HEAD_REF") // Set on pull_request events only.
	if g.Branch == "" {
		g.Branch = os.Getenv("GITHUB_REF_NAME")
	}
	if g.Branch == "" {
		if out, err := command(cfg, dir, []string{"git", "rev-parse", "--abbrev-ref", "HEAD"}); err == nil {
			if b := strings.TrimSpace(string(out)); b != "HEAD" {
				g.Branch = b
			}
		}
	}
	if path := os.Getenv("GITHUB_EVENT_PATH"); path != "" {
		if data, err := os.ReadFile(path); err == nil {
			var ev struct {
				PullRequest struct {
					Number int    `json:"number"`
					Title  string `json:"title"`
				} `json:"pull_request"`
				Repository struct {
					DefaultBranch string `json:"default_branch"`
				} `json:"repository"`
			}
			if jsonx.Decode(data, &ev, 0) == nil {
				g.PRNumber, g.PRName = ev.PullRequest.Number, ev.PullRequest.Title
				g.DefaultBranch = ev.Repository.DefaultBranch
			}
		}
	}
	return g, nil
}

// benchMetrics turns benchmark medians into portal metrics named
// "<package>.<benchmark> B/op" and "... allocs/op", the package relative to
// module, in requests of at most the portal's limit. A benchmark whose name is
// too long for the portal is left out with a warning.
func benchMetrics(head map[key]*Metrics, module, target string, commit membrowse.Hash) []membrowse.MetricsRequest {
	keys := make([]key, 0, len(head))
	for k := range head {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b key) int {
		return strings.Compare(a.group+"\x00"+a.name, b.group+"\x00"+b.name)
	})
	var reqs []membrowse.MetricsRequest
	add := func(name, unit string, v float64) {
		if len(reqs) == 0 || reqs[len(reqs)-1].Full() {
			reqs = append(reqs, membrowse.MetricsRequest{})
			reqs[len(reqs)-1].Reset(target, commit)
		}
		if err := reqs[len(reqs)-1].Add(name, unit, v); err != nil {
			fmt.Fprintf(os.Stderr, "memci: leaving out metric %q: %v\n", name, err)
		}
	}
	for _, k := range keys {
		m := head[k]
		name := k.name
		// The module's own root package, and a benchmark with none, need no
		// qualifier.
		if pkg := trimPkg(k.group, module); pkg != "." && pkg != "—" {
			name = pkg + "." + name
		}
		if v, ok := median(m.BytesPerOp); ok {
			add(name+" B/op", "B/op", v)
		}
		if v, ok := median(m.AllocsPerOp); ok {
			add(name+" allocs/op", "allocs/op", v)
		}
	}
	return reqs
}

// changeRows maps one kind of the portal's changes onto report rows, as
// sizeRows does bindiff's entries: the portal then computes the diffs the
// report shows.
func changeRows(target string, c *membrowse.ChangeSet) []Row {
	var rows []Row
	row := func(ch membrowse.Change) Row {
		return Row{Group: target, Name: ch.Name, Unit: "bytes"}
	}
	for _, ch := range c.Added {
		r := row(ch)
		r.Head, r.headOK = float64(ch.Size), true
		rows = append(rows, r)
	}
	for _, ch := range c.Removed {
		r := row(ch)
		r.Base, r.baseOK = float64(ch.Size), true
		rows = append(rows, r)
	}
	for _, chs := range [][]membrowse.Change{c.Modified, c.Moved} {
		for _, ch := range chs {
			r := row(ch)
			r.Head, r.headOK = float64(ch.Size), true
			r.Base, r.baseOK = r.Head, true
			if ch.Old != nil && ch.Old.Size != nil {
				r.Base = float64(*ch.Old.Size)
			}
			rows = append(rows, r)
		}
	}
	return rows
}

// membrowseOnly is memci -membrowse-only: it writes the MemBrowse upload bodies
// of the -head checkout and nothing else. Only the targets with
// "membrowse": true are built, and the benchmarks named by -bench run once, for
// metrics.json. There is no base to build or diff against and no report.
//
// With -membrowse-identical nothing is built at all: the reports carry no
// analysis.
func membrowseOnly(cfg config) error {
	switch {
	case cfg.membrowseDir == "":
		return errors.New("-membrowse-only needs -membrowse-dir")
	case cfg.baseDir != "":
		return errors.New("-membrowse-only builds the -head checkout alone; -base has no use with it")
	case cfg.out != "":
		return errors.New("-membrowse-only writes no report; -o has no use with it")
	case cfg.targets == "" && cfg.targetsJSON == "":
		return errors.New("-membrowse-only: nothing to report: -targets and -targets-json are both empty")
	}
	dir, err := os.MkdirTemp("", "memci")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	targets, err := targetsFor(cfg, dir)
	if err != nil {
		return err
	}
	targets = slices.DeleteFunc(targets, func(t target) bool { return !t.Membrowse })
	if len(targets) == 0 {
		return errors.New(`-membrowse-only: no target has "membrowse": true`)
	}
	mb, err := newMBWriter(cfg)
	if err != nil {
		return err
	}
	for _, t := range targets {
		var headPath string
		if !cfg.membrowseIdentical {
			if err := build(cfg, t, cfg.headDir); err != nil {
				return fmt.Errorf("building %s at %s: %w", t.Name, cfg.headRef, err)
			}
			headPath = t.elfPath(cfg.headDir)
		}
		if err := mb.report(cfg, t, headPath); err != nil {
			return err
		}
		if headPath != "" {
			if err := saveArtifacts(cfg, t, "", headPath, nil); err != nil {
				return fmt.Errorf("keeping artifacts of %s: %w", t.Name, err)
			}
		}
	}
	if cfg.benchPattern != "" {
		out, err := goCmd(cfg, cfg.headDir, benchArgs(cfg)...)
		if err != nil {
			return fmt.Errorf("benchmarking %s: %w", cfg.headRef, err)
		}
		head, err := parseBench(bytes.NewReader(out))
		if err != nil {
			return err
		}
		if err := mb.metrics(head, modulePath(cfg, cfg.headDir)); err != nil {
			return err
		}
	}
	return nil
}
