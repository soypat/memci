package membrowse

import "github.com/soypat/memci/internal/jsonx"

// Report is the body of a POST to [PathUpload]: one target's footprint at one
// commit.
type Report struct {
	Meta Metadata
	// Analysis is the footprint, a memory_analysis object as [AppendAnalysis]
	// writes it. It is left out of the body when nil, and when Meta marks the
	// build identical to its parent's or failed.
	Analysis []byte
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
		w.Raw(r.Analysis)
	}
	w.EndObject()
	return w.B
}
