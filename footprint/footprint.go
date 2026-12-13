// Package footprint analyzes a binary's memory footprint: the regions of its
// linker script and what each holds, its sections and symbols, and the source
// lines its code came from. It reads an ELF binary or a WebAssembly module
// once, with tinyboot's readers, into an [Analysis] of plain tables; every view
// memci reports is computed from those tables without reading the binary
// again.
//
// The tables follow the style of those readers. They grow and are then
// reused; names are read from the binary straight into one byte arena and
// referred to by [Str]; errors are constants. A [Builder] analyzing binary
// after binary into the same [Analysis] allocates nothing once its tables
// have grown to fit.
package footprint

//go:generate stringer -linecomment -output=stringers.go -type=fpErr

// fpErr is an error this package returns. Its values are constants below 256,
// which the runtime boxes into an interface from a static table, so returning
// one never allocates.
type fpErr uint8

func (e fpErr) Error() string { return e.String() }

const (
	_ fpErr = iota

	ErrNoLoadedSections // binary has no loaded sections
	ErrNoProgress       // line table unit did not advance
	ErrUnknownKind      // unknown profile kind: want segment, section, symbol, package, file or line
	ErrWasmMemory       // a WebAssembly module has no memory footprint to profile: its linear memory is sized at run time
	ErrWasmSegment      // a WebAssembly module has no segments
)

// resize returns s with length n, reusing its memory when it already has room.
func resize[T any](s []T, n int) []T {
	if cap(s) < n {
		return make([]T, n)
	}
	return s[:n]
}
