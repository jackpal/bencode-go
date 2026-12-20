// Copyright 2009 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Marshalling and unmarshalling of
// bit torrent bencode data into Go structs using reflection.
//
// Based upon the standard Go language JSON package.

package bencode

import (
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"sort"
	"strings"
	"unicode/utf8"
)

type structBuilder struct {
	val reflect.Value

	// if map_ != nil, Flush writes mapVal to map_[key] when wrote is true.
	map_   reflect.Value
	key    reflect.Value
	mapVal reflect.Value

	// if iface.IsValid(), Flush writes val into iface (used when decoding
	// lists or dicts into an empty interface).
	iface reflect.Value

	// wrote records whether a compatible value was written to val so Flush
	// skips committing untouched zero entries into maps on type mismatches.
	wrote bool

	// errp is shared by a builder and all of its sub-builders. The first
	// error recorded (e.g. an integer or float that does not fit its
	// destination) is returned by Unmarshal.
	errp *error
}

func (b *structBuilder) setErr(err error) {
	if b != nil && b.errp != nil && *b.errp == nil {
		*b.errp = err
	}
}

func (b *structBuilder) hasErr() bool {
	return b != nil && b.errp != nil && *b.errp != nil
}

var nobuilder *structBuilder

var rawMessageType = reflect.TypeOf(RawMessage(nil))

func (b *structBuilder) wantsRaw() bool {
	if b == nil || b.hasErr() || !b.val.IsValid() {
		return false
	}
	return elemType(b.val.Type()) == rawMessageType
}

func (b *structBuilder) Raw(data []byte) {
	if b == nil || b.hasErr() || !b.val.IsValid() {
		return
	}
	rawVal := reflect.ValueOf(RawMessage(data))

	v := b.val
	if v.Kind() == reflect.Ptr {
		v = b.derefVal()
	}
	if v.IsValid() && v.CanSet() {
		v.Set(rawVal)
		b.wrote = true
	}
}

func isfloat(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Float32, reflect.Float64:
		return true
	}
	return false
}

// elemType follows pointer types to the underlying non-pointer type.
// It returns nil for cyclic pointer types (e.g. type P *P).
func elemType(t reflect.Type) reflect.Type {
	slow, fast := t, t
	for fast != nil && fast.Kind() == reflect.Ptr {
		fast = fast.Elem()
		if fast == nil || fast.Kind() != reflect.Ptr {
			return fast
		}
		fast = fast.Elem()
		slow = slow.Elem()
		if fast == slow {
			return nil
		}
	}
	return fast
}

func isByteSliceType(t reflect.Type) bool {
	return t != nil && t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8
}

func isEmptyInterface(t reflect.Type) bool {
	return t != nil && t.Kind() == reflect.Interface && t.NumMethod() == 0
}

func acceptsNumericType(t reflect.Type) bool {
	if t == nil {
		return false
	}
	switch t.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		return true
	case reflect.Interface:
		return t.NumMethod() == 0
	}
	return false
}

func acceptsStringType(t reflect.Type) bool {
	if t == nil {
		return false
	}
	return t.Kind() == reflect.String || isEmptyInterface(t) || isByteSliceType(t)
}

func (b *structBuilder) derefVal() reflect.Value {
	v := b.val
	if !v.IsValid() || elemType(v.Type()) == nil {
		return reflect.Value{}
	}
	for v.Kind() == reflect.Ptr {
		if v.IsNil() {
			if !v.CanSet() {
				return reflect.Value{}
			}
			v.Set(reflect.New(v.Type().Elem()))
		}
		v = v.Elem()
	}
	return v
}

func checkIntOverflow(t reflect.Type, i int64) error {
	switch t.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if reflect.Zero(t).OverflowInt(i) {
			return fmt.Errorf("bencode: integer %d overflows %s", i, t)
		}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		if i < 0 || reflect.Zero(t).OverflowUint(uint64(i)) {
			return fmt.Errorf("bencode: integer %d overflows %s", i, t)
		}
	case reflect.Float32, reflect.Float64:
		f := float64(i)
		if reflect.Zero(t).OverflowFloat(f) {
			return fmt.Errorf("bencode: float %g overflows %s", f, t)
		}
	}
	return nil
}

func checkUintOverflow(t reflect.Type, i uint64) error {
	switch t.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if i > math.MaxInt64 || reflect.Zero(t).OverflowInt(int64(i)) {
			return fmt.Errorf("bencode: integer %d overflows %s", i, t)
		}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		if reflect.Zero(t).OverflowUint(i) {
			return fmt.Errorf("bencode: integer %d overflows %s", i, t)
		}
	case reflect.Float32, reflect.Float64:
		f := float64(i)
		if reflect.Zero(t).OverflowFloat(f) {
			return fmt.Errorf("bencode: float %g overflows %s", f, t)
		}
	}
	return nil
}

func checkFloatOverflow(t reflect.Type, f float64) error {
	switch t.Kind() {
	case reflect.Float32, reflect.Float64:
		if math.IsNaN(f) || math.IsInf(f, 0) || reflect.Zero(t).OverflowFloat(f) {
			return fmt.Errorf("bencode: float %g overflows %s", f, t)
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if math.IsNaN(f) || math.IsInf(f, 0) || f >= math.Exp2(63) || f < -math.Exp2(63) {
			return fmt.Errorf("bencode: float %g overflows %s", f, t)
		}
		return checkIntOverflow(t, int64(f))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f >= math.Exp2(64) {
			return fmt.Errorf("bencode: float %g overflows %s", f, t)
		}
		return checkUintOverflow(t, uint64(f))
	}
	return nil
}

func (b *structBuilder) setfloat(v reflect.Value, f float64) {
	switch v.Kind() {
	case reflect.Float32, reflect.Float64:
		if math.IsNaN(f) || math.IsInf(f, 0) || v.OverflowFloat(f) {
			b.setErr(fmt.Errorf("bencode: float %g overflows %s", f, v.Type()))
			return
		}
		v.SetFloat(f)
		b.wrote = true
	}
}

func (b *structBuilder) setint(val reflect.Value, i int64) {
	switch v := val; v.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if v.OverflowInt(i) {
			b.setErr(fmt.Errorf("bencode: integer %d overflows %s", i, v.Type()))
			return
		}
		v.SetInt(i)
		b.wrote = true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		if i < 0 || v.OverflowUint(uint64(i)) {
			b.setErr(fmt.Errorf("bencode: integer %d overflows %s", i, v.Type()))
			return
		}
		v.SetUint(uint64(i))
		b.wrote = true
	case reflect.Interface:
		if v.Type().NumMethod() == 0 {
			v.Set(reflect.ValueOf(i))
			b.wrote = true
		}
	default:
		// Ignore mismatched types gracefully without panicking.
	}
}

func (b *structBuilder) setuint(val reflect.Value, i uint64) {
	switch v := val; v.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if i > math.MaxInt64 || v.OverflowInt(int64(i)) {
			b.setErr(fmt.Errorf("bencode: integer %d overflows %s", i, v.Type()))
			return
		}
		v.SetInt(int64(i))
		b.wrote = true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		if v.OverflowUint(i) {
			b.setErr(fmt.Errorf("bencode: integer %d overflows %s", i, v.Type()))
			return
		}
		v.SetUint(i)
		b.wrote = true
	case reflect.Interface:
		if v.Type().NumMethod() == 0 {
			v.Set(reflect.ValueOf(i))
			b.wrote = true
		}
	default:
		// Ignore mismatched types gracefully without panicking.
	}
}

// If updating b.val is not enough to update the original,
// copy a changed b.val out to the original.
func (b *structBuilder) Flush() {
	if b == nil || !b.wrote || (b.errp != nil && *b.errp != nil) {
		return
	}
	if b.iface.IsValid() {
		b.iface.Set(b.val)
	}
	if b.map_.IsValid() {
		b.map_.SetMapIndex(b.key, b.mapVal)
	}
}

func (b *structBuilder) Int64(i int64) {
	if b == nil || b.hasErr() || !b.val.IsValid() {
		return
	}
	et := elemType(b.val.Type())
	if !acceptsNumericType(et) {
		return
	}
	if err := checkIntOverflow(et, i); err != nil {
		b.setErr(err)
		return
	}
	v := b.derefVal()
	if !v.IsValid() || !v.CanSet() {
		return
	}
	if isfloat(v) {
		b.setfloat(v, float64(i))
	} else {
		b.setint(v, i)
	}
}

func (b *structBuilder) Uint64(i uint64) {
	if b == nil || b.hasErr() || !b.val.IsValid() {
		return
	}
	et := elemType(b.val.Type())
	if !acceptsNumericType(et) {
		return
	}
	if err := checkUintOverflow(et, i); err != nil {
		b.setErr(err)
		return
	}
	v := b.derefVal()
	if !v.IsValid() || !v.CanSet() {
		return
	}
	if isfloat(v) {
		b.setfloat(v, float64(i))
	} else {
		b.setuint(v, i)
	}
}

func (b *structBuilder) Float64(f float64) {
	if b == nil || b.hasErr() || !b.val.IsValid() {
		return
	}
	et := elemType(b.val.Type())
	if !acceptsNumericType(et) {
		return
	}
	if err := checkFloatOverflow(et, f); err != nil {
		b.setErr(err)
		return
	}
	v := b.derefVal()
	if !v.IsValid() || !v.CanSet() {
		return
	}
	switch v.Kind() {
	case reflect.Float32, reflect.Float64:
		b.setfloat(v, f)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		b.setint(v, int64(f))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		b.setuint(v, uint64(f))
	case reflect.Interface:
		if v.Type().NumMethod() == 0 {
			v.Set(reflect.ValueOf(f))
			b.wrote = true
		}
	}
}

func (b *structBuilder) String(s string) {
	if b == nil || b.hasErr() || !b.val.IsValid() {
		return
	}
	if !acceptsStringType(elemType(b.val.Type())) {
		return
	}
	v := b.derefVal()
	if !v.IsValid() || !v.CanSet() {
		return
	}
	switch {
	case v.Kind() == reflect.String:
		v.SetString(s)
		b.wrote = true
	case isByteSliceType(v.Type()):
		bs := reflect.MakeSlice(v.Type(), len(s), len(s))
		reflect.Copy(bs, reflect.ValueOf(s))
		v.Set(bs)
		b.wrote = true
	case v.Kind() == reflect.Interface:
		if v.Type().NumMethod() == 0 {
			v.Set(reflect.ValueOf(s))
			b.wrote = true
		}
	}
}

var (
	anySliceType = reflect.TypeOf([]any(nil))
	anyMapType   = reflect.TypeOf(map[string]any(nil))
)

func (b *structBuilder) Array() {
	if b == nil || b.hasErr() || !b.val.IsValid() {
		return
	}
	et := elemType(b.val.Type())
	if et == nil {
		return
	}
	if isEmptyInterface(et) {
		v := b.derefVal()
		if !v.IsValid() || !v.CanSet() {
			return
		}
		s := reflect.New(anySliceType).Elem()
		s.Set(reflect.MakeSlice(anySliceType, 0, 0))
		b.iface = v
		b.val = s
		b.wrote = true
		return
	}
	if et.Kind() != reflect.Slice && et.Kind() != reflect.Array {
		return
	}
	v := b.derefVal()
	if !v.IsValid() {
		return
	}
	switch v.Kind() {
	case reflect.Slice:
		if v.CanSet() {
			if v.IsNil() {
				v.Set(reflect.MakeSlice(v.Type(), 0, 0))
			} else {
				v.Clear()
				v.SetLen(0)
			}
		}
	case reflect.Array:
		if v.CanSet() {
			v.SetZero()
		}
	}
	b.wrote = true
}

func (b *structBuilder) truncateSlice(n int) {
	if b == nil || !b.val.IsValid() || n < 0 {
		return
	}
	et := elemType(b.val.Type())
	if et == nil || et.Kind() != reflect.Slice {
		return
	}
	v := b.derefVal()
	if v.IsValid() && v.Kind() == reflect.Slice && v.CanSet() && v.Len() > n {
		v.Slice(n, v.Len()).Clear()
		v.SetLen(n)
	}
}

func (b *structBuilder) Elem(i int) builder {
	if b == nil || b.hasErr() || i < 0 || !b.val.IsValid() {
		return nobuilder
	}
	et := elemType(b.val.Type())
	if et == nil || (et.Kind() != reflect.Array && et.Kind() != reflect.Slice) {
		return nobuilder
	}
	v := b.derefVal()
	switch v.Kind() {
	case reflect.Array:
		if i < v.Len() {
			return &structBuilder{val: v.Index(i), errp: b.errp}
		}
	case reflect.Slice:
		if i >= v.Cap() {
			n := v.Cap()
			if n < 8 {
				n = 8
			}
			for n <= i {
				if n > (math.MaxInt / 2) {
					n = i + 1
					break
				}
				n *= 2
			}
			nv := reflect.MakeSlice(v.Type(), v.Len(), n)
			reflect.Copy(nv, v)
			v.Set(nv)
		}
		if v.Len() <= i && i < v.Cap() {
			oldLen := v.Len()
			v.SetLen(i + 1)
			for j := oldLen; j <= i; j++ {
				v.Index(j).SetZero()
			}
		}
		if i < v.Len() {
			return &structBuilder{val: v.Index(i), errp: b.errp}
		}
	}
	return nobuilder
}

func (b *structBuilder) Map() {
	if b == nil || b.hasErr() || !b.val.IsValid() {
		return
	}
	et := elemType(b.val.Type())
	if et == nil {
		return
	}
	if isEmptyInterface(et) {
		v := b.derefVal()
		if !v.IsValid() || !v.CanSet() {
			return
		}
		m := reflect.MakeMap(anyMapType)
		b.iface = v
		b.val = m
		b.wrote = true
		return
	}
	if et.Kind() != reflect.Struct && (et.Kind() != reflect.Map || et.Key().Kind() != reflect.String) {
		return
	}
	v := b.derefVal()
	if !v.IsValid() {
		return
	}
	if v.Kind() == reflect.Map && v.IsNil() && v.CanSet() {
		v.Set(reflect.MakeMap(v.Type()))
	}
	b.wrote = true
}

func (b *structBuilder) Key(k string) builder {
	if b == nil || b.hasErr() || !b.val.IsValid() {
		return nobuilder
	}
	et := elemType(b.val.Type())
	if et == nil || (et.Kind() != reflect.Struct && (et.Kind() != reflect.Map || et.Key().Kind() != reflect.String)) {
		return nobuilder
	}
	v := b.derefVal()
	if !v.IsValid() {
		return nobuilder
	}
	switch v.Kind() {
	case reflect.Struct:
		t := v.Type()
		// Pass 1: exact byte match on effective key (preserves case-sensitive and raw byte tags).
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			if field.PkgPath != "" {
				continue
			}
			key, skip := bencodeKey(field, nil)
			if skip {
				continue
			}
			if key == k {
				return &structBuilder{val: v.Field(i), errp: b.errp}
			}
		}
		// Pass 2: UTF-8 case-insensitive fallback on effective key only (matching encoding/json).
		if utf8.ValidString(k) {
			for i := 0; i < t.NumField(); i++ {
				field := t.Field(i)
				if field.PkgPath != "" {
					continue
				}
				key, skip := bencodeKey(field, nil)
				if skip || !utf8.ValidString(key) {
					continue
				}
				if strings.EqualFold(key, k) {
					return &structBuilder{val: v.Field(i), errp: b.errp}
				}
			}
		}
	case reflect.Map:
		t := v.Type()
		key := reflect.ValueOf(k).Convert(t.Key())
		val := reflect.New(t.Elem()).Elem()
		if elem := v.MapIndex(key); elem.IsValid() && t.Elem().Kind() != reflect.Slice {
			val.Set(elem)
		}
		return &structBuilder{val: val, map_: v, key: key, mapVal: val, errp: b.errp}
	}
	return nobuilder
}

func unmarshalValueWithState(r io.Reader, v reflect.Value, state *decodeState) (err error) {
	var buildErr error
	b := &structBuilder{val: v, errp: &buildErr}

	err = parse(r, b, state)
	if err == nil {
		err = buildErr
	}
	return
}

// MarshalError is returned by Marshal when attempting to encode a Go value
// whose type has no bencode representation.
type MarshalError struct {
	T reflect.Type
}

func (e *MarshalError) Error() string {
	return "bencode cannot encode value of type " + e.T.String()
}

func writeArrayOrSlice(w io.Writer, val reflect.Value) (err error) {
	_, err = fmt.Fprint(w, "l")
	if err != nil {
		return
	}
	for i := 0; i < val.Len(); i++ {
		if err := writeValue(w, val.Index(i)); err != nil {
			return err
		}
	}

	_, err = fmt.Fprint(w, "e")
	if err != nil {
		return
	}
	return nil
}

type stringValue struct {
	key       string
	value     reflect.Value
	omitEmpty bool
}

type stringValueArray []stringValue

// Satisfy sort.Interface

func (a stringValueArray) Len() int { return len(a) }

func (a stringValueArray) Less(i, j int) bool { return a[i].key < a[j].key }

func (a stringValueArray) Swap(i, j int) { a[i], a[j] = a[j], a[i] }

func writeSortedSVList(w io.Writer, svList stringValueArray) (err error) {
	for _, sv := range svList {
		if sv.isValueNil() {
			continue // Skip null values
		}
		s := sv.key
		_, err = fmt.Fprintf(w, "%d:%s", len(s), s)
		if err != nil {
			return
		}

		if err = writeValue(w, sv.value); err != nil {
			return
		}
	}
	return
}

func writeSVList(w io.Writer, svList stringValueArray) (err error) {
	sort.Sort(svList)
	return writeSortedSVList(w, svList)
}

func writeMap(w io.Writer, val reflect.Value) (err error) {
	key := val.Type().Key()
	if key.Kind() != reflect.String {
		return &MarshalError{val.Type()}
	}
	_, err = fmt.Fprint(w, "d")
	if err != nil {
		return
	}

	keys := val.MapKeys()

	// Sort keys

	svList := make(stringValueArray, len(keys))
	for i, key := range keys {
		svList[i].key = key.String()
		svList[i].value = val.MapIndex(key)
	}

	err = writeSVList(w, svList)
	if err != nil {
		return
	}

	_, err = fmt.Fprint(w, "e")
	if err != nil {
		return
	}
	return
}

func bencodeKey(field reflect.StructField, sv *stringValue) (key string, skip bool) {
	key = field.Name
	tag := field.Tag
	if len(tag) > 0 {
		// Backwards compatibility:
		// If there's a bencode key/value entry in the tag, use it.
		bencodeTag := tag.Get("bencode")
		if bencodeTag == "-" {
			return "", true
		}
		var tagOpt tagOptions
		key, tagOpt = parseTag(bencodeTag)
		if len(key) == 0 {
			if len(bencodeTag) == 0 && !strings.Contains(string(tag), ":") {
				// If there is no ":" in the tag, assume it is an old-style tag.
				key = string(tag)
			} else {
				key = field.Name
			}
		}
		if sv != nil && tagOpt.Contains("omitempty") {
			sv.omitEmpty = true
		}
	}
	if sv != nil {
		sv.key = key
	}
	return key, false
}

// tagOptions is the string following a comma in a struct field's "bencode"
// tag, or the empty string. It does not include the leading comma.
type tagOptions string

// parseTag splits a struct field's bencode tag into its name and
// comma-separated options.
func parseTag(tag string) (string, tagOptions) {
	if idx := strings.Index(tag, ","); idx != -1 {
		return tag[:idx], tagOptions(tag[idx+1:])
	}
	return tag, tagOptions("")
}

// Contains reports whether a comma-separated list of options
// contains a particular substr flag. substr must be surrounded by a
// string boundary or commas.
func (o tagOptions) Contains(optionName string) bool {
	if len(o) == 0 {
		return false
	}
	s := string(o)
	for s != "" {
		var next string
		i := strings.Index(s, ",")
		if i >= 0 {
			s, next = s[:i], s[i+1:]
		}
		if s == optionName {
			return true
		}
		s = next
	}
	return false
}

func writeStruct(w io.Writer, val reflect.Value) (err error) {
	typ := val.Type()

	numFields := val.NumField()
	svList := make(stringValueArray, 0, numFields)

	for i := 0; i < numFields; i++ {
		field := typ.Field(i)
		if field.PkgPath != "" {
			continue // ignore unexported fields
		}
		var sv stringValue
		// The tag `bencode:"-"` ignores this field (`bencode:"-,"` names key "-").
		// See https://pkg.go.dev/encoding/json#Marshal
		if _, skip := bencodeKey(field, &sv); skip {
			continue
		}
		sv.value = val.Field(i)
		if sv.isValueNil() {
			continue
		}
		svList = append(svList, sv)
	}

	sort.Sort(svList)
	for i := 1; i < len(svList); i++ {
		if svList[i].key == svList[i-1].key {
			return fmt.Errorf("bencode: duplicate struct dictionary key %q", svList[i].key)
		}
	}

	_, err = fmt.Fprint(w, "d")
	if err != nil {
		return
	}

	err = writeSortedSVList(w, svList)
	if err != nil {
		return
	}

	_, err = fmt.Fprint(w, "e")
	if err != nil {
		return
	}
	return
}

func writeRawMessage(w io.Writer, raw []byte) error {
	if err := validateRawMessage(raw); err != nil {
		return err
	}
	_, err := w.Write(raw)
	return err
}

func writeValue(w io.Writer, val reflect.Value) (err error) {
	if !val.IsValid() {
		err = errors.New("Can't write null value")
		return
	}

	if val.Type() == rawMessageType {
		return writeRawMessage(w, val.Bytes())
	}
	if val.Kind() == reflect.Ptr && !val.IsNil() && val.Type().Elem() == rawMessageType {
		return writeRawMessage(w, val.Elem().Bytes())
	}

	switch v := val; v.Kind() {
	case reflect.String:
		s := v.String()
		_, err = fmt.Fprintf(w, "%d:%s", len(s), s)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		_, err = fmt.Fprintf(w, "i%de", v.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		_, err = fmt.Fprintf(w, "i%de", v.Uint())
	case reflect.Array:
		err = writeArrayOrSlice(w, v)
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			// special case as byte-string
			b := v.Bytes()
			if _, err = fmt.Fprintf(w, "%d:", len(b)); err == nil {
				_, err = w.Write(b)
			}
		} else {
			err = writeArrayOrSlice(w, v)
		}
	case reflect.Map:
		err = writeMap(w, v)
	case reflect.Struct:
		err = writeStruct(w, v)
	case reflect.Interface:
		err = writeValue(w, v.Elem())
	default:
		err = &MarshalError{val.Type()}
	}
	return
}

func isEmptyValue(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Array, reflect.Map, reflect.Slice, reflect.String:
		return v.Len() == 0
	case reflect.Bool:
		return !v.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int() == 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return v.Uint() == 0
	case reflect.Float32, reflect.Float64:
		return v.Float() == 0
	case reflect.Interface, reflect.Ptr:
		return v.IsNil()
	}
	return false
}

func (sv stringValue) isValueNil() bool {
	if !sv.value.IsValid() || (sv.omitEmpty && isEmptyValue(sv.value)) {
		return true
	}
	switch v := sv.value; v.Kind() {
	case reflect.Interface:
		return !v.Elem().IsValid()
	}
	return false
}

// Marshal writes the bencode encoding of val to w.
//
// Marshal traverses the value v recursively.
//
// Marshal uses the following type-dependent encodings:
//
// Integer values encode as bencode integers.
//
// String and []byte (and slices of uint8-kind types) values encode as bencode strings.
//
// Arrays (including [N]byte) and other slices encode as bencode lists.
//
// Struct values encode as bencode maps. Each exported struct field
// becomes a member of the object.
// The object's default key string is the struct field name
// but can be specified in the struct field's tag value. The text of
// the struct field's tag value is the key name. Examples:
//
//	// Field appears in bencode as key "Field".
//	Field int
//
//	// Field appears in bencode as key "myName".
//	Field int `bencode:"myName"`
//
//	// Field is ignored by Marshal and Unmarshal.
//	Field int `bencode:"-"`
//
//	// Field appears in bencode as key "-".
//	Field int `bencode:"-,"`
//
// Anonymous (embedded) struct fields are encoded as nested dictionaries under
// their type name (unless overridden by a struct tag).
//
// Map values encode as bencode objects.
// The map's key type must have string kind; the object keys are used directly
// as map keys.
//
// Interface values encode as the value contained inside the interface.
// Nil interface values are omitted from structs and maps, and return an error
// inside slices/arrays or at the top level (typed nil pointers inside an
// interface are not omitted and return a MarshalError).
// RawMessage values are written verbatim after verifying they contain a single
// valid, non-empty bencode value (non-strict, to preserve legacy payloads such
// as BitTorrent info dictionaries; use `omitempty` on struct fields to skip an
// empty RawMessage). Duplicate emitted struct dictionary keys return an error.
//
// Boolean, Float, Pointer (except non-nil *RawMessage), Channel, complex, and
// function values cannot be encoded in bencode. Attempting to encode such a
// value causes Marshal to return a MarshalError (note that Marshal writes
// directly to w and may emit partial output before failing).
//
// Bencode cannot represent cyclic data structures and Marshal does not
// handle them.  Passing cyclic structures to Marshal will result in
// an infinite recursion.
func Marshal(w io.Writer, val any) error {
	return writeValue(w, reflect.ValueOf(val))
}
