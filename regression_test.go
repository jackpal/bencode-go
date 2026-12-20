package bencode

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestStreamingDoesNotBlockOnShortValues(t *testing.T) {
	for _, msg := range []string{"i42e", "4:spam", "d1:ai1ee", "le"} {
		t.Run(msg, func(t *testing.T) {
			pr, pw := io.Pipe()
			defer pr.Close()
			defer pw.Close()

			go func() {
				_, _ = pw.Write([]byte(msg))
				// Intentionally leave writer open to simulate request/response stream.
			}()

			done := make(chan error, 1)
			go func() {
				_, err := NewDecoder(pr).Decode()
				done <- err
			}()

			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("Decode(%q) failed: %v", msg, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("Decode(%q) blocked waiting for more bytes", msg)
			}
		})
	}

	// Small caller-supplied bufio.Reader must not fail with bufio.ErrBufferFull.
	br := bufio.NewReaderSize(strings.NewReader("i1234567890123456e"), 16)
	val, err := Decode(br)
	if err != nil {
		t.Fatalf("Decode with 16-byte bufio.Reader failed: %v", err)
	}
	if val != int64(1234567890123456) {
		t.Fatalf("got %v, want 1234567890123456", val)
	}

	// Exact maxNumLen (64) payload bytes succeed; 65 bytes fail.
	s64 := "i" + strings.Repeat("0", maxNumLen-1) + "1e"
	if v, err := Decode(strings.NewReader(s64)); err != nil || v != int64(1) {
		t.Fatalf("64-byte number: got %v, %v", v, err)
	}
	s65 := "i" + strings.Repeat("0", maxNumLen) + "1e"
	if _, err := Decode(strings.NewReader(s65)); err == nil {
		t.Fatal("65-byte number: expected error, got nil")
	}
}

type oneShotErrReader struct {
	chunks []struct {
		data string
		err  error
	}
	idx int
}

func (r *oneShotErrReader) Read(p []byte) (int, error) {
	if r.idx >= len(r.chunks) {
		return 0, io.EOF
	}
	c := r.chunks[r.idx]
	r.idx++
	n := copy(p, c.data)
	return n, c.err
}

func TestShortReadErrorPreserved(t *testing.T) {
	customErr := errors.New("disk I/O failure")

	makeShortReader := func(prefix, rest string) *oneShotErrReader {
		return &oneShotErrReader{
			chunks: []struct {
				data string
				err  error
			}{
				{data: prefix, err: customErr},
				{data: rest, err: nil},
			},
		}
	}

	// Short string (<= initialStringChunkSize)
	if _, err := Decode(makeShortReader("10:abc", "defghij")); !errors.Is(err, customErr) {
		t.Fatalf("Decode short string: got %v, want %v", err, customErr)
	}
	var s string
	if err := Unmarshal(makeShortReader("10:abc", "defghij"), &s); !errors.Is(err, customErr) {
		t.Fatalf("Unmarshal short string: got %v, want %v", err, customErr)
	}

	// Large string (> initialStringChunkSize)
	if _, err := Decode(makeShortReader("5000:abc", strings.Repeat("x", 4997))); !errors.Is(err, customErr) {
		t.Fatalf("Decode large string: got %v, want %v", err, customErr)
	}

	// Error returned by bufio.Reader.ReadByte alongside a complete first integer
	// remains buffered in bufio.Reader and surfaces on the next Decode.
	dec := NewDecoder(makeShortReader("i1e", "i2e"))
	v1, err := dec.Decode()
	if err != nil || v1 != int64(1) {
		t.Fatalf("first Decode: got %v, %v", v1, err)
	}
	if _, err := dec.Decode(); !errors.Is(err, customErr) {
		t.Fatalf("second Decode: got %v, want %v", err, customErr)
	}
}

func TestUnmarshalNonEmptyInterfaceNoPanic(t *testing.T) {
	for _, in := range []string{"i1e", "i18446744073709551615e", "i1.5e", "3:abc", "li1ee", "d1:ai1ee"} {
		var r io.Reader
		if err := Unmarshal(strings.NewReader(in), &r); err != nil || r != nil {
			t.Fatalf("Unmarshal(%q, *io.Reader): r=%v err=%v", in, r, err)
		}
		var str fmt.Stringer
		if err := Unmarshal(strings.NewReader(in), &str); err != nil || str != nil {
			t.Fatalf("Unmarshal(%q, *fmt.Stringer): str=%v err=%v", in, str, err)
		}
		var pstr *fmt.Stringer
		if err := Unmarshal(strings.NewReader(in), &pstr); err != nil || pstr != nil {
			t.Fatalf("Unmarshal(%q, **fmt.Stringer): pstr=%v err=%v", in, pstr, err)
		}
		var m map[string]error
		if err := Unmarshal(strings.NewReader("d1:a"+in+"e"), &m); err != nil || len(m) != 0 {
			t.Fatalf("Unmarshal(map[string]error, %q): m=%v err=%v", in, m, err)
		}
	}
}

func TestNamedByteSliceRoundTrip(t *testing.T) {
	type Octet uint8
	in := []Octet{'a', 'b', 'c'}
	var buf bytes.Buffer
	if err := Marshal(&buf, in); err != nil {
		t.Fatalf("Marshal([]Octet) failed: %v", err)
	}
	if buf.String() != "3:abc" {
		t.Fatalf("Marshal([]Octet) = %q, want 3:abc", buf.String())
	}

	var out []Octet
	if err := Unmarshal(&buf, &out); err != nil {
		t.Fatalf("Unmarshal([]Octet) failed: %v", err)
	}
	if !reflect.DeepEqual(out, in) {
		t.Fatalf("got %v, want %v", out, in)
	}
}

func TestTruncatedStringNoLargePreallocAndUnlimitedNoPanic(t *testing.T) {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, err := Decode(strings.NewReader("67108864:"))
	runtime.ReadMemStats(&after)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected ErrUnexpectedEOF, got %v", err)
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 1<<20 {
		t.Fatalf("truncated 64 MiB header allocated too much memory: %d bytes", alloc)
	}

	// Unlimited MaxStringLength with math.MaxInt header must return ErrUnexpectedEOF, not panic.
	unlim := Options{MaxStringLength: -1, MaxDepth: -1, MaxElements: -1}
	maxHdr := fmt.Sprintf("%d:", int64(math.MaxInt))
	if _, err := DecodeWithOptions(strings.NewReader(maxHdr), unlim); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("Decode MaxInt: got %v, want ErrUnexpectedEOF", err)
	}
	var s string
	if err := UnmarshalWithOptions(strings.NewReader(maxHdr), &s, unlim); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("Unmarshal string MaxInt: got %v, want ErrUnexpectedEOF", err)
	}
	var raw RawMessage
	if err := UnmarshalWithOptions(strings.NewReader(maxHdr), &raw, unlim); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("Unmarshal RawMessage MaxInt: got %v, want ErrUnexpectedEOF", err)
	}
	if err := Marshal(io.Discard, RawMessage(maxHdr)); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("Marshal RawMessage MaxInt: got %v, want ErrUnexpectedEOF", err)
	}
}

func TestRawMessageLinearScalingAndIterativeValidation(t *testing.T) {
	// Nested 1 MiB string at depth 100 should allocate O(N), not O(depth * N).
	payload := strings.Repeat("l", 100) + "1048576:" + strings.Repeat("a", 1048576) + strings.Repeat("e", 100)
	var m1, m2, m3 runtime.MemStats
	var raw RawMessage
	runtime.GC()
	runtime.ReadMemStats(&m1)
	if err := Unmarshal(strings.NewReader(payload), &raw); err != nil {
		t.Fatalf("Unmarshal nested RawMessage failed: %v", err)
	}
	runtime.ReadMemStats(&m2)
	if err := Marshal(io.Discard, raw); err != nil {
		t.Fatalf("Marshal nested RawMessage failed: %v", err)
	}
	runtime.ReadMemStats(&m3)

	if string(raw) != payload {
		t.Fatal("nested RawMessage bytes mismatch")
	}
	if unmarshalAlloc := m2.TotalAlloc - m1.TotalAlloc; unmarshalAlloc > 16<<20 {
		t.Fatalf("Unmarshal nested RawMessage allocated too much: %d bytes", unmarshalAlloc)
	}
	if marshalAlloc := m3.TotalAlloc - m2.TotalAlloc; marshalAlloc > 1<<20 {
		t.Fatalf("Marshal nested RawMessage allocated too much: %d bytes", marshalAlloc)
	}

	// Deeply nested RawMessage (50,000 levels) must validate iteratively in linear time without stack overflow.
	deep := RawMessage(strings.Repeat("l", 50000) + "i1e" + strings.Repeat("e", 50000))
	if err := Marshal(io.Discard, deep); err != nil {
		t.Fatalf("Marshal deep RawMessage failed: %v", err)
	}
	unclosed := RawMessage(strings.Repeat("l", 50000))
	if err := Marshal(io.Discard, unclosed); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("Marshal unclosed deep RawMessage: got %v, want ErrUnexpectedEOF", err)
	}

	// Structural edge cases in validateRawMessage.
	for _, valid := range []string{"de", "le", "0:", "d1:ad1:bi2ee1:ci3ee", "ld1:ai1eei2ee", "d1:al1:be1:ci3ee"} {
		if err := Marshal(io.Discard, RawMessage(valid)); err != nil {
			t.Fatalf("Marshal(RawMessage(%q)) unexpected error: %v", valid, err)
		}
	}
	for _, invalid := range []string{"", "d1:ae", "di1e1:ae", "d+1:ai1ee", "i0x1.fp3e", "i18446744073709551616e", "i1eextra", "d1:a"} {
		if err := Marshal(io.Discard, RawMessage(invalid)); err == nil {
			t.Fatalf("Marshal(RawMessage(%q)) expected error, got nil", invalid)
		}
	}
}

func TestUnmarshalCompositeIntoAny(t *testing.T) {
	var a any
	if err := Unmarshal(strings.NewReader("d1:ad1:bi2ee1:cli1ei2ee1:di5ee"), &a); err != nil {
		t.Fatalf("Unmarshal into any failed: %v", err)
	}
	want := map[string]any{
		"a": map[string]any{"b": int64(2)},
		"c": []any{int64(1), int64(2)},
		"d": int64(5),
	}
	if !reflect.DeepEqual(a, want) {
		t.Fatalf("got %#v, want %#v", a, want)
	}

	var m map[string]any
	if err := Unmarshal(strings.NewReader("d1:ad1:bi2ee1:cli1ei2ee1:di5ee"), &m); err != nil {
		t.Fatalf("Unmarshal into map[string]any failed: %v", err)
	}
	if !reflect.DeepEqual(m, want) {
		t.Fatalf("got %#v, want %#v", m, want)
	}

	var s []any
	if err := Unmarshal(strings.NewReader("lli1eed1:ai1eei5ee"), &s); err != nil {
		t.Fatalf("Unmarshal into []any failed: %v", err)
	}
	wantSlice := []any{[]any{int64(1)}, map[string]any{"a": int64(1)}, int64(5)}
	if !reflect.DeepEqual(s, wantSlice) {
		t.Fatalf("got %#v, want %#v", s, wantSlice)
	}

	var pm map[string]*any
	if err := Unmarshal(strings.NewReader("d1:ali1ei2eee"), &pm); err != nil {
		t.Fatalf("Unmarshal into map[string]*any failed: %v", err)
	}
	if pm["a"] == nil || !reflect.DeepEqual(*pm["a"], []any{int64(1), int64(2)}) {
		t.Fatalf("map[string]*any = %#v", pm)
	}

	// Empty list and dict into any become non-nil empty containers.
	var emptyList, emptyDict any
	if err := Unmarshal(strings.NewReader("le"), &emptyList); err != nil || !reflect.DeepEqual(emptyList, []any{}) {
		t.Fatalf("empty list into any: %#v, err=%v", emptyList, err)
	}
	if err := Unmarshal(strings.NewReader("de"), &emptyDict); err != nil || !reflect.DeepEqual(emptyDict, map[string]any{}) {
		t.Fatalf("empty dict into any: %#v, err=%v", emptyDict, err)
	}
}

func TestMaxElementsCountsDictKeysAcrossAllParsers(t *testing.T) {
	opts := Options{MaxElements: 2}
	const input = "d1:ai1ee" // 3 elements: dict, key "a", int 1

	if _, err := DecodeWithOptions(strings.NewReader(input), opts); err == nil {
		t.Fatal("Decode: expected MaxElements error")
	}
	var m map[string]int
	if err := UnmarshalWithOptions(strings.NewReader(input), &m, opts); err == nil {
		t.Fatal("Unmarshal map: expected MaxElements error")
	}
	var raw RawMessage
	if err := UnmarshalWithOptions(strings.NewReader(input), &raw, opts); err == nil {
		t.Fatal("Unmarshal RawMessage: expected MaxElements error")
	}
	var empty struct{}
	if err := UnmarshalWithOptions(strings.NewReader(input), &empty, opts); err == nil {
		t.Fatal("Unmarshal discarded struct field: expected MaxElements error")
	}
}

func TestRejectSignedDictKeyLengths(t *testing.T) {
	for _, in := range []string{"d+1:ai1ee", "d-0:i1ee"} {
		if _, err := Decode(strings.NewReader(in)); err == nil {
			t.Fatalf("Decode(%q): expected error", in)
		}
		var m map[string]int
		if err := Unmarshal(strings.NewReader(in), &m); err == nil {
			t.Fatalf("Unmarshal(%q): expected error, got %v", in, m)
		}
		var raw RawMessage
		if err := Unmarshal(strings.NewReader(in), &raw); err == nil {
			t.Fatalf("Unmarshal RawMessage(%q): expected error", in)
		}
	}
}

func TestRejectHexFloatsAndOverflowIntegers(t *testing.T) {
	for _, in := range []string{"i0x1.fp3e", "i0X1P2e", "i18446744073709551616e", "i-9223372036854775809e"} {
		if _, err := Decode(strings.NewReader(in)); err == nil {
			t.Fatalf("Decode(%q): expected error", in)
		}
		var a any
		if err := Unmarshal(strings.NewReader(in), &a); err == nil {
			t.Fatalf("Unmarshal(%q, any): expected error, got %T(%v)", in, a, a)
		}
		var f float64
		if err := Unmarshal(strings.NewReader(in), &f); err == nil {
			t.Fatalf("Unmarshal(%q, float64): expected error, got %v", in, f)
		}
		var raw RawMessage
		if err := Unmarshal(strings.NewReader(in), &raw); err == nil {
			t.Fatalf("Unmarshal(%q, RawMessage): expected error", in)
		}
	}
}

func TestStructTagExactMatchDashCommaAndDuplicateMarshal(t *testing.T) {
	type Swap struct {
		A int `bencode:"b"`
		B int `bencode:"a"`
	}
	var sw Swap
	if err := Unmarshal(strings.NewReader("d1:ai1e1:bi2ee"), &sw); err != nil {
		t.Fatal(err)
	}
	if sw.A != 2 || sw.B != 1 {
		t.Fatalf("Swap = %+v, want {A:2 B:1}", sw)
	}

	type CaseS struct {
		URL int
		Url int
	}
	var cbuf bytes.Buffer
	if err := Marshal(&cbuf, CaseS{URL: 1, Url: 2}); err != nil {
		t.Fatal(err)
	}
	var cs CaseS
	if err := Unmarshal(&cbuf, &cs); err != nil {
		t.Fatal(err)
	}
	if cs.URL != 1 || cs.Url != 2 {
		t.Fatalf("CaseS = %+v, want {URL:1 Url:2}", cs)
	}

	// Raw invalid UTF-8 keys must not collide via strings.ToLower.
	type RawKey struct {
		A int `bencode:"\xff"`
		B int `bencode:"\xfe"`
	}
	var rbuf bytes.Buffer
	if err := Marshal(&rbuf, RawKey{A: 1, B: 2}); err != nil {
		t.Fatal(err)
	}
	var rk RawKey
	if err := Unmarshal(&rbuf, &rk); err != nil {
		t.Fatal(err)
	}
	if rk.A != 1 || rk.B != 2 {
		t.Fatalf("RawKey = %+v, want {A:1 B:2}", rk)
	}

	// Literal "-" key via `bencode:"-,"`
	type Dash struct {
		D int `bencode:"-,"`
	}
	var dashBuf bytes.Buffer
	if err := Marshal(&dashBuf, Dash{D: 5}); err != nil {
		t.Fatal(err)
	}
	if dashBuf.String() != "d1:-i5ee" {
		t.Fatalf("Dash Marshal = %q, want d1:-i5ee", dashBuf.String())
	}
	var dOut Dash
	if err := Unmarshal(&dashBuf, &dOut); err != nil || dOut.D != 5 {
		t.Fatalf("Dash Unmarshal = %+v, err=%v", dOut, err)
	}

	// Duplicate struct tags must fail in Marshal with zero partial output.
	type Dup struct {
		A int `bencode:"x"`
		B int `bencode:"x"`
	}
	var dupBuf bytes.Buffer
	if err := Marshal(&dupBuf, Dup{A: 1, B: 2}); err == nil {
		t.Fatalf("expected duplicate key error, got %q", dupBuf.String())
	}
	if dupBuf.Len() != 0 {
		t.Fatalf("expected zero bytes written on duplicate key error, got %q", dupBuf.String())
	}

	// Duplicate tags where only one is emitted via omitempty remain valid.
	type DupOmit struct {
		A string `bencode:"x,omitempty"`
		B string `bencode:"x,omitempty"`
	}
	dupBuf.Reset()
	if err := Marshal(&dupBuf, DupOmit{B: "ok"}); err != nil {
		t.Fatalf("DupOmit single emitted failed: %v", err)
	}
	if dupBuf.String() != "d1:x2:oke" {
		t.Fatalf("DupOmit = %q, want d1:x2:oke", dupBuf.String())
	}
}

func TestMapTypeMismatchNoZeroEntry(t *testing.T) {
	var m map[string]int
	if err := Unmarshal(strings.NewReader("d1:a3:str1:bi2ee"), &m); err != nil {
		t.Fatal(err)
	}
	if len(m) != 1 || m["b"] != 2 {
		t.Fatalf("got %#v, want map[b:2]", m)
	}
	if _, exists := m["a"]; exists {
		t.Fatalf("unexpected zero entry inserted for mismatched key 'a': %#v", m)
	}

	// Existing entry preserved when a duplicate key has mismatched value type.
	m2 := map[string]int{"a": 42}
	if err := Unmarshal(strings.NewReader("d1:a3:stre"), &m2); err != nil {
		t.Fatal(err)
	}
	if m2["a"] != 42 {
		t.Fatalf("expected existing entry 42 preserved, got %#v", m2)
	}
}

func TestSliceResetAndBackingArrayZeroing(t *testing.T) {
	s1 := []int{10, 20, 30}
	if err := Unmarshal(strings.NewReader("li1ee"), &s1); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(s1, []int{1}) {
		t.Fatalf("shorter list: got %v, want [1]", s1)
	}

	s2 := []int{10, 20, 30}
	if err := Unmarshal(strings.NewReader("le"), &s2); err != nil {
		t.Fatal(err)
	}
	if s2 == nil || len(s2) != 0 {
		t.Fatalf("empty list: got %#v, want non-nil empty slice", s2)
	}

	// Reused slice s[:0] must not leak stale backing-array values on type mismatch.
	s3 := []int{10, 20, 30}
	s3 = s3[:0]
	if err := Unmarshal(strings.NewReader("l3:abc3:defe"), &s3); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(s3, []int{0, 0}) {
		t.Fatalf("reused slice mismatch leaked stale data: got %v, want [0 0]", s3)
	}

	// Empty list into *[2]int allocates non-nil pointer; shorter list zeroes trailing elements.
	var pArr *[2]int
	if err := Unmarshal(strings.NewReader("le"), &pArr); err != nil {
		t.Fatal(err)
	}
	if pArr == nil || *pArr != [2]int{0, 0} {
		t.Fatalf("empty list into *[2]int: got %v", pArr)
	}
	arr := [3]int{10, 20, 30}
	if err := Unmarshal(strings.NewReader("li1ee"), &arr); err != nil {
		t.Fatal(err)
	}
	if arr != [3]int{1, 0, 0} {
		t.Fatalf("shorter list into [3]int: got %v, want [1 0 0]", arr)
	}
}

func TestStrictMaxUint64RoundTrip(t *testing.T) {
	var buf bytes.Buffer
	if err := Marshal(&buf, uint64(math.MaxUint64)); err != nil {
		t.Fatal(err)
	}
	opts := Options{Strict: true}

	val, err := DecodeWithOptions(bytes.NewReader(buf.Bytes()), opts)
	if err != nil {
		t.Fatalf("strict Decode(MaxUint64) failed: %v", err)
	}
	if u, ok := val.(uint64); !ok || u != math.MaxUint64 {
		t.Fatalf("strict Decode(MaxUint64) = %T(%v)", val, val)
	}

	var u uint64
	if err := UnmarshalWithOptions(bytes.NewReader(buf.Bytes()), &u, opts); err != nil || u != math.MaxUint64 {
		t.Fatalf("strict Unmarshal(MaxUint64) = %d, err=%v", u, err)
	}

	var i int64
	if err := UnmarshalWithOptions(bytes.NewReader(buf.Bytes()), &i, opts); err == nil {
		t.Fatalf("strict Unmarshal(MaxUint64 into int64): expected overflow error, got %d", i)
	}

	for _, bad := range []string{"i18446744073709551616e", "i-9223372036854775809e"} {
		if _, err := DecodeWithOptions(strings.NewReader(bad), opts); err == nil {
			t.Fatalf("strict Decode(%q): expected error", bad)
		}
		var u2 uint64
		if err := UnmarshalWithOptions(strings.NewReader(bad), &u2, opts); err == nil {
			t.Fatalf("strict Unmarshal(%q): expected error", bad)
		}
	}
}

func TestOptionsZeroValueUsesDefaults(t *testing.T) {
	val, err := DecodeWithOptions(strings.NewReader("d1:ai1ee"), Options{Strict: true})
	if err != nil {
		t.Fatalf("Options{Strict: true} failed on valid input: %v", err)
	}
	if !reflect.DeepEqual(val, map[string]any{"a": int64(1)}) {
		t.Fatalf("got %#v", val)
	}

	// Empty stream still returns io.EOF with zero Options.
	if _, err := DecodeWithOptions(strings.NewReader(""), Options{}); !errors.Is(err, io.EOF) {
		t.Fatalf("empty stream: got %v, want io.EOF", err)
	}

	// Default depth limit (100) still applies when MaxDepth is 0.
	tooDeep := strings.Repeat("l", DefaultMaxDepth+1) + strings.Repeat("e", DefaultMaxDepth+1)
	if _, err := DecodeWithOptions(strings.NewReader(tooDeep), Options{Strict: true}); err == nil {
		t.Fatal("expected DefaultMaxDepth enforcement when MaxDepth is 0")
	}
}

func TestMultiLevelPointersNamedMapKeysAndCyclicPtr(t *testing.T) {
	type Inner struct{ A int }
	var ppS **Inner
	if err := Unmarshal(strings.NewReader("d1:Ai7ee"), &ppS); err != nil {
		t.Fatal(err)
	}
	if ppS == nil || *ppS == nil || (**ppS).A != 7 {
		t.Fatalf("**Inner not populated: %#v", ppS)
	}

	var ppM **map[string]int
	if err := Unmarshal(strings.NewReader("d1:ai9ee"), &ppM); err != nil {
		t.Fatal(err)
	}
	if ppM == nil || *ppM == nil || (**ppM)["a"] != 9 {
		t.Fatalf("**map not populated: %#v", ppM)
	}

	var ppRaw **RawMessage
	if err := Unmarshal(strings.NewReader("1:x"), &ppRaw); err != nil {
		t.Fatal(err)
	}
	if ppRaw == nil || *ppRaw == nil || string(**ppRaw) != "1:x" {
		t.Fatalf("**RawMessage = %v, want \"1:x\"", ppRaw)
	}

	type MyKey string
	var buf bytes.Buffer
	if err := Marshal(&buf, map[MyKey]int{"a": 1}); err != nil {
		t.Fatal(err)
	}
	var mk map[MyKey]int
	if err := Unmarshal(&buf, &mk); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(mk, map[MyKey]int{"a": 1}) {
		t.Fatalf("map[MyKey]int = %#v, want map[a:1]", mk)
	}

	// Self-referential pointer type must not hang.
	type P *P
	var p P
	if err := Unmarshal(strings.NewReader("i1e"), &p); err != nil {
		t.Fatalf("Unmarshal into cyclic pointer type failed: %v", err)
	}
}

func TestStrictGarbageNotUnexpectedEOF(t *testing.T) {
	opts := Options{Strict: true}
	for _, in := range []string{"x", "e", strings.Repeat("x", 70)} {
		_, err := DecodeWithOptions(strings.NewReader(in), opts)
		if err == nil {
			t.Fatalf("strict Decode(%q): expected error", in)
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("strict Decode(%q): got ErrUnexpectedEOF, want syntax error", in)
		}
		if strings.Contains(err.Error(), "'120'") || strings.Contains(err.Error(), "'101'") {
			t.Fatalf("error printed decimal ASCII byte instead of char: %v", err)
		}
	}
}

func TestOverflowDoesNotAllocateNilPointerField(t *testing.T) {
	type PSmall struct {
		Small *uint8
		Other int
	}
	var ps PSmall
	if err := Unmarshal(strings.NewReader("d5:smalli300e5:otheri9ee"), &ps); err == nil {
		t.Fatal("expected overflow error")
	}
	if ps.Small != nil {
		t.Fatalf("expected Small to stay nil on overflow, got %v", *ps.Small)
	}
	if ps.Other != 0 {
		t.Fatalf("expected Other to remain untouched after overflow error, got %d", ps.Other)
	}
}

func TestStructTagMatchesEncodingJSONAndNoBinaryFallback(t *testing.T) {
	// Explicit tag prevents matching via Go field name (matches encoding/json).
	type User struct {
		ID string `bencode:"user_id"`
	}
	var u User
	if err := Unmarshal(strings.NewReader("d7:user_id4:good2:id4:evile"), &u); err != nil {
		t.Fatal(err)
	}
	if u.ID != "good" {
		t.Fatalf("got ID=%q, want \"good\"", u.ID)
	}

	// Swapped tags with uppercase input keys match folded tags cleanly.
	type Swap struct {
		A int `bencode:"b"`
		B int `bencode:"a"`
	}
	var sw Swap
	if err := Unmarshal(strings.NewReader("d1:Ai1e1:Bi2ee"), &sw); err != nil {
		t.Fatal(err)
	}
	if sw.A != 2 || sw.B != 1 {
		t.Fatalf("got %+v, want {A:2 B:1}", sw)
	}

	// Invalid UTF-8 key must not match a different invalid UTF-8 tag in Pass 2.
	type BinTag struct {
		A int `bencode:"\xff"`
	}
	var bt BinTag
	if err := Unmarshal(strings.NewReader("d1:\xfei7ee"), &bt); err != nil {
		t.Fatal(err)
	}
	if bt.A != 0 {
		t.Fatalf("invalid UTF-8 key collided in Pass 2: got %+v, want {A:0}", bt)
	}
}

func TestNonStringKeyMapUntouched(t *testing.T) {
	var m map[int]int
	if err := Unmarshal(strings.NewReader("d1:ai1ee"), &m); err != nil {
		t.Fatal(err)
	}
	if m != nil {
		t.Fatalf("expected nil map[int]int, got %#v", m)
	}

	var outer map[string]*map[int]int
	if err := Unmarshal(strings.NewReader("d1:ad1:bi1eee"), &outer); err != nil {
		t.Fatal(err)
	}
	if len(outer) != 0 {
		t.Fatalf("expected empty outer map, got %#v", outer)
	}
}

func TestFailedParseDoesNotClobberMapSliceOrAppendPhantomElement(t *testing.T) {
	m := map[string][]int{"a": {1, 2, 3}}
	if err := Unmarshal(strings.NewReader("d1:ali9e"), &m); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("got %v, want ErrUnexpectedEOF", err)
	}
	if !reflect.DeepEqual(m["a"], []int{1, 2, 3}) {
		t.Fatalf("failed parse clobbered existing map slice: got %v, want [1 2 3]", m["a"])
	}

	// MaxElements rejection on element 1 must not leave a phantom zero in the slice.
	var s []int
	if err := UnmarshalWithOptions(strings.NewReader("li1ei2ee"), &s, Options{MaxElements: 2}); err == nil {
		t.Fatal("expected MaxElements error")
	}
	if !reflect.DeepEqual(s, []int{1}) {
		t.Fatalf("slice had phantom element after limit error: got %v, want [1]", s)
	}

	var s2 []int
	if err := Unmarshal(strings.NewReader("lxe"), &s2); err == nil {
		t.Fatal("expected syntax error")
	}
	if len(s2) != 0 {
		t.Fatalf("slice had phantom element after syntax error: got %v, want empty", s2)
	}
}

func TestValidateRawMessageBoundariesAndDecoderHelpers(t *testing.T) {
	// Long invalid raw number without delimiter fails fast without scanning huge buffers.
	noDelimInt := RawMessage("i" + strings.Repeat("0", 1024))
	if err := Marshal(io.Discard, noDelimInt); err == nil {
		t.Fatal("expected error for long raw integer without delimiter")
	}
	noDelimStr := RawMessage(strings.Repeat("0", 1024))
	if err := Marshal(io.Discard, noDelimStr); err == nil {
		t.Fatal("expected error for long raw string length without delimiter")
	}
	// Exact maxNumLen (64) payload bytes in validateRawMessage succeeds; 65 fails.
	raw64 := RawMessage("i" + strings.Repeat("0", maxNumLen-1) + "1e")
	if err := Marshal(io.Discard, raw64); err != nil {
		t.Fatalf("64-byte raw integer failed: %v", err)
	}
	raw65 := RawMessage("i" + strings.Repeat("0", maxNumLen) + "1e")
	if err := Marshal(io.Discard, raw65); err == nil {
		t.Fatal("65-byte raw integer: expected error")
	}

	// Non-strict i+<uint64>e above MaxInt64 accepted; strict rejects it.
	if v, err := Decode(strings.NewReader("i+9223372036854775808e")); err != nil || v != uint64(9223372036854775808) {
		t.Fatalf("non-strict i+uint64: got %T(%v), err=%v", v, v, err)
	}
	if _, err := DecodeWithOptions(strings.NewReader("i+9223372036854775808e"), Options{Strict: true}); err == nil {
		t.Fatal("strict i+uint64: expected error")
	}

	// Decoder.Unmarshal on empty stream returns io.EOF.
	var x int
	if err := NewDecoder(strings.NewReader("")).Unmarshal(&x); !errors.Is(err, io.EOF) {
		t.Fatalf("Decoder.Unmarshal empty: got %v, want io.EOF", err)
	}

	// NewDecoder(br) reads directly from br; caller reads remainder directly from br.
	br := bufio.NewReader(strings.NewReader("i1eTAIL"))
	dec := NewDecoder(br)
	if v, err := dec.Decode(); err != nil || v != int64(1) {
		t.Fatalf("got %v, %v", v, err)
	}
	rem, err := io.ReadAll(br)
	if err != nil || string(rem) != "TAIL" {
		t.Fatalf("remainder from shared bufio.Reader = %q, err=%v", string(rem), err)
	}

	// SetMax*(0) restores defaults; negative values disable limits.
	deep101 := strings.Repeat("l", DefaultMaxDepth+1) + strings.Repeat("e", DefaultMaxDepth+1)
	if _, err := NewDecoder(strings.NewReader(deep101)).SetMaxDepth(0).Decode(); err == nil {
		t.Fatal("SetMaxDepth(0) should enforce DefaultMaxDepth")
	}
	if _, err := NewDecoder(strings.NewReader(deep101)).SetMaxDepth(-1).Decode(); err != nil {
		t.Fatalf("SetMaxDepth(-1) should allow depth 101: %v", err)
	}
}

type fuzzRichTarget struct {
	Str    string         `bencode:"s"`
	Bytes  []byte         `bencode:"b"`
	Int8   int8           `bencode:"i8"`
	Uint16 *uint16        `bencode:"u16"`
	Float  float32        `bencode:"f"`
	List   []int          `bencode:"l"`
	Arr    [2]string      `bencode:"a"`
	Map    map[string]any `bencode:"m"`
	BadMap map[int]string `bencode:"bm"`
	Raw    RawMessage     `bencode:"r"`
	RawPtr **RawMessage   `bencode:"rp"`
	Any    any            `bencode:"any"`
	Reader io.Reader      `bencode:"rd"`
	Skip   string         `bencode:"-"`
	Dash   int            `bencode:"-,"`
}

func FuzzDifferential(f *testing.F) {
	seeds := []string{
		"", "i", "i0e", "i-0e", "i03e", "i+5e", "i-9223372036854775808e",
		"i9223372036854775808e", "i+9223372036854775808e", "i18446744073709551615e", "i18446744073709551616e",
		"i7.5e", "i0x1.fp3e", "0:", "3:abc", "03:abc", "+3:abc", "-1:abc",
		"le", "de", "d1:ai1ee", "d+1:ai1ee", "d-0:i1ee", "di1ei2ee",
		"d1:zi1e1:ai2ee", "d1:ai1e1:ai2ee", "d1:ad1:bi2ee1:cli1ei2eee",
		"d1:ae", "x", "e", "5:", "67108864:", "03:abci2e",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		for _, strict := range []bool{false, true} {
			opts := Options{
				MaxStringLength: 1024,
				MaxDepth:        32,
				MaxElements:     256,
				Strict:          strict,
			}

			decVal, decErr := DecodeWithOptions(bytes.NewReader(data), opts)

			var anyVal any
			anyErr := UnmarshalWithOptions(bytes.NewReader(data), &anyVal, opts)

			brRaw := bufio.NewReader(bytes.NewReader(data))
			var raw RawMessage
			rawErr := UnmarshalWithOptions(brRaw, &raw, opts)

			// Exercise rich typed struct unmarshaling to verify panic-freedom.
			var target fuzzRichTarget
			_ = UnmarshalWithOptions(bytes.NewReader(data), &target, opts)

			// In strict mode, all three parsers must agree on accept/reject and decoded value.
			if strict {
				if (decErr == nil) != (anyErr == nil) || (decErr == nil) != (rawErr == nil) {
					t.Fatalf("strict parser divergence on %q: Decode=%v Unmarshal=%v Raw=%v", data, decErr, anyErr, rawErr)
				}
				if decErr == nil && !reflect.DeepEqual(decVal, anyVal) {
					t.Fatalf("strict value divergence on %q: Decode=%#v Unmarshal=%#v", data, decVal, anyVal)
				}
			} else {
				// In non-strict mode, Unmarshal(any) and Unmarshal(RawMessage) must always agree on accept/reject,
				// and whenever Decode succeeds, Unmarshal(any) must produce the identical value.
				if (anyErr == nil) != (rawErr == nil) {
					t.Fatalf("non-strict Unmarshal vs Raw divergence on %q: Unmarshal=%v Raw=%v", data, anyErr, rawErr)
				}
				if decErr == nil {
					if anyErr != nil {
						t.Fatalf("non-strict Decode succeeded (%#v) but Unmarshal failed (%v) on %q", decVal, anyErr, data)
					}
					if !reflect.DeepEqual(decVal, anyVal) {
						t.Fatalf("non-strict value divergence on %q: Decode=%#v Unmarshal=%#v", data, decVal, anyVal)
					}
				}
			}

			// Any valid RawMessage captured by Unmarshal must equal the exact consumed prefix of data
			// and pass Marshal(RawMessage) unchanged.
			if rawErr == nil {
				rem, err := io.ReadAll(brRaw)
				if err != nil {
					t.Fatalf("reading remainder failed: %v", err)
				}
				consumed := data[:len(data)-len(rem)]
				if !bytes.Equal(raw, consumed) {
					t.Fatalf("RawMessage mismatch vs consumed prefix: got %q, want %q", raw, consumed)
				}
				var out bytes.Buffer
				if err := Marshal(&out, raw); err != nil {
					t.Fatalf("Marshal(RawMessage(%q)) failed after Unmarshal succeeded: %v", raw, err)
				}
				if !bytes.Equal(out.Bytes(), raw) {
					t.Fatalf("Marshal(RawMessage) altered bytes: got %q, want %q", out.Bytes(), raw)
				}
			}
		}
	})
}
