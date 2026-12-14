// Command memci compares the memory cost of a change against its base
// revision and renders a Markdown report of what moved. Without a base it
// measures the head alone, for its MemBrowse reports.
//
// It measures two things, both of which are reproducible enough to gate on,
// unlike wall-clock timings:
//
//   - benchmark allocations, from `go test -bench -benchmem`, and
//   - binary size, from the binaries' symbol tables and debug information.
//
// Both revisions are measured in the same job on the same runner with the same
// toolchain, so a difference in the report is a difference in the code. Rows
// whose measurement did not move are dropped: the report is a list of changes,
// not a dashboard.
//
//	memci -base ../base -targets ./cmd/... -o report.md -data memci.json
//
// What was measured can be written to a file with -data, which memci -publish
// reads in a later job: it uploads the run to MemBrowse and renders the report
// linking the upload, as memci/publish does.
//
//	memci -publish memci.json -o comment.md
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/soypat/memci/membrowse"
)

// defaultMarker is the HTML comment embedded in the report so a PR commenter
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
	tolBytes         float64
	tolPct           float64
	top              int
	failOnGrowth     int64
	title            string
	marker           string
	out              string
	data             string
	artifactsDir     string
	publish          string
	membrowseURL     string
	identical        bool
	verbose          bool
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "memci:", err)
		os.Exit(1)
	}
}

func run() error {
	var cfg config
	flag.StringVar(&cfg.baseDir, "base", "", "Directory holding the base revision's checkout. Without it the head is measured alone for its MemBrowse reports: nothing is compared, and only targets with \"membrowse\": true are built.")
	flag.StringVar(&cfg.headDir, "head", ".", "Directory holding the revision under test.")
	flag.StringVar(&cfg.baseRef, "base-ref", "base", "Label for the base revision in the report.")
	flag.StringVar(&cfg.headRef, "head-ref", "head", "Label for the head revision in the report.")
	flag.StringVar(&cfg.benchPattern, "bench", "./...", "Package pattern to benchmark. Empty skips benchmarks.")
	flag.StringVar(&cfg.count, "count", "5", "Benchmark -count. Metrics are reported as the median of the runs.")
	flag.StringVar(&cfg.benchtime, "benchtime", "1000x", "Benchmark -benchtime. A fixed iteration count keeps B/op comparable between revisions.")
	flag.StringVar(&cfg.testTimeout, "timeout", "20m", "Benchmark -timeout.")
	flag.StringVar(&cfg.targets, "targets", "", "Comma separated package patterns to build with the host toolchain and size-profile.")
	flag.StringVar(&cfg.targetsJSON, "targets-json", "", "JSON array of builds to size-profile, or the path of a .json file holding one. Each entry has build, elf and optionally name, mem, membrowse, ld, defsym, omit_regions, toolchain_command and upload_artifacts.")
	flag.StringVar(&cfg.kind, "kind", "package", "Granularity of the size tables: segment, section, symbol, package, file or line.")
	flag.String("bindiff", "", "Deprecated and ignored: memci sizes binaries itself.")
	flag.Float64Var(&cfg.tolBytes, "tol-bytes", 8, "Ignore B/op changes smaller than this many bytes. Allocation counts and binary sizes are always exact.")
	flag.Float64Var(&cfg.tolPct, "tol-pct", 1, "Ignore B/op changes smaller than this percentage.")
	flag.IntVar(&cfg.top, "top", 25, "Show at most this many rows per table, largest changes first. 0 shows all.")
	flag.Int64Var(&cfg.failOnGrowth, "fail-on-growth", -1, "Exit non-zero if a target's binary grows by more than this many bytes. Negative disables.")
	flag.StringVar(&cfg.title, "title", "", "Report heading. The default names the two revisions being compared.")
	flag.StringVar(&cfg.marker, "marker", defaultMarker, "HTML comment the report starts with, so a commenter can update it in place: letters, digits, spaces and -_.:/= only.")
	flag.StringVar(&cfg.out, "o", "", "Write the report here instead of stdout.")
	flag.StringVar(&cfg.data, "data", "", "Write what was measured here as JSON, for -publish.")
	flag.StringVar(&cfg.artifactsDir, "artifacts-dir", "", "Copy the files each target's upload_artifacts names here, in a directory per target.")
	flag.StringVar(&cfg.publish, "publish", "", "Render the report of the run -data wrote to this file, and do nothing else. With MEMBROWSE_API_KEY set, first upload the run's MemBrowse reports and benchmark metrics, and link the reports. In GitHub Actions only a workflow_run job may upload, as memci/publish does.")
	flag.StringVar(&cfg.membrowseURL, "membrowse-url", membrowse.DefaultBaseURL, "MemBrowse portal origin for -publish.")
	flag.BoolVar(&cfg.identical, "identical", false, "Mark every MemBrowse report identical to its parent's, for a commit no build depends on, such as one changing docs alone: the reports carry no analysis. Without -base nothing is built.")
	flag.BoolVar(&cfg.verbose, "v", false, "Log each command as it runs.")
	flag.Parse()

	if cfg.publish != "" {
		// Progress goes to standard output, where GitHub Actions reads
		// workflow commands, unless the report does.
		log := io.Writer(os.Stdout)
		if cfg.out == "" {
			log = os.Stderr
		}
		return publish(cfg, log)
	}

	if cfg.benchPattern == "" && cfg.targets == "" && cfg.targetsJSON == "" {
		return errors.New("nothing to measure: -bench, -targets and -targets-json are all empty")
	}
	r, err := measure(cfg)
	if err != nil {
		return err
	}
	if cfg.data != "" {
		if err := writeRun(cfg.data, r); err != nil {
			return err
		}
	}
	if err := writeReport(cfg.out, r, nil); err != nil {
		return err
	}
	// The budget is applied per target rather than to the sum: a flash budget
	// and a host binary's download size are different limits that happen to be
	// spelled with the same flag, and adding them together would gate on a
	// number that means nothing.
	for _, t := range r.Targets {
		if growth := t.Head - t.Base; !t.HeadOnly && cfg.failOnGrowth >= 0 && growth > cfg.failOnGrowth {
			return fmt.Errorf("%s grew by %d bytes, over the %d byte budget", t.Name, growth, cfg.failOnGrowth)
		}
	}
	return nil
}

// writeReport renders r's report, linking the MemBrowse reports in links, to
// the file at path, or to standard output for "".
func writeReport(path string, r *Run, links map[string]string) error {
	if path == "" {
		return render(os.Stdout, r, links)
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if err := render(f, r, links); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
