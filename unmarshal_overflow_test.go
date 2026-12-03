package bencode

import (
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
	tests := []struct {
		name string
		in   string
	}{
		{"uint8 too large", "d2:U8i300ee"},
		{"uint8 negative", "d2:U8i-1ee"},
		{"int8 too large", "d2:I8i200ee"},
		{"int8 too small", "d2:I8i-129ee"},
		{"uint16 too large", "d3:U16i65536ee"},
		{"int32 too large", "d3:I32i2147483648ee"},
	}
	for _, tt := range tests {
		var n narrow
		if err := Unmarshal(strings.NewReader(tt.in), &n); err == nil {
			t.Errorf("%s: expected overflow error, got nil (result %+v)", tt.name, n)
		}
	}

	// Values that fit are still accepted, including the boundaries.
	var n narrow
	if err := Unmarshal(strings.NewReader("d2:U8i255e2:I8i-128e3:U16i65535e3:I32i-2147483648ee"), &n); err != nil {
		t.Fatal(err)
	}
	if n.U8 != 255 || n.I8 != -128 || n.U16 != 65535 || n.I32 != -2147483648 {
		t.Errorf("unexpected result %+v", n)
	}

	// Overflow inside a slice is reported too.
	var s []uint8
	if err := Unmarshal(strings.NewReader("li1ei256ee"), &s); err == nil {
		t.Errorf("slice: expected overflow error, got nil (result %v)", s)
	}

	// A value above MaxInt64 fits uint64 but not int64.
	var u uint64
	if err := Unmarshal(strings.NewReader("i18446744073709551615e"), &u); err != nil || u != 18446744073709551615 {
		t.Errorf("uint64 max: got %d, %v", u, err)
	}
	var i struct{ V int64 }
	if err := Unmarshal(strings.NewReader("d1:Vi18446744073709551615ee"), &i); err == nil {
		t.Errorf("int64: expected overflow error, got nil (result %+v)", i)
	}
}
