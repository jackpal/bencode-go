package bencode

import (
	"bytes"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
)

func TestUnmarshalIntegerOverflow(t *testing.T) {
	type narrow struct {
		U8  uint8
		I8  int8
		U16 uint16
		I32 int32
	}
	for _, in := range []string{
		"d2:U8i300ee",
		"d2:U8i-1ee",
		"d2:I8i200ee",
		"d2:I8i-129ee",
		"d3:U16i65536ee",
		"d3:I32i2147483648ee",
	} {
		var n narrow
		if err := Unmarshal(strings.NewReader(in), &n); err == nil {
			t.Errorf("Unmarshal(%q): expected overflow error, got nil (result %+v)", in, n)
		}
		var n2 narrow
		if err := NewDecoder(strings.NewReader(in)).Unmarshal(&n2); err == nil {
			t.Errorf("Decoder.Unmarshal(%q): expected overflow error, got nil", in)
		}
	}

	// Values that fit are still accepted, including boundaries.
	var n narrow
	if err := Unmarshal(strings.NewReader("d2:U8i255e2:I8i-128e3:U16i65535e3:I32i-2147483648ee"), &n); err != nil {
		t.Fatal(err)
	}
	if n.U8 != 255 || n.I8 != -128 || n.U16 != 65535 || n.I32 != -2147483648 {
		t.Fatalf("unexpected boundary values: %+v", n)
	}

	// Slice element overflow.
	var s []uint8
	if err := Unmarshal(strings.NewReader("li1ei256ee"), &s); err == nil {
		t.Fatalf("slice: expected overflow error, got nil (%v)", s)
	}

	// Map value overflow returns error and does not flush a zero entry.
	m := make(map[string]uint8)
	if err := Unmarshal(strings.NewReader("d1:ai300ee"), &m); err == nil {
		t.Fatalf("map: expected overflow error, got nil (%v)", m)
	}
	if len(m) != 0 {
		t.Fatalf("map: expected no entry flushed on overflow error, got %v", m)
	}

	// Above MaxInt64 fits uint64, overflows int64, and preserves uint64 in any.
	var u uint64
	if err := Unmarshal(strings.NewReader("i18446744073709551615e"), &u); err != nil || u != 18446744073709551615 {
		t.Fatalf("uint64 max: got %d, %v", u, err)
	}
	var i struct{ V int64 }
	if err := Unmarshal(strings.NewReader("d1:Vi18446744073709551615ee"), &i); err == nil {
		t.Fatalf("int64: expected overflow error, got nil (%+v)", i)
	}
	var ma map[string]any
	if err := Unmarshal(strings.NewReader("d1:ai18446744073709551615ee"), &ma); err != nil {
		t.Fatal(err)
	}
	if got, ok := ma["a"].(uint64); !ok || got != 18446744073709551615 {
		t.Fatalf("map[string]any uint64: got %T(%v), want uint64(MaxUint64)", ma["a"], ma["a"])
	}

	// Non-strict float fallback overflow into signed and unsigned ints.
	for _, in := range []string{"i1E30e", "i-7.574E+20e", "i7.574E+20e"} {
		var i64 int64
		if err := Unmarshal(strings.NewReader(in), &i64); err == nil {
			t.Errorf("float fallback int64(%q): expected overflow error, got %d", in, i64)
		}
		var u64 uint64
		if err := Unmarshal(strings.NewReader(in), &u64); err == nil {
			t.Errorf("float fallback uint64(%q): expected overflow error, got %d", in, u64)
		}
	}
}

func TestUnmarshalFloat32Overflow(t *testing.T) {
	var f float32
	if err := Unmarshal(strings.NewReader("i1E40e"), &f); err == nil {
		t.Fatalf("expected float32 overflow error, got %v", f)
	}
	if err := Unmarshal(strings.NewReader("i-1E40e"), &f); err == nil {
		t.Fatalf("expected negative float32 overflow error, got %v", f)
	}
	if err := Unmarshal(strings.NewReader("i1.5e"), &f); err != nil || f != 1.5 {
		t.Fatalf("expected 1.5, got %v, err=%v", f, err)
	}
}

func TestUnmarshalRejectsInvalidFloatLiterals(t *testing.T) {
	for _, in := range []string{"i1_0e", "iNaNe", "iInfe", "i-Infe", "iInfinitye"} {
		var f float64
		if err := Unmarshal(strings.NewReader(in), &f); err == nil {
			t.Fatalf("expected error unmarshaling %q into float64, got %v", in, f)
		}
		var a map[string]any
		if err := Unmarshal(strings.NewReader("d1:a"+in+"e"), &a); err == nil {
			t.Fatalf("expected error unmarshaling %q into any, got %v", in, a)
		}
		var raw RawMessage
		if err := Unmarshal(strings.NewReader(in), &raw); err == nil {
			t.Fatalf("expected error unmarshaling %q into RawMessage, got %q", in, raw)
		}
	}
}

func TestTruncatedContainersReturnUnexpectedEOF(t *testing.T) {
	for _, in := range []string{"d", "l", "i", "i1", "d1:a", "d1:ai1e", "li1e", "5:"} {
		if _, err := Decode(strings.NewReader(in)); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("Decode(%q): got %v, want io.ErrUnexpectedEOF", in, err)
		}
		var m any
		if err := Unmarshal(strings.NewReader(in), &m); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("Unmarshal(%q): got %v, want io.ErrUnexpectedEOF", in, err)
		}
		var raw RawMessage
		if err := Unmarshal(strings.NewReader(in), &raw); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("Unmarshal RawMessage(%q): got %v, want io.ErrUnexpectedEOF", in, err)
		}
	}
	// Empty stream still returns plain io.EOF.
	if _, err := Decode(strings.NewReader("")); !errors.Is(err, io.EOF) {
		t.Fatalf("Decode empty: got %v, want io.EOF", err)
	}
}

func TestUnmarshalNilAndNonPointerTargets(t *testing.T) {
	type sample struct{ A int }
	var typedNil *sample
	var plainInt int

	for _, target := range []any{nil, typedNil, plainInt} {
		if err := Unmarshal(strings.NewReader("d1:Ai1ee"), target); err == nil {
			t.Errorf("Unmarshal(%T): expected error, got nil", target)
		}
		if err := UnmarshalWithOptions(strings.NewReader("d1:Ai1ee"), target, DefaultOptions()); err == nil {
			t.Errorf("UnmarshalWithOptions(%T): expected error, got nil", target)
		}
		if err := NewDecoder(strings.NewReader("d1:Ai1ee")).Unmarshal(target); err == nil {
			t.Errorf("Decoder.Unmarshal(%T): expected error, got nil", target)
		}
	}
}

func TestUnmarshalPointerFieldsAndValues(t *testing.T) {
	type ptrStruct struct {
		Num   *int
		Small *uint8
		Name  *string
		List  *[]int
		Bytes *[]byte
		Keep  *int
	}

	input := "d5:bytes3:abc4:keep3:str4:listli1ei2ee4:name5:alice3:numi42e5:smalli7ee"
	var p ptrStruct
	if err := Unmarshal(strings.NewReader(input), &p); err != nil {
		t.Fatal(err)
	}
	if p.Num == nil || *p.Num != 42 {
		t.Fatalf("Num = %v, want 42", p.Num)
	}
	if p.Small == nil || *p.Small != 7 {
		t.Fatalf("Small = %v, want 7", p.Small)
	}
	if p.Name == nil || *p.Name != "alice" {
		t.Fatalf("Name = %v, want alice", p.Name)
	}
	if p.List == nil || !reflect.DeepEqual(*p.List, []int{1, 2}) {
		t.Fatalf("List = %v, want [1 2]", p.List)
	}
	if p.Bytes == nil || string(*p.Bytes) != "abc" {
		t.Fatalf("Bytes = %v, want abc", p.Bytes)
	}
	if p.Keep != nil {
		t.Fatalf("Keep should stay nil on string->*int mismatch, got %v", *p.Keep)
	}

	var m map[string]*int
	if err := Unmarshal(strings.NewReader("d1:ai99ee"), &m); err != nil {
		t.Fatal(err)
	}
	if m["a"] == nil || *m["a"] != 99 {
		t.Fatalf("map[string]*int = %v, want 99", m["a"])
	}

	var top *int
	if err := Unmarshal(strings.NewReader("i55e"), &top); err != nil {
		t.Fatal(err)
	}
	if top == nil || *top != 55 {
		t.Fatalf("top *int = %v, want 55", top)
	}
}

func TestByteSliceAndNamedByteSliceRoundTrip(t *testing.T) {
	type Hash []byte
	type payload struct {
		Raw  []byte `bencode:"raw"`
		Hash Hash   `bencode:"hash"`
	}

	in := payload{
		Raw:  []byte{0x00, 0x01, 0xff},
		Hash: Hash{0xaa, 0xbb, 0xcc},
	}
	var buf bytes.Buffer
	if err := Marshal(&buf, in); err != nil {
		t.Fatal(err)
	}
	want := "d4:hash3:\xaa\xbb\xcc3:raw3:\x00\x01\xffe"
	if buf.String() != want {
		t.Fatalf("Marshal = %q, want %q", buf.String(), want)
	}

	var out payload
	if err := Unmarshal(&buf, &out); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Raw, in.Raw) || !bytes.Equal(out.Hash, in.Hash) {
		t.Fatalf("round-trip mismatch: got %+v, want %+v", out, in)
	}

	var topHash Hash
	if err := Unmarshal(strings.NewReader("3:xyz"), &topHash); err != nil {
		t.Fatal(err)
	}
	if string(topHash) != "xyz" {
		t.Fatalf("topHash = %q, want xyz", string(topHash))
	}
}

func TestUnmarshalIgnoresDashTag(t *testing.T) {
	type s struct {
		Skip string `bencode:"-"`
		Keep string `bencode:"keep"`
	}
	var out s
	if err := Unmarshal(strings.NewReader("d1:-6:secret4:keep2:oke"), &out); err != nil {
		t.Fatal(err)
	}
	if out.Skip != "" || out.Keep != "ok" {
		t.Fatalf("unexpected result: %+v", out)
	}
}

func TestRawMessageValidation(t *testing.T) {
	var raw RawMessage
	// Non-string dict key rejected in non-strict mode.
	if err := Unmarshal(strings.NewReader("di1e1:ae"), &raw); err == nil {
		t.Fatal("expected error for integer dict key in RawMessage")
	}
	// List containing a string as dict key must be rejected in strict mode too.
	opts := DefaultOptions()
	opts.Strict = true
	if err := UnmarshalWithOptions(strings.NewReader("dl1:aei1ee"), &raw, opts); err == nil {
		t.Fatal("expected error for list dict key in strict RawMessage")
	}
	// Canonical uint64 up to MaxUint64 accepted in strict mode for RawMessage.
	if err := UnmarshalWithOptions(strings.NewReader("i9223372036854775808e"), &raw, opts); err != nil {
		t.Fatalf("unexpected error for canonical uint64 in strict RawMessage: %v", err)
	}
	if string(raw) != "i9223372036854775808e" {
		t.Fatalf("got %q, want %q", string(raw), "i9223372036854775808e")
	}
	if err := UnmarshalWithOptions(strings.NewReader("i18446744073709551615e"), &raw, opts); err != nil {
		t.Fatalf("unexpected error for MaxUint64 in strict RawMessage: %v", err)
	}
	// >MaxUint64 and <MinInt64 rejected in strict mode for RawMessage.
	for _, overflow := range []string{"i18446744073709551616e", "i-9223372036854775809e"} {
		if err := UnmarshalWithOptions(strings.NewReader(overflow), &raw, opts); err == nil {
			t.Fatalf("expected error for %q in strict RawMessage", overflow)
		}
	}
}

func TestDecodeConsistency(t *testing.T) {
	// Valid uint64 > MaxInt64 succeeds in non-strict Decode.
	val, err := Decode(strings.NewReader("i18446744073709551615e"))
	if err != nil {
		t.Fatalf("Decode(MaxUint64) failed: %v", err)
	}
	if u, ok := val.(uint64); !ok || u != 18446744073709551615 {
		t.Fatalf("Decode(MaxUint64) = %T(%v), want uint64(MaxUint64)", val, val)
	}

	// Non-strict rejects signed string length '+3:abc'.
	if _, err := Decode(strings.NewReader("+3:abc")); err == nil {
		t.Fatal("expected error for +3:abc in non-strict Decode")
	}
}

func TestMarshalRawMessageValidation(t *testing.T) {
	type withRaw struct {
		Info RawMessage `bencode:"info"`
		Z    int        `bencode:"z"`
	}
	type withOmit struct {
		Info RawMessage `bencode:"info,omitempty"`
		Z    int        `bencode:"z"`
	}

	var buf bytes.Buffer
	if err := Marshal(&buf, withRaw{Z: 3}); err == nil {
		t.Fatalf("expected error marshaling nil RawMessage, got %q", buf.String())
	}
	buf.Reset()
	if err := Marshal(&buf, withRaw{Info: RawMessage{}, Z: 3}); err == nil {
		t.Fatalf("expected error marshaling empty RawMessage, got %q", buf.String())
	}
	buf.Reset()
	if err := Marshal(&buf, withRaw{Info: RawMessage("garbage"), Z: 3}); err == nil {
		t.Fatalf("expected error marshaling invalid RawMessage, got %q", buf.String())
	}
	buf.Reset()
	if err := Marshal(&buf, withRaw{Info: RawMessage("i1eextra"), Z: 3}); err == nil {
		t.Fatalf("expected error marshaling RawMessage with trailing data, got %q", buf.String())
	}
	buf.Reset()
	if err := Marshal(&buf, withRaw{Info: RawMessage("4:spam"), Z: 3}); err != nil {
		t.Fatalf("unexpected error marshaling valid RawMessage: %v", err)
	}
	if got := buf.String(); got != "d4:info4:spam1:zi3ee" {
		t.Fatalf("got %q, want %q", got, "d4:info4:spam1:zi3ee")
	}
	buf.Reset()
	if err := Marshal(&buf, withOmit{Z: 3}); err != nil {
		t.Fatalf("unexpected error marshaling omitempty RawMessage: %v", err)
	}
	if got := buf.String(); got != "d1:zi3ee" {
		t.Fatalf("got %q, want %q", got, "d1:zi3ee")
	}
}
