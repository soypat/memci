package membrowse

import (
	"math"

	"github.com/soypat/memci/internal/jsonx"
)

// Metric is one named measurement of a commit, such as a benchmark's
// allocations per operation.
type Metric struct {
	Value   float64
	name    [MaxMetricName]byte
	unit    [MaxMetricUnit]byte
	nameLen uint8
	unitLen uint8
}

// Name returns the metric's name. The result aliases m.
func (m *Metric) Name() []byte { return m.name[:m.nameLen] }

// Unit returns the metric's unit, empty when the metric keeps whatever unit the
// portal already records for it. The result aliases m.
func (m *Metric) Unit() []byte { return m.unit[:m.unitLen] }

// MetricsRequest is the body of a POST to [PathMetrics]: up to [MaxMetrics]
// metrics of one commit of one target. The portal's limits are its own: a
// request that holds a metric holds a valid one. It is a fixed array, about
// 29 KiB, so filling and encoding one allocates nothing.
type MetricsRequest struct {
	Target  string
	Commit  Hash
	ForkPR  ForkPR // Set when the request has no API key.
	metrics [MaxMetrics]Metric
	n       uint8
}

// Reset empties r and points it at another target and commit.
func (r *MetricsRequest) Reset(target string, commit Hash) {
	r.Target, r.Commit, r.n = target, commit, 0
}

// Add appends a metric. An empty unit keeps the unit the portal has for the
// metric. Names and units are limited in bytes, which is at least as strict as
// the portal's limit in characters.
func (r *MetricsRequest) Add(name, unit string, v float64) error {
	switch {
	case r.Full():
		return ErrMetricsFull
	case name == "" || len(name) > MaxMetricName:
		return ErrMetricName
	case len(unit) > MaxMetricUnit:
		return ErrMetricUnit
	case math.IsNaN(v) || math.IsInf(v, 0):
		return ErrNotFinite
	}
	for i := range r.n {
		if string(r.metrics[i].Name()) == name {
			return ErrDuplicateMetric
		}
	}
	m := &r.metrics[r.n]
	m.Value = v
	m.nameLen = uint8(copy(m.name[:], name))
	m.unitLen = uint8(copy(m.unit[:], unit))
	r.n++
	return nil
}

// Len returns the number of metrics in r.
func (r *MetricsRequest) Len() int { return int(r.n) }

// Full reports whether r holds as many metrics as one request may.
func (r *MetricsRequest) Full() bool { return int(r.n) >= len(r.metrics) }

// Metric returns the i-th metric added.
func (r *MetricsRequest) Metric(i int) *Metric { return &r.metrics[:r.n][i] }

// AppendJSON appends the request body.
func (r *MetricsRequest) AppendJSON(dst []byte) []byte {
	var w jsonx.Writer
	var buf [40]byte
	w.Reset(dst)
	w.BeginObject()
	w.Key("metadata")
	w.BeginObject()
	w.Key("target_name")
	w.String(r.Target)
	w.Key("git")
	w.BeginObject()
	w.Key("commit_hash")
	w.Bytes(r.Commit.AppendHex(buf[:0]))
	w.EndObject()
	r.ForkPR.write(&w, r.Commit)
	w.EndObject()
	w.Key("metrics")
	w.BeginObject()
	for i := range r.n {
		m := &r.metrics[i]
		w.KeyBytes(m.Name())
		if m.unitLen == 0 {
			w.Float(m.Value)
			continue
		}
		w.BeginObject()
		w.Key("value")
		w.Float(m.Value)
		w.Key("unit")
		w.Bytes(m.Unit())
		w.EndObject()
	}
	w.EndObject()
	w.EndObject()
	return w.B
}
