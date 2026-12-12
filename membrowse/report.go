package membrowse

import "github.com/soypat/memci/internal/jsonx"

// Report is the body of a POST to [PathUpload]: one target's footprint at one
// commit.
type Report struct {
	Meta Metadata
	// Analysis is the footprint. It is left out of the body when nil, and when
	// Meta marks the build identical to its parent's or failed.
	Analysis *Analysis
}

// AppendJSON appends the request body.
func (r *Report) AppendJSON(dst []byte) []byte {
	var w jsonx.Writer
	w.Reset(dst)
	w.BeginObject()
	w.Key("metadata")
	r.Meta.write(&w)
	if r.Analysis != nil && !r.Meta.Identical && !r.Meta.BuildFailed {
		w.Key("memory_analysis")
		r.Analysis.write(&w)
	}
	w.EndObject()
	return w.B
}

// SummaryQuery is the query of a GET of [PathSummary].
type SummaryQuery struct {
	Commit Hash
	// Files asks for per-file changes of reports stored without them.
	Files bool
}

// AppendQuery appends the URL query, without the leading '?':
// "commit=<sha>&files=true".
func (q SummaryQuery) AppendQuery(dst []byte) []byte {
	dst = q.Commit.AppendHex(append(dst, "commit="...))
	if q.Files {
		dst = append(dst, "&files=true"...)
	}
	return dst
}
