// Package membrowse builds the documents the MemBrowse portal exchanges with
// its clients, and reads the portal's replies. It does no I/O of its own: a
// client sends what [Report.AppendJSON] and [MetricsRequest.AppendJSON] write
// to the paths below and decodes replies with [DecodeResponse].
//
// A report's memory analysis is a [footprint.Analysis] in the portal's terms,
// which [AppendAnalysis] writes: ELF enums named as pyelftools names them,
// sections typed code, data or rodata, symbols at their ELF values.
//
// Encoding a request into a reused buffer allocates nothing. Where the portal
// bounds a request, so does the type: a [MetricsRequest] is a fixed array of
// [MaxMetrics] metrics.
package membrowse

//go:generate stringer -linecomment -output=stringers.go -type=mbErr

// Portal endpoints, relative to [DefaultBaseURL].
const (
	DefaultBaseURL = "https://api.membrowse.com"
	PathUpload     = "/upload"  // POST a [Report].
	PathMetrics    = "/metrics" // POST a [MetricsRequest].
)

// A request is authenticated by an API key, as "Authorization: Bearer <key>",
// or, when it has a [ForkPR], by this header instead.
const (
	HeaderAuthType = "X-Auth-Type"
	AuthTokenless  = "github-tokenless"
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

	ErrMetricsFull     // too many metrics for one request
	ErrMetricName      // metric name empty or too long
	ErrMetricUnit      // metric unit too long
	ErrNotFinite       // metric value not finite
	ErrDuplicateMetric // metric named twice in one request
	ErrBadHash         // malformed commit hash
	ErrAncestryFull    // ancestry already holds the most commits the portal accepts
)
