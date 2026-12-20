// Copyright 2009 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package bencode implements encoding and decoding of the BitTorrent bencode
// format (BEP 3).
package bencode

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"strconv"
	"strings"
)

// RawMessage is a raw encoded bencode value. It can be used to delay
// bencode decoding or to access the original bytes of a bencoded value
// (such as the "info" dictionary in a BitTorrent metainfo file).
type RawMessage []byte

// Default limits for decoding bencode data.
const (
	// DefaultMaxStringLength is the default maximum string length (64 MiB).
	DefaultMaxStringLength int64 = 64 * 1024 * 1024

	// DefaultMaxDepth is the default maximum nesting depth for lists and dictionaries.
	DefaultMaxDepth int = 100

	// DefaultMaxElements is the default maximum number of bencode values parsed.
	DefaultMaxElements int64 = 3_000_000

	// maxNumLen is the maximum number of bytes allowed in an integer or string
	// length representation (excluding the terminating delimiter).
	maxNumLen int = 64

	// initialStringChunkSize caps the upfront allocation when a string body is
	// not already buffered, preventing large allocations on truncated inputs.
	initialStringChunkSize int64 = 4 * 1024
)

// Options specifies configuration and resource limits for decoding bencode data.
//
// Zero values for MaxStringLength, MaxDepth, and MaxElements use their
// respective DefaultMax* values (making Options{Strict: true} usable directly).
// Negative values disable the corresponding limit.
type Options struct {
	// MaxStringLength limits the maximum length in bytes of any individual bencode
	// string (not the cumulative byte size of a decoded value or RawMessage).
	// Zero uses DefaultMaxStringLength (64 MiB). Negative values disable the limit.
	MaxStringLength int64

	// MaxDepth limits the maximum nesting depth for nested lists and dictionaries.
	// Zero uses DefaultMaxDepth (100). Negative values disable the limit
	// (warning: the decoder is recursive, so disabling MaxDepth on untrusted input
	// can cause an unrecoverable goroutine stack overflow).
	MaxDepth int

	// MaxElements limits the total number of bencode values parsed per Decode or
	// Unmarshal call, counting containers, dictionary keys, and scalar values
	// (for example, "d1:ai1ee" is 3 elements).
	// Zero uses DefaultMaxElements (3,000,000). Negative values disable the limit.
	// Note that 3,000,000 empty containers can still allocate ~190 MiB in Decode;
	// consider a lower limit or io.LimitReader for untrusted network streams.
	MaxElements int64

	// Strict enables strict adherence to the BitTorrent BEP 3 bencode specification:
	// - Rejects integer representations with leading zeros (e.g. "i03e" is rejected; "i0e" is allowed).
	// - Rejects negative zero ("i-0e").
	// - Rejects explicit positive sign ("i+5e").
	// - Rejects non-integer numbers (such as legacy non-strict floats in Unmarshal/RawMessage).
	// - Accepts canonical integers in the int64/uint64 range [math.MinInt64, math.MaxUint64].
	// - Enforces lexicographically sorted dictionary keys without duplicates.
	// - Rejects string lengths with leading zeros or signs (e.g. "03:abc", "+3:abc").
	Strict bool
}

func normalizeOptions(opts Options) Options {
	if opts.MaxStringLength == 0 {
		opts.MaxStringLength = DefaultMaxStringLength
	}
	if opts.MaxDepth == 0 {
		opts.MaxDepth = DefaultMaxDepth
	}
	if opts.MaxElements == 0 {
		opts.MaxElements = DefaultMaxElements
	}
	return opts
}

// DefaultOptions returns a new Options struct initialized with standard limits.
func DefaultOptions() Options {
	return Options{
		MaxStringLength: DefaultMaxStringLength,
		MaxDepth:        DefaultMaxDepth,
		MaxElements:     DefaultMaxElements,
		Strict:          false,
	}
}

// Decoder reads and decodes bencode values from an input stream.
type Decoder struct {
	r    *bufio.Reader
	opts Options
}

// NewDecoder returns a new Decoder reading from r with DefaultOptions.
// If r is already a *bufio.Reader, Decoder reads from it directly without
// wrapping it in another buffer.
func NewDecoder(r io.Reader) *Decoder {
	return NewDecoderWithOptions(r, DefaultOptions())
}

// NewDecoderWithOptions returns a new Decoder reading from r with the given Options.
// If r is already a *bufio.Reader, Decoder reads from it directly without
// wrapping it in another buffer.
func NewDecoderWithOptions(r io.Reader, opts Options) *Decoder {
	br, ok := r.(*bufio.Reader)
	if !ok {
		br = bufio.NewReader(r)
	}
	return &Decoder{
		r:    br,
		opts: opts,
	}
}

// Buffered returns a non-consuming reader of the data remaining in the
// Decoder's buffer. The returned reader is valid until the next call to
// Decode, Unmarshal, or (if a *bufio.Reader was passed to NewDecoder) any
// direct read from that *bufio.Reader.
//
// When NewDecoder wrapped an unbuffered io.Reader r, combine the buffered prefix
// with the remaining stream via io.MultiReader(dec.Buffered(), r). When r was
// already a *bufio.Reader, read trailing bytes directly from r instead of
// combining it with dec.Buffered() (which would duplicate buffered bytes).
func (d *Decoder) Buffered() io.Reader {
	n := d.r.Buffered()
	if n == 0 {
		return bytes.NewReader(nil)
	}
	buf, err := d.r.Peek(n)
	if err != nil {
		return bytes.NewReader(nil)
	}
	return bytes.NewReader(buf)
}

// SetMaxStringLength sets the maximum string length in bytes and returns the Decoder.
// Zero uses DefaultMaxStringLength; negative values disable the limit.
func (d *Decoder) SetMaxStringLength(limit int64) *Decoder {
	d.opts.MaxStringLength = limit
	return d
}

// SetMaxDepth sets the maximum nesting depth and returns the Decoder.
// Zero uses DefaultMaxDepth; negative values disable the limit (warning: the
// decoder is recursive, so disabling MaxDepth on untrusted input can cause an
// unrecoverable goroutine stack overflow).
func (d *Decoder) SetMaxDepth(depth int) *Decoder {
	d.opts.MaxDepth = depth
	return d
}

// SetMaxElements sets the maximum total elements limit and returns the Decoder.
// Zero uses DefaultMaxElements; negative values disable the limit.
func (d *Decoder) SetMaxElements(elements int64) *Decoder {
	d.opts.MaxElements = elements
	return d
}

// SetStrict sets whether strict BEP 3 validation is enabled and returns the Decoder.
func (d *Decoder) SetStrict(strict bool) *Decoder {
	d.opts.Strict = strict
	return d
}

// Decode reads the next bencode value from the stream and returns its generic Go representation.
// Resource limits apply per Decode call.
func (d *Decoder) Decode() (data any, err error) {
	state := newDecodeState(d.opts)
	return state.decode(d.r)
}

func validateUnmarshalTarget(val any) (reflect.Value, error) {
	if val == nil {
		return reflect.Value{}, errors.New("Attempt to unmarshal into a non-pointer")
	}
	rv := reflect.ValueOf(val)
	if rv.Kind() != reflect.Ptr {
		return reflect.Value{}, errors.New("Attempt to unmarshal into a non-pointer")
	}
	if rv.IsNil() {
		return reflect.Value{}, errors.New("Attempt to unmarshal into a nil pointer")
	}
	return rv.Elem(), nil
}

// Unmarshal reads the next bencode value and parses it into val (which must be
// a non-nil pointer). Resource limits apply per Unmarshal call.
func (d *Decoder) Unmarshal(val any) error {
	target, err := validateUnmarshalTarget(val)
	if err != nil {
		return err
	}
	state := newDecodeState(d.opts)
	return unmarshalValueWithState(d.r, target, state)
}

// Decode parses the next bencode value from reader and returns the generic
// bencode object representation: string, int64, uint64, []any, or
// map[string]any. Unlike Unmarshal in non-strict mode, Decode does not accept
// legacy float literals.
//
// If reader is not a *bufio.Reader, Decode wraps it in a temporary buffered
// reader that may read ahead past the decoded value. Use NewDecoder or pass a
// *bufio.Reader when reading multiple values or trailing data from a stream.
func Decode(reader io.Reader) (data any, err error) {
	br, ok := reader.(*bufio.Reader)
	if !ok {
		br = newBufioReader(reader)
		defer putBufioReader(br)
	}
	state := newDecodeState(DefaultOptions())
	return state.decode(br)
}

// DecodeWithOptions parses the next bencode value from reader with custom
// Options and returns the generic bencode representation.
//
// If reader is not a *bufio.Reader, DecodeWithOptions wraps it in a temporary
// buffered reader that may read ahead past the decoded value. Use
// NewDecoderWithOptions or pass a *bufio.Reader to preserve trailing bytes.
func DecodeWithOptions(reader io.Reader, opts Options) (data any, err error) {
	br, ok := reader.(*bufio.Reader)
	if !ok {
		br = newBufioReader(reader)
		defer putBufioReader(br)
	}
	state := newDecodeState(opts)
	return state.decode(br)
}

// Unmarshal reads and parses the next bencode value from r and stores the
// result in the value pointed to by val (which must be a non-nil pointer).
// Well-formed data that does not match the target type is ignored, except that
// numeric values overflowing their destination type return an error. On error,
// the destination may be partially modified.
//
// For example, given these definitions:
//
//	type Email struct {
//		Where string
//		Addr  string
//	}
//
//	type Result struct {
//		Name  string
//		Phone string
//		Email []Email
//	}
//
//	var res = Result{Name: "name", Phone: "phone"}
//
// unmarshaling the bencode stream
//
//	"d5:emailld5:where4:home4:addr15:gre@example.come" +
//	"d5:where4:work4:addr12:gre@work.comee4:name14:Gr" +
//	"ace R. Emlin7:address15:123 Main Streete"
//
// via Unmarshal(r, &res) is equivalent to assigning
//
//	res = Result{
//		Name:  "Grace R. Emlin",
//		Phone: "phone", // unchanged (absent from input)
//		Email: []Email{
//			{Where: "home", Addr: "gre@example.com"},
//			{Where: "work", Addr: "gre@work.com"},
//		},
//	}
//
// Struct field matching uses exported fields only. Each field's effective key
// comes from its `bencode` struct tag (or legacy single-string tag) if
// specified, otherwise its Go field name. `bencode:"-"` ignores a field, while
// `bencode:"-,"` matches the literal key "-". Unmarshal prefers an exact byte
// match on the effective key and falls back to UTF-8 case-insensitive matching
// on the effective key (matching encoding/json). Anonymous (embedded) struct
// fields are matched as nested dictionaries under their type name (unless
// overridden by a tag).
//
// Unmarshal allocates nil pointers along pointer chains, decodes bencode
// strings into string or []byte (including defined uint8 slices), captures
// verbatim bencode bytes into RawMessage, and decodes lists and dictionaries
// into an empty interface (`any`) as []any and map[string]any (replacing any
// pre-existing value stored in the interface). In non-strict mode, legacy
// decimal/exponent float literals (e.g. "i7.5e") are parsed via float64 and
// truncated toward zero when assigned to integer fields.
//
// If r is not a *bufio.Reader, Unmarshal wraps it in a temporary buffered
// reader that may read ahead past the decoded value. Use NewDecoder or pass a
// *bufio.Reader when reading multiple values or trailing data from a stream.
// Uses DefaultOptions.
func Unmarshal(r io.Reader, val any) (err error) {
	target, err := validateUnmarshalTarget(val)
	if err != nil {
		return err
	}
	br, ok := r.(*bufio.Reader)
	if !ok {
		br = newBufioReader(r)
		defer putBufioReader(br)
	}
	state := newDecodeState(DefaultOptions())
	return unmarshalValueWithState(br, target, state)
}

// UnmarshalWithOptions reads and parses bencode syntax data from r into val with custom Options.
//
// If r is not a *bufio.Reader, UnmarshalWithOptions wraps it in a temporary
// buffered reader that may read ahead past the decoded value. Use
// NewDecoderWithOptions or pass a *bufio.Reader to preserve trailing bytes.
func UnmarshalWithOptions(r io.Reader, val any, opts Options) error {
	target, err := validateUnmarshalTarget(val)
	if err != nil {
		return err
	}
	br, ok := r.(*bufio.Reader)
	if !ok {
		br = newBufioReader(r)
		defer putBufioReader(br)
	}
	state := newDecodeState(opts)
	return unmarshalValueWithState(br, target, state)
}

type decodeState struct {
	opts     Options
	depth    int
	elements int64
}

func newDecodeState(opts Options) *decodeState {
	return &decodeState{opts: normalizeOptions(opts)}
}

func (s *decodeState) incDepth() error {
	s.depth++
	if s.opts.MaxDepth > 0 && s.depth > s.opts.MaxDepth {
		return fmt.Errorf("bencode: nesting depth %d exceeds max depth limit of %d", s.depth, s.opts.MaxDepth)
	}
	return nil
}

func (s *decodeState) decDepth() {
	if s.depth > 0 {
		s.depth--
	}
}

func (s *decodeState) incElement() error {
	s.elements++
	if s.opts.MaxElements > 0 && s.elements > s.opts.MaxElements {
		return fmt.Errorf("bencode: element count %d exceeds max elements limit of %d", s.elements, s.opts.MaxElements)
	}
	return nil
}

func (s *decodeState) checkStringLength(length int64) error {
	if length < 0 {
		return fmt.Errorf("bencode: invalid negative string length: %d", length)
	}
	if s.opts.MaxStringLength > 0 && length > s.opts.MaxStringLength {
		return fmt.Errorf("bencode: string length %d exceeds limit of %d bytes", length, s.opts.MaxStringLength)
	}
	if length > int64(math.MaxInt) {
		return fmt.Errorf("bencode: string length %d exceeds max int size", length)
	}
	return nil
}

func readNumInto(r *bufio.Reader, delim byte, scratch *[maxNumLen]byte) ([]byte, error) {
	for i := 0; ; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return nil, eofToUnexpected(err)
		}
		if b == delim {
			return scratch[:i], nil
		}
		if i == maxNumLen {
			return nil, fmt.Errorf("bencode: number representation exceeds max length limit of %d bytes", maxNumLen)
		}
		scratch[i] = b
	}
}

func validateStrictInteger(buf []byte) error {
	if len(buf) == 0 {
		return errors.New("bencode: invalid integer: empty value in strict mode")
	}
	s := string(buf)
	if buf[0] == '+' {
		return fmt.Errorf("bencode: invalid integer %q: positive sign not allowed in strict mode", s)
	}
	if buf[0] == '-' {
		if len(buf) == 1 {
			return fmt.Errorf("bencode: invalid integer %q: missing digits after minus sign in strict mode", s)
		}
		if buf[1] == '0' {
			return fmt.Errorf("bencode: invalid integer %q: negative zero not allowed in strict mode", s)
		}
		for _, b := range buf[1:] {
			if b < '0' || b > '9' {
				return fmt.Errorf("bencode: invalid integer %q: non-digit character in strict mode", s)
			}
		}
		return nil
	}
	if buf[0] == '0' && len(buf) > 1 {
		return fmt.Errorf("bencode: invalid integer %q: leading zeros not allowed in strict mode", s)
	}
	for _, b := range buf {
		if b < '0' || b > '9' {
			return fmt.Errorf("bencode: invalid integer %q: non-digit character in strict mode", s)
		}
	}
	return nil
}

func validateStrictStringLength(buf []byte) error {
	if len(buf) == 0 {
		return errors.New("bencode: invalid string length: empty value in strict mode")
	}
	s := string(buf)
	if buf[0] == '+' || buf[0] == '-' {
		return fmt.Errorf("bencode: invalid string length %q: sign not allowed in strict mode", s)
	}
	if buf[0] == '0' && len(buf) > 1 {
		return fmt.Errorf("bencode: invalid string length %q: leading zeros not allowed in strict mode", s)
	}
	for _, b := range buf {
		if b < '0' || b > '9' {
			return fmt.Errorf("bencode: invalid string length %q: non-digit character in strict mode", s)
		}
	}
	return nil
}

type parsedIntKind uint8

const (
	parsedInt64 parsedIntKind = iota
	parsedUint64
	parsedFloat64
)

func parseIntBytes(buf []byte, strict, allowLegacyFloat bool) (parsedIntKind, int64, uint64, float64, error) {
	str := string(buf)
	if strict {
		if err := validateStrictInteger(buf); err != nil {
			return 0, 0, 0, 0, err
		}
	}
	if i, err := strconv.ParseInt(str, 10, 64); err == nil {
		return parsedInt64, i, 0, 0, nil
	} else {
		uintStr := str
		if !strict {
			uintStr = strings.TrimPrefix(str, "+")
		}
		if u, uerr := strconv.ParseUint(uintStr, 10, 64); uerr == nil {
			return parsedUint64, 0, u, 0, nil
		}
		if !strict && allowLegacyFloat {
			if f, ferr := parseLegacyFloat(str); ferr == nil {
				return parsedFloat64, 0, 0, f, nil
			} else {
				return 0, 0, 0, 0, ferr
			}
		}
		return 0, 0, 0, 0, fmt.Errorf("bencode: invalid integer %q: %w", str, err)
	}
}

func parseLegacyFloat(str string) (float64, error) {
	if !strings.ContainsAny(str, ".E") || strings.ContainsAny(str, "_xXpP") {
		return 0, fmt.Errorf("bencode: bad integer %q", str)
	}
	f, err := strconv.ParseFloat(str, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("bencode: bad integer %q", str)
	}
	return f, nil
}

func parseStringLengthBytes(lenBuf []byte, strict bool) (int64, error) {
	if strict {
		if err := validateStrictStringLength(lenBuf); err != nil {
			return 0, err
		}
	}
	length, err := strconv.ParseInt(string(lenBuf), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("bencode: invalid string length %q: %w", string(lenBuf), err)
	}
	if length < 0 {
		return 0, fmt.Errorf("bencode: invalid negative string length: %d", length)
	}
	return length, nil
}

func checkStringStartByte(c byte, strict bool) error {
	if strict && (c == '+' || c == '-') {
		return fmt.Errorf("bencode: invalid string length starting with %q: sign not allowed in strict mode", c)
	}
	if c < '0' || c > '9' {
		return fmt.Errorf("bencode: unexpected character %q", c)
	}
	return nil
}

func checkDictKeyStartByte(c byte, strict bool) error {
	if strict && (c == '+' || c == '-') {
		return fmt.Errorf("bencode: invalid string length starting with %q: sign not allowed in strict mode", c)
	}
	if c < '0' || c > '9' {
		return errors.New("bencode: non-string dictionary key")
	}
	return nil
}

func checkStrictDictKeyOrder(key string, lastKey *string, hasLastKey *bool) error {
	if *hasLastKey {
		if key == *lastKey {
			return fmt.Errorf("bencode: duplicate dictionary key %q", key)
		}
		if key < *lastKey {
			return fmt.Errorf("bencode: dictionary keys not in ascending order: %q followed by %q", *lastKey, key)
		}
	}
	*lastKey = key
	*hasLastKey = true
	return nil
}
