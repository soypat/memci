package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/soypat/archive/zlib"
	"github.com/soypat/memci/footprint"
	"github.com/soypat/memci/internal/jsonx"
	"github.com/soypat/memci/membrowse"
	"github.com/soypat/tinyboot/build/elfutil"
	"github.com/soypat/tinyboot/build/xld"
)

// version names this build of memci when Go cannot: the action sets it to the
// ref it is used at with -ldflags -X, as its downloaded source has no version
// control to stamp the build from, which leaves Go's "(devel)".
var version string

// measure builds, analyzes and benchmarks both revisions, and returns what
// they measured.
func measure(cfg config) (*Run, error) {
	run := &Run{
		Version: runVersion,
		Title:   cfg.title, Marker: cfg.marker,
		BaseRef: cfg.baseRef, HeadRef: cfg.headRef,
		Top: cfg.top,
	}
	if cfg.baseDir == "" {
		run.BaseRef = "" // Nothing is compared.
	}
	if !validMarker(cfg.marker) {
		return nil, fmt.Errorf("-marker %q: want an HTML comment of at most %d bytes of letters, digits, spaces and -_.:/=", cfg.marker, maxMarker)
	}
	kind, err := footprint.ParseKind(cfg.kind)
	if err != nil {
		return nil, fmt.Errorf("-kind: %w", err)
	}
	run.Tool = version
	if info, ok := debug.ReadBuildInfo(); ok && run.Tool == "" {
		run.Tool = info.Main.Version
	}
	if cfg.targets != "" || cfg.targetsJSON != "" {
		// The sugar builds into this directory, and every target's base binary
		// is stashed here before the head build overwrites it.
		dir, err := os.MkdirTemp("", "memci")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(dir)
		targets, err := targetsFor(cfg, dir)
		if err != nil {
			return nil, err
		}
		run.Kind = kind.String()
		if err := measureSize(cfg, run, kind, targets, dir); err != nil {
			return nil, err
		}
	}
	if cfg.benchPattern != "" {
		if run.Bench, err = measureBench(cfg); err != nil {
			return nil, err
		}
	}
	return run, run.check()
}

// targetsFor assembles the build list from both spellings. The sugar comes
// first so that -targets and -targets-json can be combined.
func targetsFor(cfg config, outDir string) ([]target, error) {
	var out []target
	if cfg.targets != "" {
		sugar, err := sugarTargets(cfg, outDir)
		if err != nil {
			return nil, err
		}
		out = append(out, sugar...)
	}
	if cfg.targetsJSON != "" {
		raw, file, err := loadBuilds(cfg)
		if err != nil {
			return nil, err
		}
		explicit, err := parseTargets(raw)
		if err != nil {
			return nil, err
		}
		if file != "" && cfg.baseDir != "" {
			if names, ok := baseTargetNames(cfg, file); ok {
				for i := range explicit {
					explicit[i].headOnly = !names[explicit[i].Name]
				}
			}
		}
		out = append(out, explicit...)
	}
	if cfg.baseDir == "" {
		// Nothing is compared, so a target is built for its MemBrowse report
		// alone.
		out = slices.DeleteFunc(out, func(t target) bool { return !t.Membrowse })
		if len(out) == 0 {
			return nil, errors.New(`without -base only targets with "membrowse": true are built, and none has it`)
		}
		for i := range out {
			out[i].headOnly = true
		}
	}
	return out, uniqueNames(out)
}

// loadBuilds returns the build list JSON, read from a file when -targets-json
// names one rather than carrying the document inline, and that file's path as
// given, or "" for an inline list.
//
// The path resolves against the head checkout, so the list travels with the
// code: a PR that adds a command adds its target in the same commit, and both
// revisions are then built the way that PR asks for.
func loadBuilds(cfg config) (raw, file string, err error) {
	spec := strings.TrimSpace(cfg.targetsJSON)
	if strings.HasPrefix(spec, "[") || !strings.HasSuffix(spec, ".json") {
		return spec, "", nil
	}
	path := spec
	if !filepath.IsAbs(path) {
		path = filepath.Join(cfg.headDir, path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", "", fmt.Errorf("reading the build list: %w", err)
	}
	return string(b), spec, nil
}

// baseTargetNames returns the names of the targets the base checkout's copy
// of the build list file has. A target the head adds is then built on the
// head alone: the base has no reason to build it, and its build failing there
// is no fault of the change. A base without the file has no targets, as when
// a PR introduces the list. ok is false when the base's list cannot say --
// a path outside the checkout, or a file that does not read -- and every
// target is built on both sides.
//
// Only names are read, and leniently, since the base may predate a field.
func baseTargetNames(cfg config, file string) (names map[string]bool, ok bool) {
	if filepath.IsAbs(file) {
		return nil, false
	}
	b, err := os.ReadFile(filepath.Join(cfg.baseDir, file))
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]bool{}, true
	}
	var list []struct {
		Name string `json:"name"`
		ELF  string `json:"elf"`
	}
	if err == nil {
		err = jsonx.Decode(b, &list, 0)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "memci: building every target on both revisions: reading %s's build list: %v\n", cfg.baseRef, err)
		return nil, false
	}
	names = make(map[string]bool, len(list))
	for _, t := range list {
		if t.Name == "" {
			t.Name = defaultName(t.ELF)
		}
		names[t.Name] = true
	}
	return names, true
}

// measureBench benchmarks both revisions, or the head alone without a base.
func measureBench(cfg config) (*Benchmarks, error) {
	args := []string{"test",
		"-run=^$", "-bench=.", "-benchmem",
		"-count=" + cfg.count,
		"-benchtime=" + cfg.benchtime,
		"-timeout=" + cfg.testTimeout,
		cfg.benchPattern,
	}
	var base map[key]*Metrics
	if cfg.baseDir != "" {
		out, err := goCmd(cfg, cfg.baseDir, args...)
		if err != nil {
			return nil, fmt.Errorf("benchmarking %s: %w", cfg.baseRef, err)
		}
		if base, err = parseBench(bytes.NewReader(out)); err != nil {
			return nil, err
		}
	}
	headOut, err := goCmd(cfg, cfg.headDir, args...)
	if err != nil {
		return nil, fmt.Errorf("benchmarking %s: %w", cfg.headRef, err)
	}
	head, err := parseBench(bytes.NewReader(headOut))
	if err != nil {
		return nil, err
	}
	return &Benchmarks{
		TolBytes: cfg.tolBytes, TolPct: cfg.tolPct,
		Module:  modulePath(cfg, cfg.headDir),
		Results: benchResults(base, head),
	}, nil
}

// sizer analyzes and profiles the builds of targets. One Builder, Script and
// pair of Analyses and Profiles serve every target and both revisions, so
// measuring many targets costs the memory of the largest.
type sizer struct {
	kind               footprint.Kind
	builder            footprint.Builder
	script             xld.Script
	base, head         footprint.Analysis
	baseProf, headProf footprint.Profile
	diff               []footprint.Change
	baseBuf, headBuf   []byte // Encoded memory_analysis of each build.
}

// measureSize builds each target on both revisions and adds what each
// measured to run.
func measureSize(cfg config, run *Run, kind footprint.Kind, targets []target, dir string) error {
	s := &sizer{kind: kind}
	s.builder.GoRoots, s.builder.ModCache = toolchainRoots(cfg)
	if slices.ContainsFunc(targets, func(t target) bool { return t.Membrowse }) {
		git, err := gitMetadata(cfg, cfg.headDir)
		if err != nil {
			return fmt.Errorf("reading %s's commit: %w", cfg.headRef, err)
		}
		// The portal compares a report with its parent's, so the parent is the
		// base measured against, as the membrowse tool files it: the first
		// parent of GitHub's merge on a pull request, the tip a push replaced.
		// Without a base it is the commit's own.
		if cfg.baseDir != "" {
			out, err := command(cfg, cfg.baseDir, []string{"git", "rev-parse", "HEAD"})
			if err == nil {
				git.Parent, err = membrowse.ParseHash(bytes.TrimSpace(out))
			}
			if err != nil {
				return fmt.Errorf("reading %s's commit: %w", cfg.baseRef, err)
			}
		}
		run.Git = gitRunOf(&git)
	}
	for i, t := range targets {
		if cfg.identical && t.Membrowse && t.headOnly {
			// Its report reuses its parent's and nothing compares it: there
			// is nothing to build it for.
			run.Targets = append(run.Targets, TargetRun{Name: t.Name, Build: t.Build, Mem: t.Mem,
				HeadOnly: true, Membrowse: true, Identical: true})
			continue
		}
		var basePath string
		if !t.headOnly {
			if err := build(cfg, t, cfg.baseDir); err != nil {
				return fmt.Errorf("building %s at %s: %w", t.Name, cfg.baseRef, err)
			}
			basePath = filepath.Join(dir, fmt.Sprintf("base-%d-%s", i, filepath.Base(t.ELF)))
			if err := stash(t.elfPath(cfg.baseDir), basePath); err != nil {
				return fmt.Errorf("%s at %s: %w", t.Name, cfg.baseRef, err)
			}
		}
		if err := build(cfg, t, cfg.headDir); err != nil {
			return fmt.Errorf("building %s at %s: %w", t.Name, cfg.headRef, err)
		}
		headPath := t.elfPath(cfg.headDir)
		tr, err := s.measure(cfg, t, basePath, headPath)
		if err != nil {
			return err
		}
		if err := saveArtifacts(cfg, t, basePath, headPath); err != nil {
			return fmt.Errorf("keeping artifacts of %s: %w", t.Name, err)
		}
		run.Targets = append(run.Targets, tr)
	}
	return nil
}

// measure analyzes both builds of t, the base's at basePath unless t is
// built on the head alone.
func (s *sizer) measure(cfg config, t target, basePath, headPath string) (TargetRun, error) {
	tr := TargetRun{Name: t.Name, Build: t.Build, Mem: t.Mem, HeadOnly: t.headOnly, Membrowse: t.Membrowse}
	// Source lines cost a walk of the line table, which only the source
	// granularities and a MemBrowse report use.
	s.builder.NoLines = !t.Membrowse && s.kind != footprint.KindFile && s.kind != footprint.KindLine
	if err := s.analyze(cfg, t, false, headPath, &s.head, &s.headProf); err != nil {
		return tr, err
	}
	tr.Head = s.headProf.Total()
	if t.Membrowse {
		s.headBuf = membrowse.AppendAnalysis(s.headBuf[:0], &s.head)
	}
	if !t.headOnly {
		if err := s.analyze(cfg, t, true, basePath, &s.base, &s.baseProf); err != nil {
			return tr, err
		}
		tr.Base = s.baseProf.Total()
		tr.Changes = s.changes()
		if t.LD != "" {
			tr.Regions = regions(&s.base, &s.head)
		}
		if t.Membrowse {
			// Identical as the portal sees it: the base is the parent the
			// report names, and the analyses it would be sent encode alike.
			s.baseBuf = membrowse.AppendAnalysis(s.baseBuf[:0], &s.base)
			tr.Identical = bytes.Equal(s.baseBuf, s.headBuf)
		}
	}
	tr.Identical = tr.Identical || t.Membrowse && cfg.identical
	if t.Membrowse && !tr.Identical {
		tr.MemoryAnalysis = bytes.Clone(s.headBuf)
	}
	return tr, nil
}

// analyze analyzes and profiles the build of t at path, made in the base
// checkout or the head's. A linker script the base does not have yet is no
// error: its build is analyzed with regions inferred from its segments.
func (s *sizer) analyze(cfg config, t target, base bool, path string, dst *footprint.Analysis, prof *footprint.Profile) error {
	dir, ref := cfg.headDir, cfg.headRef
	if base {
		dir, ref = cfg.baseDir, cfg.baseRef
	}
	var layout *xld.Script
	if t.LD != "" {
		err := loadScript(&s.script, t, dir)
		switch {
		case err == nil:
			layout = &s.script
		case base && errors.Is(err, fs.ErrNotExist):
		default:
			return fmt.Errorf("linker script of %s at %s: %w", t.Name, ref, err)
		}
	}
	if err := analyzeBinary(cfg, &s.builder, layout, dir, path, dst); err != nil {
		return fmt.Errorf("analyzing %s at %s: %w", t.Name, ref, err)
	}
	for _, name := range t.OmitRegions {
		// The base's script may predate the region; the head's names it, or
		// the name is wrong.
		if !dst.OmitRegion(name) && !base {
			return fmt.Errorf("omit_regions of %s at %s: %s has no region %q", t.Name, ref, t.LD, name)
		}
	}
	if t.ToolchainCommand != "" {
		name, err := toolchain(cfg, t, dir)
		if err != nil {
			return fmt.Errorf("toolchain of %s at %s: %w", t.Name, ref, err)
		}
		dst.SetToolchain(name) // Names it in place of what the binary records.
	}
	if err := dst.Profile(prof, s.kind, t.Mem); err != nil {
		return fmt.Errorf("profiling %s at %s: %w", t.Name, ref, err)
	}
	return nil
}

// changes lists the items whose size differs between the profiles of the
// two builds.
func (s *sizer) changes() []ChangeRun {
	s.diff = footprint.Diff(s.diff[:0], &s.baseProf, &s.headProf)
	var out []ChangeRun
	for _, c := range s.diff {
		var ch ChangeRun
		var p *footprint.Profile
		var e *footprint.Entry
		if c.Base >= 0 {
			p, e = &s.baseProf, &s.baseProf.Entries[c.Base]
			ch.Base = e.Size
		}
		if c.Head >= 0 {
			p, e = &s.headProf, &s.headProf.Entries[c.Head]
			ch.Head = e.Size
		}
		if ch.Base == ch.Head {
			continue
		}
		ch.Name, ch.Section, ch.Line = string(p.Bytes(e.Name)), string(p.Bytes(e.Section)), e.Line
		out = append(out, ch)
	}
	return out
}

// regions pairs the MEMORY regions of both builds' linker scripts by name.
// Regions inferred from a binary, sized by what they hold, are left out.
func regions(base, head *footprint.Analysis) []RegionRun {
	var out []RegionRun
	find := func(a *footprint.Analysis, name string) *footprint.Region {
		for i := range a.Regions {
			if r := &a.Regions[i]; !r.Inferred && string(a.Bytes(r.Name)) == name {
				return r
			}
		}
		return nil
	}
	for i := range head.Regions {
		if r := &head.Regions[i]; !r.Inferred {
			rr := RegionRun{Name: string(head.Bytes(r.Name)), Limit: r.Length, Head: r.Used}
			if b := find(base, rr.Name); b != nil {
				rr.Base = b.Used
			}
			out = append(out, rr)
		}
	}
	for i := range base.Regions {
		if r := &base.Regions[i]; !r.Inferred && find(head, string(base.Bytes(r.Name))) == nil {
			out = append(out, RegionRun{Name: string(base.Bytes(r.Name)), Limit: r.Length, Base: r.Used})
		}
	}
	return out
}

// analyzeBinary analyzes the binary at path, built from the checkout at dir,
// into dst, placing its sections in the regions of layout if not nil.
func analyzeBinary(cfg config, b *footprint.Builder, layout *xld.Script, dir, path string, dst *footprint.Analysis) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	// Source paths are named relative to the checkout, so that both
	// revisions name a file alike and an unchanged build compares equal.
	root, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	b.SourceRoot = filepath.ToSlash(root)
	if err := b.Analyze(dst, f, info.Size(), layout); err != nil {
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
		if err := b.Analyze(dst, f, info.Size(), layout); err != nil {
			return err
		}
	}
	if err := b.LinesErr(); err != nil && cfg.verbose {
		fmt.Fprintf(os.Stderr, "memci: %s: no source positions: %v\n", path, err)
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

// toolchainRoots returns where Go installations and the module cache keep
// source files, which are named by import path rather than by where this
// machine keeps them. A root that cannot be found is left out, and the files
// beneath it keep their full paths.
func toolchainRoots(cfg config) (goRoots []string, modCache string) {
	out, err := command(cfg, cfg.headDir, []string{"go", "env", "GOROOT", "GOMODCACHE"})
	if lines := strings.Split(strings.TrimSpace(string(out)), "\n"); err == nil && len(lines) == 2 {
		goRoots = append(goRoots, filepath.ToSlash(lines[0]))
		modCache = filepath.ToSlash(lines[1])
	}
	tinygoRoot := os.Getenv("TINYGOROOT")
	if _, err := exec.LookPath("tinygo"); tinygoRoot == "" && err == nil {
		if out, err := command(cfg, cfg.headDir, []string{"tinygo", "env", "TINYGOROOT"}); err == nil {
			tinygoRoot = strings.TrimSpace(string(out))
		}
	}
	if tinygoRoot != "" {
		goRoots = append(goRoots, filepath.ToSlash(tinygoRoot))
	}
	return goRoots, modCache
}

// gitMetadata describes the commit checked out at dir, from git and, in a
// GitHub Actions run, from the workflow's environment and event.
func gitMetadata(cfg config, dir string) (membrowse.Git, error) {
	var g membrowse.Git
	out, err := command(cfg, dir, []string{"git", "log", "-1", "--format=%H%n%cI%n%an%n%ae%n%B"})
	if err != nil {
		return g, err
	}
	f := strings.SplitN(string(out), "\n", 5)
	if len(f) < 5 {
		return g, fmt.Errorf("unexpected git log output %q", out)
	}
	if g.Commit, err = membrowse.ParseHash(f[0]); err != nil {
		return g, err
	}
	if g.Time, err = time.Parse(time.RFC3339, f[1]); err != nil {
		return g, err
	}
	g.AuthorName, g.AuthorEmail = f[2], f[3]
	g.Message = strings.TrimRight(f[4], "\n")
	// git log shows no parents for the boundary of a shallow clone, as CI
	// makes; the commit object still names them.
	if out, err = command(cfg, dir, []string{"git", "cat-file", "commit", "HEAD"}); err != nil {
		return g, err
	}
	parents, err := commitParents(out)
	if err != nil {
		return g, err
	}
	if len(parents) > 0 {
		g.Parent = parents[0]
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
	var prHead string
	if path := os.Getenv("GITHUB_EVENT_PATH"); path != "" {
		if data, err := os.ReadFile(path); err == nil {
			var ev struct {
				PullRequest struct {
					Number int    `json:"number"`
					Title  string `json:"title"`
					User   struct {
						Login string `json:"login"`
					} `json:"user"`
					Head struct {
						SHA string `json:"sha"`
					} `json:"head"`
				} `json:"pull_request"`
				Repository struct {
					DefaultBranch string `json:"default_branch"`
				} `json:"repository"`
				Forced bool `json:"forced"` // Push events only.
			}
			if jsonx.Decode(data, &ev, 0) == nil {
				pr := &ev.PullRequest
				g.PRNumber, g.PRName, g.PRAuthor, prHead = pr.Number, pr.Title, pr.User.Login, pr.Head.SHA
				g.DefaultBranch = ev.Repository.DefaultBranch
				// A re-run replays the push's event but resets no branch, as
				// the membrowse tool reasons.
				g.Forced = ev.Forced && os.Getenv("GITHUB_EVENT_NAME") == "push" &&
					os.Getenv("GITHUB_RUN_ATTEMPT") == "1"
			}
		}
	}
	// The ancestry starts at the commit the reports are filed under: on a
	// pull request the head, the second parent of GitHub's merge.
	from := g.Commit
	if len(parents) == 2 && strings.EqualFold(parents[1].String(), prHead) {
		from = parents[1]
	}
	ancestry(cfg, dir, from, &g.Ancestry)
	return g, nil
}

// ancestry sets dst to the first-parent history of commit, newest first, as
// much of it as the portal takes, which it uses to compare past commits that
// have no report. A shallow clone, as CI makes, is deepened first. History
// that cannot be had is left out: it is no reason to fail.
func ancestry(cfg config, dir string, commit membrowse.Hash, dst *membrowse.Ancestry) {
	rev, max := commit.String(), strconv.Itoa(membrowse.MaxAncestry)
	dst.Reset()
	if out, err := command(cfg, dir, []string{"git", "rev-parse", "--is-shallow-repository"}); err == nil && strings.TrimSpace(string(out)) == "true" {
		if _, err := command(cfg, dir, []string{"git", "fetch", "--no-tags", "--quiet", "--depth=" + max, "origin", rev}); err != nil {
			fmt.Fprintf(os.Stderr, "memci: deepening %s's history for MemBrowse: %v\n", rev, err)
		}
	}
	out, err := command(cfg, dir, []string{"git", "rev-list", "--first-parent", "--max-count=" + max, rev})
	if err != nil {
		fmt.Fprintf(os.Stderr, "memci: no MemBrowse ancestry for %s: %v\n", rev, err)
		return
	}
	for _, line := range strings.Fields(string(out)) {
		h, err := membrowse.ParseHash(line)
		if err != nil || dst.Push(h) != nil {
			break
		}
	}
}

// commitParents returns the parents a raw commit object names, in order.
func commitParents(obj []byte) ([]membrowse.Hash, error) {
	var parents []membrowse.Hash
	for _, line := range strings.Split(string(obj), "\n") {
		if line == "" {
			break // The message follows the headers' blank line.
		}
		if sha, ok := strings.CutPrefix(line, "parent "); ok {
			h, err := membrowse.ParseHash(sha)
			if err != nil {
				return nil, err
			}
			parents = append(parents, h)
		}
	}
	return parents, nil
}

// saveArtifacts copies the binaries of t to its directory under
// -artifacts-dir as base-<elf> and head-<elf>, if its upload_artifacts asks
// for them. A target new on the head has no base binary.
func saveArtifacts(cfg config, t target, basePath, headPath string) error {
	if cfg.artifactsDir == "" || !t.keepELF {
		return nil
	}
	dir := filepath.Join(cfg.artifactsDir, fileSafe(t.Name))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	elf := filepath.Base(t.ELF)
	if basePath != "" {
		if err := stash(basePath, filepath.Join(dir, "base-"+elf)); err != nil {
			return err
		}
	}
	return stash(headPath, filepath.Join(dir, "head-"+elf))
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

// mainPackages expands the -targets patterns to the main packages they match.
// Only packages present on both revisions are compared; a binary that exists on
// only one side has nothing to diff against. Without a base, every main
// package of the head is measured.
func mainPackages(cfg config) ([]string, error) {
	list := func(dir string) (map[string]bool, error) {
		args := append([]string{"list", "-f", "{{if eq .Name \"main\"}}{{.ImportPath}}{{end}}"},
			strings.Split(cfg.targets, ",")...)
		out, err := goCmd(cfg, dir, args...)
		if err != nil {
			return nil, err
		}
		set := make(map[string]bool)
		for _, line := range strings.Fields(string(out)) {
			set[line] = true
		}
		return set, nil
	}
	head, err := list(cfg.headDir)
	if err != nil {
		return nil, fmt.Errorf("listing targets at %s: %w", cfg.headRef, err)
	}
	base := head
	if cfg.baseDir != "" {
		if base, err = list(cfg.baseDir); err != nil {
			return nil, fmt.Errorf("listing targets at %s: %w", cfg.baseRef, err)
		}
	}
	var out []string
	for pkg := range head {
		if base[pkg] {
			out = append(out, pkg)
		}
	}
	sort.Strings(out)
	return out, nil
}

// modulePath returns the module path of the checkout, used to shorten package
// names in the report. A failure here is cosmetic, so it is not an error.
func modulePath(cfg config, dir string) string {
	out, err := goCmd(cfg, dir, "list", "-m")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func goCmd(cfg config, dir string, args ...string) ([]byte, error) {
	return command(cfg, dir, append([]string{"go"}, args...))
}

// command runs argv in dir and returns its standard output. Standard error is
// passed through so that build failures and go test diagnostics land in the CI
// log where someone can read them.
func command(cfg config, dir string, argv []string) ([]byte, error) {
	return commandEnv(cfg, dir, argv, nil)
}

// commandEnv is command with extra environment variables, which take precedence
// over the inherited ones.
func commandEnv(cfg config, dir string, argv, env []string) ([]byte, error) {
	if cfg.verbose {
		fmt.Fprintf(os.Stderr, "memci: (%s) %s\n", dir, strings.Join(argv, " "))
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = append(os.Environ(), env...)
	}
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", strings.Join(argv, " "), err)
	}
	return out, nil
}
