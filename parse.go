package bencode

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"sync"
)

// Parser
//
// Implements bencode parsing for the builder interface used by Unmarshal
// (structBuilder) and raw byte capture (RawMessage). Generic Decode uses
// incswparse.go while sharing the same length, number, and limit helpers.

// A builder is an internal interface passed to the bencode parser to
// construct the Go target representation.
type builder interface {
	// Set value
	Int64(i int64)
	Uint64(i uint64)
	Float64(f float64)
	String(s string)
	Array()
	Map()

	// Create sub-Builders
	Elem(i int) builder
	Key(s string) builder

	// Flush changes to parent builder if necessary.
	Flush()
}

type rawBuilder interface {
	wantsRaw() bool
	Raw(data []byte)
}

// Reader was the legacy input interface required by Unmarshal.
//
// Deprecated: This type is currently unused. It is exposed for backwards
// compatibility. The public API that previously used this type,
//
//	Unmarshal(r Reader, val any) (err error)
//
// is now
//
//	Unmarshal(r io.Reader, val any) (err error)
//
// Which is compatible, since any Reader is also an io.Reader.
// Clients should drop their use of this type. It may be removed in the future.
type Reader interface {
	io.Reader
	io.ByteScanner
}

func isDiscardBuilder(b builder) bool {
	sb, ok := b.(*structBuilder)
	return ok && (sb == nil || sb.hasErr())
}

func parseStringLengthInto(r *bufio.Reader, state *decodeState, scratch *[maxNumLen]byte) ([]byte, int64, error) {
	lenBuf, err := readNumInto(r, ':', scratch)
	if err != nil {
		return nil, 0, err
	}
	length, err := parseStringLengthBytes(lenBuf, state.opts.Strict)
	if err != nil {
		return nil, 0, err
	}
	if err := state.checkStringLength(length); err != nil {
		return nil, 0, err
	}
	return lenBuf, length, nil
}

func decodeStringWithState(r *bufio.Reader, state *decodeState) (string, error) {
	var scratch [maxNumLen]byte
	_, length, err := parseStringLengthInto(r, state, &scratch)
	if err != nil {
		return "", err
	}
	if length == 0 {
		return "", nil
	}

	// Fast path when all bytes are already buffered (avoids fill() and preserves any pending reader error).
	if int64(r.Buffered()) >= length {
		peekBuf, err := r.Peek(int(length))
		if err != nil {
			return "", eofToUnexpected(err)
		}
		str := string(peekBuf)
		if _, err := r.Discard(int(length)); err != nil {
			return "", eofToUnexpected(err)
		}
		return str, nil
	}

	if length <= initialStringChunkSize {
		buf := make([]byte, int(length))
		if _, err := io.ReadFull(r, buf); err != nil {
			return "", eofToUnexpected(err)
		}
		return string(buf), nil
	}

	var buf bytes.Buffer
	if _, err := io.CopyN(&buf, r, length); err != nil {
		return "", eofToUnexpected(err)
	}
	return buf.String(), nil
}

func discardStringWithState(r *bufio.Reader, state *decodeState) error {
	var scratch [maxNumLen]byte
	_, length, err := parseStringLengthInto(r, state, &scratch)
	if err != nil {
		return err
	}
	if length == 0 {
		return nil
	}
	if _, err := io.CopyN(io.Discard, r, length); err != nil {
		return eofToUnexpected(err)
	}
	return nil
}

func appendRawStringBody(r *bufio.Reader, state *decodeState, dst *bytes.Buffer, needKey bool) (string, error) {
	var scratch [maxNumLen]byte
	lenBuf, strLen, err := parseStringLengthInto(r, state, &scratch)
	if err != nil {
		return "", err
	}
	dst.Write(lenBuf)
	dst.WriteByte(':')
	bodyStart := dst.Len()
	if strLen > 0 {
		if _, err := io.CopyN(dst, r, strLen); err != nil {
			return "", eofToUnexpected(err)
		}
	}
	if needKey {
		return string(dst.Bytes()[bodyStart:]), nil
	}
	return "", nil
}

func appendRawStringKey(r *bufio.Reader, firstByte byte, state *decodeState, dst *bytes.Buffer) (string, error) {
	if err := state.incElement(); err != nil {
		return "", err
	}
	if err := checkDictKeyStartByte(firstByte, state.opts.Strict); err != nil {
		return "", err
	}
	if err := r.UnreadByte(); err != nil {
		return "", err
	}
	return appendRawStringBody(r, state, dst, state.opts.Strict)
}

func appendRawValue(r *bufio.Reader, state *decodeState, dst *bytes.Buffer) error {
	c, err := r.ReadByte()
	if err != nil {
		return err
	}
	if err := state.incElement(); err != nil {
		return err
	}
	switch {
	case c == 'i':
		var scratch [maxNumLen]byte
		buf, err := readNumInto(r, 'e', &scratch)
		if err != nil {
			return err
		}
		if _, _, _, _, err := parseIntBytes(buf, state.opts.Strict, true); err != nil {
			return err
		}
		dst.WriteByte('i')
		dst.Write(buf)
		dst.WriteByte('e')
		return nil

	case c == 'l':
		if err := state.incDepth(); err != nil {
			return err
		}
		defer state.decDepth()

		dst.WriteByte('l')
		for {
			next, err := r.ReadByte()
			if err != nil {
				return eofToUnexpected(err)
			}
			if next == 'e' {
				dst.WriteByte('e')
				return nil
			}
			if err := r.UnreadByte(); err != nil {
				return err
			}
			if err := appendRawValue(r, state, dst); err != nil {
				return eofToUnexpected(err)
			}
		}

	case c == 'd':
		if err := state.incDepth(); err != nil {
			return err
		}
		defer state.decDepth()

		dst.WriteByte('d')
		var lastKey string
		var hasLastKey bool

		for {
			next, err := r.ReadByte()
			if err != nil {
				return eofToUnexpected(err)
			}
			if next == 'e' {
				dst.WriteByte('e')
				return nil
			}
			key, err := appendRawStringKey(r, next, state, dst)
			if err != nil {
				return eofToUnexpected(err)
			}
			if state.opts.Strict {
				if err := checkStrictDictKeyOrder(key, &lastKey, &hasLastKey); err != nil {
					return err
				}
			}
			if err := appendRawValue(r, state, dst); err != nil {
				return eofToUnexpected(err)
			}
		}

	default:
		if err := checkStringStartByte(c, state.opts.Strict); err != nil {
			return err
		}
		if err := r.UnreadByte(); err != nil {
			return err
		}
		_, err := appendRawStringBody(r, state, dst, false)
		return err
	}
}

func readRawValue(r *bufio.Reader, state *decodeState) ([]byte, error) {
	var buf bytes.Buffer
	if err := appendRawValue(r, state, &buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// validateRawMessage iteratively verifies that raw contains exactly one valid,
// non-empty bencode value (in non-strict mode, preserving legacy RawMessage
// payloads such as BitTorrent info dictionaries) without recursion or copying.
func validateRawMessage(raw []byte) error {
	if len(raw) == 0 {
		return errors.New("bencode: cannot marshal empty RawMessage")
	}

	// Container stack entries:
	//   'l' = inside list (expecting value or 'e')
	//   'k' = inside dict expecting key or 'e'
	//   'v' = inside dict expecting value (cannot be 'e')
	var stack []byte
	pos := 0

	for {
		if len(stack) > 0 {
			top := stack[len(stack)-1]
			if pos >= len(raw) {
				return fmt.Errorf("bencode: invalid RawMessage: %w", io.ErrUnexpectedEOF)
			}
			if raw[pos] == 'e' {
				if top == 'v' {
					return fmt.Errorf("bencode: invalid RawMessage: unexpected character %q", raw[pos])
				}
				pos++
				stack = stack[:len(stack)-1]
				if len(stack) == 0 {
					break
				}
				if stack[len(stack)-1] == 'v' {
					stack[len(stack)-1] = 'k'
				}
				continue
			}
		}

		if pos >= len(raw) {
			return fmt.Errorf("bencode: invalid RawMessage: %w", io.ErrUnexpectedEOF)
		}
		expectKey := len(stack) > 0 && stack[len(stack)-1] == 'k'
		c := raw[pos]
		if expectKey {
			if err := checkDictKeyStartByte(c, false); err != nil {
				return fmt.Errorf("bencode: invalid RawMessage: %w", err)
			}
		}

		switch {
		case c >= '0' && c <= '9':
			window := raw[pos:min(len(raw), pos+maxNumLen+1)]
			colon := bytes.IndexByte(window, ':')
			if colon < 0 {
				if len(raw)-pos > maxNumLen {
					return fmt.Errorf("bencode: invalid RawMessage: number representation exceeds max length limit of %d bytes", maxNumLen)
				}
				return fmt.Errorf("bencode: invalid RawMessage: %w", io.ErrUnexpectedEOF)
			}
			strLen, err := parseStringLengthBytes(raw[pos:pos+colon], false)
			if err != nil {
				return fmt.Errorf("bencode: invalid RawMessage: %w", err)
			}
			pos += colon + 1
			if strLen > int64(len(raw)-pos) {
				return fmt.Errorf("bencode: invalid RawMessage: %w", io.ErrUnexpectedEOF)
			}
			pos += int(strLen)

		case c == 'i':
			pos++
			window := raw[pos:min(len(raw), pos+maxNumLen+1)]
			end := bytes.IndexByte(window, 'e')
			if end < 0 {
				if len(raw)-pos > maxNumLen {
					return fmt.Errorf("bencode: invalid RawMessage: number representation exceeds max length limit of %d bytes", maxNumLen)
				}
				return fmt.Errorf("bencode: invalid RawMessage: %w", io.ErrUnexpectedEOF)
			}
			if _, _, _, _, err := parseIntBytes(raw[pos:pos+end], false, true); err != nil {
				return fmt.Errorf("bencode: invalid RawMessage: %w", err)
			}
			pos += end + 1

		case c == 'l':
			pos++
			stack = append(stack, 'l')
			continue

		case c == 'd':
			pos++
			stack = append(stack, 'k')
			continue

		default:
			return fmt.Errorf("bencode: invalid RawMessage: unexpected character %q", c)
		}

		if len(stack) == 0 {
			break
		}
		if stack[len(stack)-1] == 'k' {
			stack[len(stack)-1] = 'v'
		} else if stack[len(stack)-1] == 'v' {
			stack[len(stack)-1] = 'k'
		}
	}

	if pos != len(raw) {
		return errors.New("bencode: trailing data in RawMessage")
	}
	return nil
}

func parseFromReader(r *bufio.Reader, build builder, state *decodeState) (err error) {
	if rb, ok := build.(rawBuilder); ok && rb.wantsRaw() {
		raw, err := readRawValue(r, state)
		if err != nil {
			return err
		}
		rb.Raw(raw)
		build.Flush()
		return nil
	}

	var c byte
	c, err = r.ReadByte()
	if err != nil {
		goto exit
	}
	if err = state.incElement(); err != nil {
		goto exit
	}
	switch {
	case c == 'd':
		// dictionary
		if err = state.incDepth(); err != nil {
			goto exit
		}
		defer state.decDepth()

		build.Map()
		var lastKey string
		var hasLastKey bool
		for {
			c, err = r.ReadByte()
			if err != nil {
				err = eofToUnexpected(err)
				goto exit
			}
			if c == 'e' {
				break
			}
			if err = state.incElement(); err != nil {
				goto exit
			}
			if err = checkDictKeyStartByte(c, state.opts.Strict); err != nil {
				goto exit
			}
			err = r.UnreadByte()
			if err != nil {
				goto exit
			}
			var key string
			key, err = decodeStringWithState(r, state)
			if err != nil {
				err = eofToUnexpected(err)
				goto exit
			}
			if state.opts.Strict {
				if err = checkStrictDictKeyOrder(key, &lastKey, &hasLastKey); err != nil {
					goto exit
				}
			}
			err = parseFromReader(r, build.Key(key), state)
			if err != nil {
				err = eofToUnexpected(err)
				goto exit
			}
		}

	case c == 'i':
		var scratch [maxNumLen]byte
		var buf []byte
		buf, err = readNumInto(r, 'e', &scratch)
		if err != nil {
			goto exit
		}
		var kind parsedIntKind
		var i int64
		var u uint64
		var f float64
		kind, i, u, f, err = parseIntBytes(buf, state.opts.Strict, true)
		if err != nil {
			goto exit
		}
		switch kind {
		case parsedInt64:
			build.Int64(i)
		case parsedUint64:
			build.Uint64(u)
		case parsedFloat64:
			build.Float64(f)
		}

	case c == 'l':
		// array
		if err = state.incDepth(); err != nil {
			goto exit
		}
		defer state.decDepth()

		build.Array()
		n := 0
		for {
			c, err = r.ReadByte()
			if err != nil {
				err = eofToUnexpected(err)
				goto exit
			}
			if c == 'e' {
				break
			}
			err = r.UnreadByte()
			if err != nil {
				goto exit
			}
			err = parseFromReader(r, build.Elem(n), state)
			if err != nil {
				if sb, ok := build.(*structBuilder); ok {
					sb.truncateSlice(n)
				}
				err = eofToUnexpected(err)
				goto exit
			}
			n++
		}

	default:
		if err = checkStringStartByte(c, state.opts.Strict); err != nil {
			goto exit
		}
		err = r.UnreadByte()
		if err != nil {
			goto exit
		}
		if isDiscardBuilder(build) {
			err = discardStringWithState(r, state)
			goto exit
		}
		var str string
		str, err = decodeStringWithState(r, state)
		if err != nil {
			goto exit
		}
		build.String(str)
	}
exit:
	if err == nil {
		build.Flush()
	}
	return
}

// Parse parses the bencode stream and makes calls to
// the builder to construct a parsed representation.
func parse(reader io.Reader, builder builder, state *decodeState) (err error) {
	// Reuse reader if it is already a *bufio.Reader; wrap it otherwise.
	r, ok := reader.(*bufio.Reader)
	if !ok {
		r = newBufioReader(reader)
		defer putBufioReader(r)
	}

	return parseFromReader(r, builder, state)
}

func eofToUnexpected(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

var bufioReaderPool sync.Pool

func newBufioReader(r io.Reader) *bufio.Reader {
	if v := bufioReaderPool.Get(); v != nil {
		br := v.(*bufio.Reader)
		br.Reset(r)
		return br
	}
	return bufio.NewReader(r)
}

func putBufioReader(br *bufio.Reader) {
	br.Reset(nil)
	bufioReaderPool.Put(br)
}
