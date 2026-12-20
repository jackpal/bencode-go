package bencode

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"
)

// Parser
//
// Implements parsing but not the actions.  Those are
// carried out by the implementation of the builder interface.
// A builder represents the object being created.
// Calling a method like Int64(i) sets that object to i.
// Calling a method like Elem(i) or Key(s) creates a
// new builder for a subpiece of the object (logically,
// a slice element or a map key).
//
// There are two Builders, in other files.
// The decoder builds a generic bencode structures
// in which maps are maps.
// The structBuilder copies data into a possibly
// nested data structure, using the "map keys"
// as struct field names.

// A builder is an interface implemented by clients and passed
// to the bencode parser.  It gives clients full control over the
// eventual representation returned by the parser.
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

// Deprecated: This type is currently unused. It is exposed for backwards
// compatability. The public API that previously used this type,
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

// Read bytes up until delim, return slice without delimiter byte.
func readSlice(r *bufio.Reader, delim byte) (data []byte, err error) {
	if data, err = r.ReadSlice(delim); err != nil {
		return
	}
	lenData := len(data)
	if lenData > 0 {
		data = data[:lenData-1]
	} else {
		err = io.ErrUnexpectedEOF
	}
	return
}

func decodeStringWithState(r *bufio.Reader, state *decodeState) (data string, err error) {
	lenBuf, err := readNumBytes(r, ':')
	if err != nil {
		return "", err
	}
	if state.opts.Strict {
		if err := validateStrictStringLength(lenBuf); err != nil {
			return "", err
		}
	}
	length, err := strconv.ParseInt(string(lenBuf), 10, 64)
	if err != nil {
		return "", fmt.Errorf("bencode: invalid string length %q: %w", string(lenBuf), err)
	}
	if err := state.checkStringLength(length); err != nil {
		return "", err
	}

	// Can we peek that much data out of r?
	if peekBuf, peekErr := r.Peek(int(length)); peekErr == nil {
		data = string(peekBuf)
		_, err = r.Discard(int(length))
		return
	}

	var buf = make([]byte, length)
	if _, err = io.ReadFull(r, buf); err != nil {
		return "", eofToUnexpected(err)
	}
	data = string(buf)
	return
}

func readRawStringBody(r *bufio.Reader, state *decodeState) ([]byte, string, error) {
	lenBuf, err := readNumBytes(r, ':')
	if err != nil {
		return nil, "", err
	}
	if state.opts.Strict {
		if err := validateStrictStringLength(lenBuf); err != nil {
			return nil, "", err
		}
	}
	strLen, err := strconv.ParseInt(string(lenBuf), 10, 64)
	if err != nil {
		return nil, "", fmt.Errorf("bencode: invalid string length %q: %w", string(lenBuf), err)
	}
	if err := state.checkStringLength(strLen); err != nil {
		return nil, "", err
	}
	totalLen := len(lenBuf) + 1 + int(strLen)
	raw := make([]byte, totalLen)
	copy(raw, lenBuf)
	raw[len(lenBuf)] = ':'
	if _, err := io.ReadFull(r, raw[len(lenBuf)+1:]); err != nil {
		return nil, "", eofToUnexpected(err)
	}
	return raw, string(raw[len(lenBuf)+1:]), nil
}

func readRawStringKey(r *bufio.Reader, state *decodeState) ([]byte, string, error) {
	if err := state.incElement(); err != nil {
		return nil, "", err
	}
	c, err := r.ReadByte()
	if err != nil {
		return nil, "", err
	}
	if (c < '0' || c > '9') && !(state.opts.Strict && (c == '+' || c == '-')) {
		return nil, "", errors.New("bencode: non-string dictionary key")
	}
	if err := r.UnreadByte(); err != nil {
		return nil, "", err
	}
	return readRawStringBody(r, state)
}

func readRawValue(r *bufio.Reader, state *decodeState) ([]byte, error) {
	if err := state.incElement(); err != nil {
		return nil, err
	}
	c, err := r.ReadByte()
	if err != nil {
		return nil, err
	}
	switch {
	case c >= '0' && c <= '9':
		if err := r.UnreadByte(); err != nil {
			return nil, err
		}
		raw, _, err := readRawStringBody(r, state)
		return raw, err

	case c == 'i':
		buf, err := readNumBytes(r, 'e')
		if err != nil {
			return nil, err
		}
		if state.opts.Strict {
			if err := validateStrictInteger(buf); err != nil {
				return nil, err
			}
			if _, err := strconv.ParseInt(string(buf), 10, 64); err != nil {
				return nil, fmt.Errorf("bencode: invalid integer %q: %w", string(buf), err)
			}
		} else {
			str := string(buf)
			if _, err := strconv.ParseInt(str, 10, 64); err != nil {
				if _, err := strconv.ParseUint(str, 10, 64); err != nil {
					if _, err := parseLegacyFloat(str); err != nil {
						return nil, err
					}
				}
			}
		}
		raw := make([]byte, 1+len(buf)+1)
		raw[0] = 'i'
		copy(raw[1:], buf)
		raw[len(raw)-1] = 'e'
		return raw, nil

	case c == 'l':
		if err := state.incDepth(); err != nil {
			return nil, err
		}
		defer state.decDepth()

		var raw []byte
		raw = append(raw, 'l')
		for {
			next, err := r.ReadByte()
			if err != nil {
				return nil, eofToUnexpected(err)
			}
			if next == 'e' {
				raw = append(raw, 'e')
				return raw, nil
			}
			if err := r.UnreadByte(); err != nil {
				return nil, err
			}
			elemRaw, err := readRawValue(r, state)
			if err != nil {
				return nil, eofToUnexpected(err)
			}
			raw = append(raw, elemRaw...)
		}

	case c == 'd':
		if err := state.incDepth(); err != nil {
			return nil, err
		}
		defer state.decDepth()

		var raw []byte
		raw = append(raw, 'd')
		var lastKey string
		var hasLastKey bool

		for {
			next, err := r.ReadByte()
			if err != nil {
				return nil, eofToUnexpected(err)
			}
			if next == 'e' {
				raw = append(raw, 'e')
				return raw, nil
			}
			if err := r.UnreadByte(); err != nil {
				return nil, err
			}
			keyRaw, key, err := readRawStringKey(r, state)
			if err != nil {
				return nil, eofToUnexpected(err)
			}
			if state.opts.Strict {
				if hasLastKey {
					if key == lastKey {
						return nil, fmt.Errorf("bencode: duplicate dictionary key %q", key)
					}
					if key < lastKey {
						return nil, fmt.Errorf("bencode: dictionary keys not in ascending order: %q followed by %q", lastKey, key)
					}
				}
				lastKey = key
				hasLastKey = true
			}
			valRaw, err := readRawValue(r, state)
			if err != nil {
				return nil, eofToUnexpected(err)
			}
			raw = append(raw, keyRaw...)
			raw = append(raw, valRaw...)
		}

	default:
		return nil, fmt.Errorf("Unexpected character: '%v'", c)
	}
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
	if err = state.incElement(); err != nil {
		goto exit
	}
	c, err = r.ReadByte()
	if err != nil {
		goto exit
	}
	switch {
	case c >= '0' && c <= '9':
		// String
		err = r.UnreadByte()
		if err != nil {
			goto exit
		}
		var str string
		str, err = decodeStringWithState(r, state)
		if err != nil {
			goto exit
		}
		build.String(str)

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
				if hasLastKey {
					if key == lastKey {
						err = fmt.Errorf("bencode: duplicate dictionary key %q", key)
						goto exit
					}
					if key < lastKey {
						err = fmt.Errorf("bencode: dictionary keys not in ascending order: %q followed by %q", lastKey, key)
						goto exit
					}
				}
				lastKey = key
				hasLastKey = true
			}
			err = parseFromReader(r, build.Key(key), state)
			if err != nil {
				err = eofToUnexpected(err)
				goto exit
			}
		}

	case c == 'i':
		var buf []byte
		buf, err = readNumBytes(r, 'e')
		if err != nil {
			goto exit
		}
		if state.opts.Strict {
			if err = validateStrictInteger(buf); err != nil {
				goto exit
			}
			var i int64
			i, err = strconv.ParseInt(string(buf), 10, 64)
			if err != nil {
				err = fmt.Errorf("bencode: invalid integer %q: %w", string(buf), err)
				goto exit
			}
			build.Int64(i)
		} else {
			str := string(buf)
			var i int64
			var i2 uint64
			if i, err = strconv.ParseInt(str, 10, 64); err == nil {
				build.Int64(i)
			} else if i2, err = strconv.ParseUint(str, 10, 64); err == nil {
				build.Uint64(i2)
			} else if f, ferr := parseLegacyFloat(str); ferr == nil {
				err = nil
				build.Float64(f)
			} else {
				err = ferr
				goto exit
			}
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
				err = eofToUnexpected(err)
				goto exit
			}
			n++
		}
	default:
		err = fmt.Errorf("Unexpected character: '%v'", c)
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
	// Check to see if the reader already fulfills the bufio.Reader interface.
	// Wrap it in a bufio.Reader if it doesn't.
	r, ok := reader.(*bufio.Reader)
	if !ok {
		r = newBufioReader(reader)
		defer putBufioReader(r)
	}

	return parseFromReader(r, builder, state)
}

func parseLegacyFloat(str string) (float64, error) {
	if strings.ContainsRune(str, '_') {
		return 0, fmt.Errorf("bencode: bad integer %q", str)
	}
	f, err := strconv.ParseFloat(str, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("bencode: bad integer %q", str)
	}
	return f, nil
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
