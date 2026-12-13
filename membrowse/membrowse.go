// Package membrowse builds the documents the MemBrowse portal exchanges with
// its clients, and reads the portal's replies. It does no I/O of its own: a
// client sends what [Report.AppendJSON] and [MetricsRequest.AppendJSON] write
// to the paths below and decodes replies with [DecodeResponse].
//
// The memory analysis is built from tinyboot's binary readers rather than
// alongside them: an [Analysis] holds [xobj.Section] and [xobj.Symbol] values,
// [xld.Region] values from the linker script and [xelf.ProgHeader] values as
// they are, plus what membrowse adds: names, region placement and usage, and
// source positions.
//
// Building one follows the style of those readers. Tables grow and are then
// reused; names are read from the binary straight into one byte arena and
// referred to by [Str]; errors are constants. A [Builder] analyzing binary
// after binary into the same [Analysis] allocates nothing once its tables have
// grown to fit, and encoding a request into a reused buffer allocates nothing
// at all. Where the portal bounds a request, so does the type: a
// [MetricsRequest] is a fixed array of [MaxMetrics] metrics.
//
// [xobj.Section]: https://pkg.go.dev/github.com/soypat/tinyboot/build/xobj#Section
// [xobj.Symbol]: https://pkg.go.dev/github.com/soypat/tinyboot/build/xobj#Symbol
// [xld.Region]: https://pkg.go.dev/github.com/soypat/tinyboot/build/xld#Region
// [xelf.ProgHeader]: https://pkg.go.dev/github.com/soypat/tinyboot/build/xelf#ProgHeader
package membrowse

//go:generate stringer -linecomment -output=stringers.go -type=mbErr

// Portal endpoints, relative to [DefaultBaseURL].
const (
	DefaultBaseURL = "https://api.membrowse.com"
	PathUpload     = "/upload"  // POST a [Report].
	PathMetrics    = "/metrics" // POST a [MetricsRequest].
	PathSummary    = "/summary" // GET with a [SummaryQuery].
)

// Limits the portal enforces on a request.
const (
	MaxMetrics    = 200 // Metrics in one [MetricsRequest].
	MaxMetricName = 100 // Bytes in a metric's name.
	MaxMetricUnit = 32  // Bytes in a metric's unit.
	MaxAncestry   = 200 // Commits in [Git.Ancestry].
)

// mbErr is an error this package returns. Its values are constants below 256,
// which the runtime boxes into an interface from a static table, so returning
// one never allocates.
type mbErr uint8

func (e mbErr) Error() string { return e.String() }

const (
	_ mbErr = iota

	ErrMetricsFull      // too many metrics for one request
	ErrMetricName       // metric name empty or too long
	ErrMetricUnit       // metric unit too long
	ErrNotFinite        // metric value not finite
	ErrDuplicateMetric  // metric named twice in one request
	ErrBadHash          // malformed commit hash
	ErrAncestryFull     // ancestry already holds the most commits the portal accepts
	ErrNoLoadedSections // binary has no loaded sections
	ErrNoProgress       // line table unit did not advance
	ErrNoReport         // MemBrowse has no report for the commit
)

// resize returns s with length n, reusing its memory when it already has room.
func resize[T any](s []T, n int) []T {
	if cap(s) < n {
		return make([]T, n)
	}
	return s[:n]
}
