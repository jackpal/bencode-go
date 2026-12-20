package bencode

import "bufio"

// A relatively fast unmarshaler.
// Adapted from https://github.com/IncSW/go-bencode/blob/master/unmarshaler.go
// License: MIT (see THIRD_PARTY_NOTICES.md).

func (s *decodeState) decode(data *bufio.Reader) (any, error) {
	return s.unmarshal(data)
}

func (s *decodeState) unmarshal(data *bufio.Reader) (any, error) {
	ch, err := data.ReadByte()
	if err != nil {
		return nil, err
	}
	if err := s.incElement(); err != nil {
		return nil, err
	}
	switch ch {
	case 'i':
		var scratch [maxNumLen]byte
		integerBuffer, err := readNumInto(data, 'e', &scratch)
		if err != nil {
			return nil, err
		}
		kind, i, u, _, err := parseIntBytes(integerBuffer, s.opts.Strict, false)
		if err != nil {
			return nil, err
		}
		if kind == parsedUint64 {
			return u, nil
		}
		return i, nil

	case 'l':
		if err := s.incDepth(); err != nil {
			return nil, err
		}
		defer s.decDepth()

		list := []any{}
		for {
			c, err2 := data.ReadByte()
			if err2 != nil {
				return nil, eofToUnexpected(err2)
			}
			if c == 'e' {
				return list, nil
			}
			if err := data.UnreadByte(); err != nil {
				return nil, err
			}

			value, err := s.unmarshal(data)
			if err != nil {
				return nil, eofToUnexpected(err)
			}

			list = append(list, value)
		}

	case 'd':
		if err := s.incDepth(); err != nil {
			return nil, err
		}
		defer s.decDepth()

		dictionary := map[string]any{}
		var lastKey string
		var hasLastKey bool

		for {
			c, err2 := data.ReadByte()
			if err2 != nil {
				return nil, eofToUnexpected(err2)
			}
			if c == 'e' {
				return dictionary, nil
			}
			if err := s.incElement(); err != nil {
				return nil, err
			}
			if err := checkDictKeyStartByte(c, s.opts.Strict); err != nil {
				return nil, err
			}
			if err := data.UnreadByte(); err != nil {
				return nil, err
			}

			key, err := decodeStringWithState(data, s)
			if err != nil {
				return nil, eofToUnexpected(err)
			}

			if s.opts.Strict {
				if err := checkStrictDictKeyOrder(key, &lastKey, &hasLastKey); err != nil {
					return nil, err
				}
			}

			value, err := s.unmarshal(data)
			if err != nil {
				return nil, eofToUnexpected(err)
			}

			dictionary[key] = value
		}

	default:
		if err := checkStringStartByte(ch, s.opts.Strict); err != nil {
			return nil, err
		}
		if err := data.UnreadByte(); err != nil {
			return nil, err
		}
		return decodeStringWithState(data, s)
	}
}
