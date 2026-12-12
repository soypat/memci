package jsonx

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

func TestAppendStringMatchesEncodingJSON(t *testing.T) {
	for _, s := range []string{
		"", "plain", `quo"te`, `back\slash`, "nl\ncr\rtab\t", "\x00\x01\x1f", "ünïcødé ✓",
		"bad\xffutf8", "\xc3", "<html>&", "src/main.go", "\xed\xa0\x80", "\xf4\x90\x80\x80",
		"\xf0\x9f\x98\x80", "\xe2\x82", "\xc0\xaf", "\xe2\x82\xacuro",
	} {
		got := AppendString(nil, s)
		var back string
		if err := json.Unmarshal(got, &back); err != nil {
			t.Fatalf("%q encoded to invalid JSON %s: %v", s, got, err)
		}
		want, _ := json.Marshal(s)
		var wantBack string
		json.Unmarshal(want, &wantBack)
		if back != wantBack {
			t.Errorf("%q round-trips to %q, encoding/json to %q", s, back, wantBack)
		}
		if b := AppendString(nil, []byte(s)); string(b) != string(got) {
			t.Errorf("%q: string and bytes encodings differ: %s vs %s", s, got, b)
		}
	}
}

func TestAppendFloat(t *testing.T) {
	for _, v := range []float64{0, 1, -1, 389.5, 33.4, 1e-7, 1e21, 123456789, math.MaxFloat64} {
		got := string(AppendFloat(nil, v))
		want, _ := json.Marshal(v)
		if got != string(want) {
			t.Errorf("AppendFloat(%v) = %s, want %s", v, got, want)
		}
	}
	if got := string(AppendFloat(nil, math.NaN())); got != "null" {
		t.Errorf("NaN = %s", got)
	}
}

func TestWriter(t *testing.T) {
	var w Writer
	w.Reset(nil)
	w.BeginObject()
	w.Key("a")
	w.Uint(1)
	w.Key("b")
	w.BeginArray()
	w.Int(-1)
	w.BeginObject()
	w.EndObject()
	w.BeginArray()
	w.EndArray()
	w.Bool(true)
	w.Null()
	w.EndArray()
	w.KeyBytes([]byte("c"))
	w.BeginObject()
	w.Key("d")
	w.String("x")
	w.Key("e")
	w.Float(0.5)
	w.Key("t")
	w.Time(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	w.EndObject()
	w.EndObject()
	const want = `{"a":1,"b":[-1,{},[],true,null],"c":{"d":"x","e":0.5,"t":"2026-12-01T12:00:00Z"}}`
	if string(w.B) != want {
		t.Fatalf("got  %s\nwant %s", w.B, want)
	}
	buf := w.B[:0]
	if n := testing.AllocsPerRun(100, func() {
		w.Reset(buf)
		w.BeginObject()
		w.Key("k")
		w.String("value with \"quotes\" and \xe2\x82\xac \xff")
		w.Key("n")
		w.Float(1.5)
		w.EndObject()
	}); n != 0 {
		t.Errorf("%v allocations writing into a reused buffer", n)
	}
}

func TestDecode(t *testing.T) {
	type T struct{ A int }
	var v T
	if err := Decode([]byte(` {"A": 1} `), &v, 0); err != nil || v.A != 1 {
		t.Fatalf("got %+v, %v", v, err)
	}
	if err := Decode([]byte(`{"A": 1, "B": 2}`), &v, DisallowUnknownFields); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Errorf("unknown field accepted: %v", err)
	}
	if err := Decode([]byte(`{"A": 1, "B": 2}`), &v, 0); err != nil {
		t.Errorf("unknown field rejected without the flag: %v", err)
	}
	if err := Decode([]byte(`{"A": 1} {}`), &v, 0); err == nil {
		t.Error("trailing value accepted")
	}
}
