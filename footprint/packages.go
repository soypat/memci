package footprint

import "bytes"

// Packages of the symbols that name none of their own.
var (
	// cPackage collects symbols that carry no package qualifier.
	cPackage = []byte("[c]")
	// typePackage collects type descriptors: reflect metadata a compiler
	// names by spelling the type out, which belongs to no package at all.
	typePackage = []byte("[type]")
)

// typePunct are the characters that begin a spelled-out type in a symbol name
// and can appear in no package path or identifier.
const typePunct = ":{}[](),; "

// packageOf returns the package path a symbol's name qualifies it with: a
// subslice of sym, or one of the names above.
//
// A package path may itself contain dots ("github.com/soypat/x.Func"), so the
// boundary is the first dot after the final slash rather than the last dot.
func (p *Profile) packageOf(sym []byte) []byte {
	if pkg, ok := p.bucketOf(sym); ok {
		return pkg
	}
	s := sym
	// The gc linker names its own generated symbols with a colon and no
	// package: go:func.*, go:string.*, go:itab.*, type:*. Report them under
	// that prefix rather than letting what follows drive the split.
	if head, rest, ok := bytes.Cut(s, []byte(":")); ok && (string(head) == "go" || string(head) == "type") {
		if d := bytes.IndexByte(rest, '.'); d >= 0 {
			return s[:len(head)+1+d]
		}
		return head
	}
	// Method symbols carry a receiver: "(*internal/task.Queue).Pop".
	if len(s) > 0 && s[0] == '(' {
		if end := bytes.IndexByte(s, ')'); end > 1 {
			s = bytes.TrimPrefix(s[1:end], []byte("*"))
		}
	}
	// TinyGo marks compiler-generated symbols with '$'. Everything before the
	// first one is package-qualified, as in "machine$alloc.38" (package
	// "machine") or "runtime.run$1$gowrapper" (package "runtime").
	generated := false
	if i := bytes.IndexByte(s, '$'); i >= 0 {
		s, generated = s[:i], true
	}
	// Cut off any spelled-out type. TinyGo writes whole types into a symbol
	// name -- "reflect/types.type:named:internal/reflectlite.Kind",
	// "slices.symMergeCmpFunc[named:internal/fmtsort.KeyValue]" -- and those
	// spellings carry their own slashes and dots. Searching the whole name for
	// the package boundary would find the last slash inside the type instead.
	typed := false
	if i := bytes.IndexAny(s, typePunct); i >= 0 {
		s, typed = s[:i], true
	}

	slash := bytes.LastIndexByte(s, '/')
	dot := bytes.IndexByte(s[slash+1:], '.')
	if dot < 0 {
		// A name that spelled a type belongs to no package, whether or not it
		// is also compiler-generated: TinyGo's interface wrappers are both, as
		// in "interface:{Error:func:{}{basic:string}}.Error$invoke", and what
		// is left of one after the type is cut off ("interface") names nothing.
		if typed {
			return typePackage
		}
		// No qualifier at all. A generated symbol is still package-named.
		if generated && len(s) > 0 {
			return s
		}
		return cPackage
	}
	pkg, rest := s[:slash+1+dot], s[slash+1+dot+1:]
	// GCC gives file-local C symbols a numeric discriminator ("object.0",
	// "crlf_str.1"). That dot separates a suffix, not a package.
	if !generated && !typed && isAllDigits(rest) || len(pkg) == 0 {
		return cPackage
	}
	return pkg
}

// bucketOf reports the package of one of this package's own bracketed names
// -- [unattributed], and the placeholders a WebAssembly module's unnamed
// items get, "[func 12]" and "[data 7]" -- which no real symbol can collide
// with. A placeholder's bucket is its kind, so that thousands of unnamed
// items roll up into one entry, "[func]" or "[data]", rather than each
// passing for a package, or for a spelled-out type because of the bracket.
func (p *Profile) bucketOf(sym []byte) ([]byte, bool) {
	if len(sym) == 0 || sym[0] != '[' {
		return nil, false
	}
	if sp := bytes.IndexByte(sym, ' '); sp >= 0 {
		off := len(p.names)
		p.names = append(append(p.names, sym[:sp]...), ']')
		return p.names[off:], true
	}
	return sym, true
}

func isAllDigits(s []byte) bool {
	if len(s) == 0 {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// gcWasmPackageOf is [Profile.packageOf] for a module built by the gc
// toolchain, whose linker rewrites every character of a function name outside
// [A-Za-z0-9_.] to '_' (cmd/link/internal/wasm/asm.go).
// "github.com/google/gopacket/layers.init" arrives as
// "github.com_google_gopacket_layers.init" and "time.(Duration).Truncate" as
// "time.__Duration_.Truncate", so there is no slash left to find the package
// by.
//
// The package still ends at a recoverable dot. A path keeps dots only in
// elements before its last -- gc escapes the last element's as %2e, arriving
// as "_2e" -- and in practice only in the first, a module's domain. So when a
// name's first '_' comes before its first dot, that dot ends the package:
// "crypto_internal_fips140_nistec_fiat.p521Mul", "net_http.Get". When the dot
// comes first it is ambiguous: "github.com_google_gopacket_layers.init" opens
// with a domain, "time.__Duration_.Truncate" with a whole package. Paths
// without a domain are the standard library's and main, whose roots are a
// short fixed list; anything else is taken to start with a domain and to end
// at the first dot after its first separator.
//
// Paths are reported as mangled rather than restored: '_' is ambiguous between
// a separator and an underscore the path really had.
func (p *Profile) gcWasmPackageOf(sym []byte) []byte {
	if pkg, ok := p.bucketOf(sym); ok {
		return pkg
	}
	dot := bytes.IndexByte(sym, '.')
	if dot <= 0 {
		return cPackage
	}
	under := bytes.IndexByte(sym, '_')
	if under < 0 || under > dot && stdRoots[string(sym[:dot])] {
		return sym[:dot]
	}
	if under < dot {
		return sym[:dot] // Separators precede the first dot: no domain.
	}
	end := bytes.IndexByte(sym[under:], '.')
	if end < 0 {
		return cPackage
	}
	return sym[:under+end]
}

// stdRoots are the first path elements of the standard library, plus main and
// the prefixes of the gc toolchain's own symbols ("type:", "go:"), which arrive
// as "type_" and "go_" and so never reach the lookup with a dot first.
var stdRoots = map[string]bool{
	"archive": true, "arena": true, "bufio": true, "builtin": true, "bytes": true,
	"cmp": true, "compress": true, "container": true, "context": true, "crypto": true,
	"database": true, "debug": true, "embed": true, "encoding": true, "errors": true,
	"expvar": true, "flag": true, "fmt": true, "go": true, "hash": true, "html": true,
	"image": true, "index": true, "internal": true, "io": true, "iter": true, "log": true,
	"main": true, "maps": true, "math": true, "mime": true, "net": true, "os": true,
	"path": true, "plugin": true, "reflect": true, "regexp": true, "runtime": true,
	"simd": true, "slices": true, "sort": true, "strconv": true, "strings": true,
	"structs": true, "sync": true, "syscall": true, "testing": true, "text": true,
	"time": true, "unicode": true, "unique": true, "unsafe": true, "vendor": true,
	"weak": true,
}
