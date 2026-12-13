// Package jsonx is the one place memci reads and writes JSON.
//
// Every JSON document memci decodes goes through [Decode]. Today that is
// encoding/json; replacing it with a decoder that does not allocate per value
// changes every caller at once.
//
// Documents memci sends are written with a [Writer], which appends to a
// caller-owned buffer and holds no state on the heap: a reused buffer makes
// encoding allocation-free. A document memci writes for itself to read back,
// once per run, is encoded with [Encode].
package jsonx

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strconv"
	"time"
	"unicode/utf8"
)

// Flags modify how [Decode] reads a document.
type Flags uint8

const (
	// DisallowUnknownFields fails a document carrying an object key the
	// destination struct has no field for. Configuration is decoded this way,
	// so that a typo is reported rather than ignored.
	DisallowUnknownFields Flags = 1 << iota
)

var errTrailing = errors.New("jsonx: data after the top-level value")

// Decode decodes the single JSON value in data into v, as [json.Unmarshal]
// does. Data past the value other than whitespace is an error.
func Decode(data []byte, v any, flags Flags) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if flags&DisallowUnknownFields != 0 {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errTrailing
	}
	return nil
}

// Encode encodes v as [json.Marshal] does, but leaves <, > and & as they are,
// in strings and in a [json.RawMessage] alike: [Decode] reads it back.
func Encode(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// maxDepth is the deepest nesting a [Writer] tracks commas for.
const maxDepth = 64

// Writer appends a JSON document to B one token at a time, placing the commas
// and colons. It does not validate the document's structure beyond that: keys
// belong in objects and each container must be ended, which is the caller's to
// get right.
type Writer struct {
	B        []byte
	depth    uint8
	afterKey bool
	// nonEmpty has bit d set when the container at depth d already holds a
	// member, so the next one needs a comma.
	nonEmpty uint64
}

// Reset starts a new document appended to dst.
func (w *Writer) Reset(dst []byte) {
	*w = Writer{B: dst}
}

// sep writes the comma a value or key needs at the current position.
func (w *Writer) sep() {
	if w.afterKey {
		w.afterKey = false
		return
	}
	bit := uint64(1) << (w.depth % maxDepth)
	if w.nonEmpty&bit != 0 {
		w.B = append(w.B, ',')
	}
	w.nonEmpty |= bit
}

func (w *Writer) open(c byte) {
	w.sep()
	w.B = append(w.B, c)
	w.depth++
	w.nonEmpty &^= 1 << (w.depth % maxDepth)
}

func (w *Writer) close(c byte) {
	w.B = append(w.B, c)
	w.depth--
}

func (w *Writer) BeginObject() { w.open('{') }
func (w *Writer) EndObject()   { w.close('}') }
func (w *Writer) BeginArray()  { w.open('[') }
func (w *Writer) EndArray()    { w.close(']') }

// Key writes an object member's key. The next value written is its value.
func (w *Writer) Key(k string) {
	w.sep()
	w.B = AppendString(w.B, k)
	w.B = append(w.B, ':')
	w.afterKey = true
}

// KeyBytes is [Writer.Key] for a key held in bytes.
func (w *Writer) KeyBytes(k []byte) {
	w.sep()
	w.B = AppendString(w.B, k)
	w.B = append(w.B, ':')
	w.afterKey = true
}

func (w *Writer) String(s string)  { w.sep(); w.B = AppendString(w.B, s) }
func (w *Writer) Bytes(s []byte)   { w.sep(); w.B = AppendString(w.B, s) }
func (w *Writer) Uint(v uint64)    { w.sep(); w.B = strconv.AppendUint(w.B, v, 10) }
func (w *Writer) Int(v int64)      { w.sep(); w.B = strconv.AppendInt(w.B, v, 10) }
func (w *Writer) Float(v float64)  { w.sep(); w.B = AppendFloat(w.B, v) }
func (w *Writer) Bool(v bool)      { w.sep(); w.B = strconv.AppendBool(w.B, v) }
func (w *Writer) Null()            { w.sep(); w.B = append(w.B, "null"...) }
func (w *Writer) Time(t time.Time) { w.sep(); w.B = AppendTime(w.B, t) }
func (w *Writer) Raw(value []byte) { w.sep(); w.B = append(w.B, value...) }
func (w *Writer) StringOrNull(s string) {
	if s == "" {
		w.Null()
		return
	}
	w.String(s)
}

// AppendString appends s as a quoted JSON string. Control characters are
// escaped, and bytes that are not valid UTF-8 become U+FFFD, as encoding/json
// does, so the result is always a valid document.
func AppendString[S string | []byte](dst []byte, s S) []byte {
	const hex = "0123456789abcdef"
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if c >= 0x20 && c != '"' && c != '\\' {
				i++
				continue
			}
			dst = append(dst, s[start:i]...)
			switch c {
			case '"', '\\':
				dst = append(dst, '\\', c)
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', hex[c>>4], hex[c&0xf])
			}
			i++
			start = i
			continue
		}
		size := runeLen(s, i)
		if size == 0 {
			dst = append(dst, s[start:i]...)
			dst = append(dst, "\\ufffd"...)
			i++
			start = i
			continue
		}
		i += size
	}
	dst = append(dst, s[start:]...)
	return append(dst, '"')
}

// runeLen returns the length of the valid UTF-8 sequence starting at s[i], a
// non-ASCII byte, or 0 if the bytes there are not one.
func runeLen[S string | []byte](s S, i int) int {
	c := s[i]
	n, lo, hi := 0, byte(0x80), byte(0xBF)
	switch {
	case c >= 0xC2 && c <= 0xDF:
		n = 2
	case c == 0xE0:
		n, lo = 3, 0xA0
	case c >= 0xE1 && c <= 0xEC, c == 0xEE, c == 0xEF:
		n = 3
	case c == 0xED:
		n, hi = 3, 0x9F // Excludes the UTF-16 surrogates.
	case c == 0xF0:
		n, lo = 4, 0x90
	case c >= 0xF1 && c <= 0xF3:
		n = 4
	case c == 0xF4:
		n, hi = 4, 0x8F // Up to U+10FFFF.
	default:
		return 0
	}
	if i+n > len(s) || s[i+1] < lo || s[i+1] > hi {
		return 0
	}
	for j := 2; j < n; j++ {
		if s[i+j] < 0x80 || s[i+j] > 0xBF {
			return 0
		}
	}
	return n
}

// AppendFloat appends a finite v the way encoding/json writes a float64. NaN
// and infinities have no JSON form; they are written as null.
func AppendFloat(dst []byte, v float64) []byte {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return append(dst, "null"...)
	}
	abs := math.Abs(v)
	format := byte('f')
	if abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		format = 'e'
	}
	dst = strconv.AppendFloat(dst, v, format, -1, 64)
	if n := len(dst); format == 'e' && n >= 4 && dst[n-4] == 'e' && dst[n-3] == '-' && dst[n-2] == '0' {
		dst[n-2] = dst[n-1] // e-09 to e-9, as encoding/json writes it.
		dst = dst[:n-1]
	}
	return dst
}

// AppendTime appends t as a quoted RFC 3339 timestamp.
func AppendTime(dst []byte, t time.Time) []byte {
	dst = append(dst, '"')
	dst = t.AppendFormat(dst, time.RFC3339)
	return append(dst, '"')
}
