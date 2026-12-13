// Command memci compares the memory cost of a change against its base
// revision and renders a Markdown report of what moved.
//
// It measures two things, both of which are reproducible enough to gate on,
// unlike wall-clock timings:
//
//   - benchmark allocations, from `go test -bench -benchmem`, and
//   - binary size, by way of the bindiff command.
//
// Both revisions are measured in the same job on the same runner with the same
// toolchain, so a difference in the report is a difference in the code. Rows
// whose measurement did not move are dropped: the report is a list of changes,
// not a dashboard.
//
//	memci -base ../base -targets ./cmd/... -bindiff bindiff -o report.md
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/soypat/memci/internal/jsonx"
	"github.com/soypat/memci/membrowse"
)

// marker is the default HTML comment embedded in the report so a PR commenter
// can find and update its own previous comment instead of posting duplicates.
const defaultMarker = "<!-- memci -->"

type config struct {
	baseDir, headDir string
	baseRef, headRef string
	benchPattern     string
	count            string
	benchtime        string
	testTimeout      string
	targets          string
	targetsJSON      string
	kind             string
	bindiff          string
	tolBytes         float64
	tolPct           float64
	top              int
	failOnGrowth     int64
	title            string
	marker           string
	out              string
	membrowseDir     string
	artifactsDir     string
	membrowseUpload  string
	membrowseURL     string
	verbose          bool

	// The MemBrowse comment and budget options of -membrowse-upload.
	membrowseComment      string
	membrowseTemplate     string
	membrowseNoFooter     bool
	membrowseMinChange    string
	membrowseFailOnAlerts bool
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "memci:", err)
		var ec exitError
		if errors.As(err, &ec) {
			os.Exit(ec.code)
		}
		os.Exit(1)
	}
}

func run() error {
	var cfg config
	flag.StringVar(&cfg.baseDir, "base", "", "Directory holding the base revision's checkout. Required.")
	flag.StringVar(&cfg.headDir, "head", ".", "Directory holding the revision under test.")
	flag.StringVar(&cfg.baseRef, "base-ref", "base", "Label for the base revision in the report.")
	flag.StringVar(&cfg.headRef, "head-ref", "head", "Label for the head revision in the report.")
	flag.StringVar(&cfg.benchPattern, "bench", "./...", "Package pattern to benchmark. Empty skips benchmarks.")
	flag.StringVar(&cfg.count, "count", "5", "Benchmark -count. Metrics are reported as the median of the runs.")
	flag.StringVar(&cfg.benchtime, "benchtime", "1000x", "Benchmark -benchtime. A fixed iteration count keeps B/op comparable between revisions.")
	flag.StringVar(&cfg.testTimeout, "timeout", "20m", "Benchmark -timeout.")
	flag.StringVar(&cfg.targets, "targets", "", "Comma separated package patterns to build with the host toolchain and size-profile.")
	flag.StringVar(&cfg.targetsJSON, "targets-json", "", "JSON array of builds to size-profile, or the path of a .json file holding one. Each entry has build, elf and optionally name, mem, membrowse, ld, defsym and upload_artifacts.")
	flag.StringVar(&cfg.kind, "kind", "package", "bindiff granularity for the size tables: segment, section, symbol, package, file or line.")
	flag.StringVar(&cfg.bindiff, "bindiff", "bindiff", "bindiff command, run from the head directory. May include arguments, e.g. \"go run ./cmd/bindiff\".")
	flag.Float64Var(&cfg.tolBytes, "tol-bytes", 8, "Ignore B/op changes smaller than this many bytes. Allocation counts and binary sizes are always exact.")
	flag.Float64Var(&cfg.tolPct, "tol-pct", 1, "Ignore B/op changes smaller than this percentage.")
	flag.IntVar(&cfg.top, "top", 25, "Show at most this many rows per table, largest changes first. 0 shows all.")
	flag.Int64Var(&cfg.failOnGrowth, "fail-on-growth", -1, "Exit non-zero if total binary growth exceeds this many bytes. Negative disables.")
	flag.StringVar(&cfg.title, "title", "", "Report heading. The default names the two revisions being compared.")
	flag.StringVar(&cfg.marker, "marker", defaultMarker, "HTML marker embedded in the report so a commenter can update in place.")
	flag.StringVar(&cfg.out, "o", "", "Write the report here instead of stdout.")
	flag.StringVar(&cfg.membrowseDir, "membrowse-dir", "", "Write MemBrowse upload bodies here: <target>.upload.json per membrowse target and metrics.json for benchmarks.")
	flag.StringVar(&cfg.artifactsDir, "artifacts-dir", "", "Copy the files each target's upload_artifacts names here, in a directory per target.")
	flag.StringVar(&cfg.membrowseUpload, "membrowse-upload", "", "Send the MemBrowse bodies in this directory, which -membrowse-dir wrote, to the portal, and do nothing else. The API key is read from MEMBROWSE_API_KEY. In GitHub Actions only a workflow_run job may, as memci/publish does.")
	flag.StringVar(&cfg.membrowseURL, "membrowse-url", membrowse.DefaultBaseURL, "MemBrowse portal origin for -membrowse-upload.")
	flag.StringVar(&cfg.membrowseComment, "membrowse-comment", "", "With -membrowse-upload, write the pull request comment the membrowse tool posts for the uploaded commit to this file, from the portal's summary. memci/publish posts it.")
	flag.StringVar(&cfg.membrowseTemplate, "membrowse-comment-template", "", "Go text/template for -membrowse-comment's body, in place of the membrowse tool's default.")
	flag.BoolVar(&cfg.membrowseNoFooter, "membrowse-no-footer", false, "Leave the MemBrowse footer out of -membrowse-comment.")
	flag.StringVar(&cfg.membrowseMinChange, "membrowse-min-change", "", "Mark -membrowse-comment as only updating an existing comment unless a region changed by at least this much, bytes (512, 2KB, 1MB) or percent of its previous use (0.5%), or a budget is exceeded.")
	flag.BoolVar(&cfg.membrowseFailOnAlerts, "membrowse-fail-on-alerts", false, "With -membrowse-upload, exit with status 3 when an uploaded report exceeds a MemBrowse budget, as the membrowse tool does. By default it is a warning.")
	flag.BoolVar(&cfg.verbose, "v", false, "Log each command as it runs.")
	flag.Parse()

	if cfg.membrowseUpload != "" {
		return publish(cfg, os.Stdout)
	}

	if cfg.baseDir == "" {
		flag.Usage()
		return errors.New("-base is required")
	}
	if cfg.benchPattern == "" && cfg.targets == "" && cfg.targetsJSON == "" {
		return errors.New("nothing to measure: -bench, -targets and -targets-json are all empty")
	}

	sections, growths, err := measure(cfg)
	if err != nil {
		return err
	}

	out := os.Stdout
	if cfg.out != "" {
		f, err := os.Create(cfg.out)
		if err != nil {
			return err
		}
		defer f.Close()
		out = f
	}
	title, subtitle := reportTitle(cfg.title, cfg.headRef, cfg.baseRef)
	if err := render(out, cfg.marker, title, subtitle, sections); err != nil {
		return err
	}

	// The budget is applied per target rather than to the sum: a flash budget
	// and a host binary's download size are different limits that happen to be
	// spelled with the same flag, and adding them together would gate on a
	// number that means nothing.
	for _, g := range growths {
		if cfg.failOnGrowth >= 0 && g.bytes > cfg.failOnGrowth {
			return fmt.Errorf("%s grew by %d bytes, over the %d byte budget", g.target, g.bytes, cfg.failOnGrowth)
		}
	}
	return nil
}

// growth is how much one target grew, which is what -fail-on-growth applies to.
type growth struct {
	target string
	bytes  int64
}

// measure runs both halves and returns the report sections along with each
// target's binary growth.
func measure(cfg config) (sections []section, growths []growth, err error) {
	var targets []target
	var dir string
	if cfg.targets != "" || cfg.targetsJSON != "" {
		// The sugar builds into this directory, and every target's base binary
		// is stashed here before the head build overwrites it.
		if dir, err = os.MkdirTemp("", "memci"); err != nil {
			return nil, nil, err
		}
		defer os.RemoveAll(dir)
		if targets, err = targetsFor(cfg, dir); err != nil {
			return nil, nil, err
		}
	}
	// Upload bodies are made for the targets asking for one. The action always
	// passes -membrowse-dir, so a run with none of them reads no git metadata.
	var mb *mbWriter
	if cfg.membrowseDir != "" && slices.ContainsFunc(targets, func(t target) bool { return t.Membrowse }) {
		if mb, err = newMBWriter(cfg); err != nil {
			return nil, nil, err
		}
	}
	if len(targets) > 0 {
		s, g, err := measureSize(cfg, targets, dir, mb)
		if err != nil {
			return nil, nil, err
		}
		sections = append(sections, s)
		growths = g
	}
	if cfg.benchPattern != "" {
		s, err := measureBench(cfg, mb)
		if err != nil {
			return nil, nil, err
		}
		sections = append(sections, s...)
	}
	return sections, growths, nil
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
		if file != "" {
			if names, ok := baseTargetNames(cfg, file); ok {
				for i := range explicit {
					explicit[i].headOnly = !names[explicit[i].Name]
				}
			}
		}
		out = append(out, explicit...)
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

// measureBench benchmarks both revisions and builds the allocation tables.
// With mb, it also writes the head's results as MemBrowse metrics.
func measureBench(cfg config, mb *mbWriter) ([]section, error) {
	args := []string{"test",
		"-run=^$", "-bench=.", "-benchmem",
		"-count=" + cfg.count,
		"-benchtime=" + cfg.benchtime,
		"-timeout=" + cfg.testTimeout,
		cfg.benchPattern,
	}
	baseOut, err := goCmd(cfg, cfg.baseDir, args...)
	if err != nil {
		return nil, fmt.Errorf("benchmarking %s: %w", cfg.baseRef, err)
	}
	headOut, err := goCmd(cfg, cfg.headDir, args...)
	if err != nil {
		return nil, fmt.Errorf("benchmarking %s: %w", cfg.headRef, err)
	}

	base, err := parseBench(bytes.NewReader(baseOut))
	if err != nil {
		return nil, err
	}
	head, err := parseBench(bytes.NewReader(headOut))
	if err != nil {
		return nil, err
	}

	module := modulePath(cfg, cfg.headDir)
	if mb != nil {
		if err := mb.metrics(head, module); err != nil {
			return nil, err
		}
	}
	byteRows, allocRows := benchRows(base, head)

	// Allocation counts are whole numbers produced by the same code path every
	// run, so any change is real and the tolerance stays at zero. Bytes per op
	// is an average over iterations and moves a little on its own, so it gets
	// the configured slack.
	allocRows = keep(allocRows, tolerance{})
	byteRows = keep(byteRows, tolerance{abs: cfg.tolBytes, pct: cfg.tolPct})
	sortRows(allocRows)
	sortRows(byteRows)
	shorten(allocRows, module)
	shorten(byteRows, module)

	note := ""
	if cfg.tolBytes > 0 || cfg.tolPct > 0 {
		note = fmt.Sprintf("_Changes below %s bytes or %s%% are omitted as measurement noise._",
			trimFloat(cfg.tolBytes), trimFloat(cfg.tolPct))
	}
	allocShown, allocMore := trim(allocRows, cfg.top)
	byteShown, byteMore := trim(byteRows, cfg.top)
	sec := section{
		scope: quantity(len(head), "benchmark", "benchmarks"),
		tables: []table{
			{heading: "allocs/op", group: "Package", item: "Benchmark",
				format: trimFloat, rows: allocShown, omitted: allocMore},
			{heading: "B/op", note: note, group: "Package", item: "Benchmark",
				format: trimFloat, rows: byteShown, omitted: byteMore},
		},
	}
	sec.headline = allocHeadline(allocRows, byteRows)
	return []section{sec}, nil
}

// allocHeadline states what the benchmarks did in one clause.
//
// The two figures are the net across the benchmarks that moved, which is a
// severity indicator rather than a measurement of anything -- bytes per op do
// not add up across different benchmarks -- so the sentence says how many
// benchmarks it is summing over and the table below gives them one by one.
func allocHeadline(allocRows, byteRows []Row) string {
	changed := make(map[key]bool)
	var netAllocs, netBytes float64
	for _, r := range allocRows {
		changed[key{r.Group, r.Name}] = true
		netAllocs += r.Delta()
	}
	for _, r := range byteRows {
		changed[key{r.Group, r.Name}] = true
		netBytes += r.Delta()
	}
	if len(changed) == 0 {
		return "Allocations unchanged."
	}
	var parts []string
	if netAllocs != 0 {
		parts = append(parts, signedBy(netAllocs, trimFloat)+" allocs/op")
	}
	if netBytes != 0 {
		parts = append(parts, signedBy(netBytes, trimFloat)+" B/op")
	}
	across := quantity(len(changed), "benchmark", "benchmarks")
	if len(parts) == 0 {
		// Rises and falls that cancel out. The net is zero and the code still
		// moved, so the count is the whole of what there is to say.
		return fmt.Sprintf("Allocations changed across %s.", across)
	}
	return fmt.Sprintf("Allocations %s across %s.", strings.Join(parts, ", "), across)
}

// measureSize builds each target on both revisions and diffs the results with
// bindiff. With mb, it also writes each target's MemBrowse report.
func measureSize(cfg config, targets []target, dir string, mb *mbWriter) (section, []growth, error) {
	if len(targets) == 0 {
		return section{}, nil, errors.New("no targets to build")
	}
	var sec section
	var growths []growth
	var totalRows []Row   // One per compared target, for the totals table.
	var compared []target // Targets the base also builds.
	var summaries, fresh []string
	for i, t := range targets {
		var basePath string
		if !t.headOnly {
			if err := build(cfg, t, cfg.baseDir); err != nil {
				return section{}, nil, fmt.Errorf("building %s at %s: %w", t.Name, cfg.baseRef, err)
			}
			basePath = filepath.Join(dir, fmt.Sprintf("base-%d-%s", i, filepath.Base(t.ELF)))
			if err := stash(t.elfPath(cfg.baseDir), basePath); err != nil {
				return section{}, nil, fmt.Errorf("%s at %s: %w", t.Name, cfg.baseRef, err)
			}
		}
		if err := build(cfg, t, cfg.headDir); err != nil {
			return section{}, nil, fmt.Errorf("building %s at %s: %w", t.Name, cfg.headRef, err)
		}
		headPath := t.elfPath(cfg.headDir)

		var raw []byte
		var err error
		if !t.headOnly {
			if raw, err = command(cfg, cfg.headDir, bindiffArgv(cfg, t, basePath, headPath)); err != nil {
				return section{}, nil, fmt.Errorf("diffing %s: %w", t.Name, err)
			}
		}
		if mb != nil && t.Membrowse {
			if err := mb.report(cfg, t, basePath, headPath); err != nil {
				return section{}, nil, err
			}
		}
		if err := saveArtifacts(cfg, t, basePath, headPath, raw); err != nil {
			return section{}, nil, fmt.Errorf("keeping artifacts of %s: %w", t.Name, err)
		}
		if t.headOnly {
			fresh = append(fresh, "`"+t.Name+"`")
			continue
		}
		compared = append(compared, t)

		rows, sum, err := sizeRows(t.Name, raw)
		if err != nil {
			return section{}, nil, err
		}
		growths = append(growths, growth{target: t.Name, bytes: sum.Delta})
		if sum.Delta != 0 {
			summaries = append(summaries, fmt.Sprintf("`%s` %s", t.Name, signedBy(float64(sum.Delta), humanBytes)))
		}
		totalRows = append(totalRows, Row{
			Name: t.Name, Unit: "bytes", Flags: targetFlags(t),
			Base: float64(sum.Old), Head: float64(sum.New),
			baseOK: sum.Old != 0, headOK: sum.New != 0,
		})

		rows = keep(rows, tolerance{})
		sortRows(rows)
		if len(rows) == 0 {
			if sum.Delta == 0 {
				sec.unchanged = append(sec.unchanged, t.Name)
			}
			continue
		}
		shown, more := trim(rows, cfg.top)
		sec.details = append(sec.details, table{
			// The target is named in the heading and the build line below it, so
			// the rows need only name the unit of attribution.
			heading: fmt.Sprintf("%s — %s", t.Name, signedBy(float64(sum.Delta), humanBytes)),
			note:    commandNote(t),
			item:    cfg.kind,
			format:  humanBytes, rows: shown, omitted: more,
		})
	}

	sec.scope = quantity(len(targets), "binary", "binaries")
	switch {
	case len(compared) == 0:
		// Nothing to compare; the note below says why.
	case len(summaries) == 0:
		sec.headline = "Binary size unchanged."
	case len(compared) == 1:
		sec.headline = fmt.Sprintf("Binary size %s.", signedBy(float64(growths[0].bytes), humanBytes))
	default:
		sec.headline = fmt.Sprintf("Binary size: %s.", strings.Join(summaries, ", "))
	}
	if len(fresh) > 0 {
		// A target the base's build list lacks has no base build: its size is
		// not a change this PR makes to anything, so it is named, not counted.
		sec.notes = append(sec.notes, fmt.Sprintf("New in `%s`'s build list, so not compared: %s.",
			cfg.headRef, strings.Join(fresh, ", ")))
	}
	if t, ok := totalsTable(totalRows, compared); ok {
		sec.tables = append(sec.tables, t)
	}
	sec.detailsSummary = fmt.Sprintf("Breakdown by %s", cfg.kind)
	return sec, growths, nil
}

// quantity renders an amount with the right noun. A firmware repo often has a
// single command and a single benchmark, and "1 binaries" in a PR comment reads
// like a bug.
func quantity(n int, singular, plural string) string {
	if n == 1 {
		return "1 " + singular
	}
	return fmt.Sprintf("%d %s", n, plural)
}

// mainPackages expands the -targets patterns to the main packages they match.
// Only packages present on both revisions are compared; a binary that exists on
// only one side has nothing to diff against.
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
	base, err := list(cfg.baseDir)
	if err != nil {
		return nil, fmt.Errorf("listing targets at %s: %w", cfg.baseRef, err)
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

// shorten rewrites package paths in place to their module-relative form.
func shorten(rows []Row, module string) {
	for i := range rows {
		rows[i].Group = trimPkg(rows[i].Group, module)
	}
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
