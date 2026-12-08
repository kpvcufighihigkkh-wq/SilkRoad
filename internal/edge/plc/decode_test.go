package plc

import (
	"testing"
)

func TestDecodeValue(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
		typ  string
		len  int
		bit  int
		want any
	}{
		{"bool bit3 set", []byte{0b00001000}, "bool", 0, 3, true},
		{"bool bit3 clear", []byte{0b00000100}, "bool", 0, 3, false},
		{"uint8", []byte{200}, "uint8", 0, 0, uint8(200)},
		{"int8 negative", []byte{0xFF}, "int8", 0, 0, int8(-1)},
		{"int16", []byte{0x12, 0x34}, "int16", 0, 0, int16(0x1234)},
		{"uint16", []byte{0xFF, 0xFE}, "uint16", 0, 0, uint16(0xFFFE)},
		{"int32", []byte{0, 0, 0, 5}, "int32", 0, 0, int32(5)},
		{"uint32", []byte{0, 0, 1, 0}, "uint32", 0, 0, uint32(256)},
		{"string trimmed", []byte("AB\x00CD"), "string", 5, 0, "AB"},
		{"string spaces", []byte(" HI \x00 "), "string", 6, 0, "HI"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := DecodeValue(c.raw, c.typ, c.len, c.bit)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if got != c.want {
				t.Fatalf("got %v (%T), want %v (%T)", got, got, c.want, c.want)
			}
		})
	}

	if _, err := DecodeValue([]byte{1}, "int16", 0, 0); err == nil {
		t.Fatal("short read should error")
	}
	if _, err := DecodeValue([]byte{1}, "bool", 0, 8); err == nil {
		t.Fatal("invalid bit should error")
	}
	if _, err := DecodeValue([]byte{1}, "nope", 0, 0); err == nil {
		t.Fatal("unsupported type should error")
	}
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	types := []struct {
		typ string
		len int
		val any
	}{
		{"uint16", 0, uint16(4321)},
		{"int16", 0, int16(-321)},
		{"uint32", 0, uint32(70000)},
		{"float32", 0, float32(1.5)},
		{"string", 8, "abc"},
	}
	for _, c := range types {
		b, err := EncodeValue(c.val, c.typ, c.len, 0)
		if err != nil {
			t.Fatalf("%s encode: %v", c.typ, err)
		}
		got, err := DecodeValue(b, c.typ, c.len, 0)
		if err != nil {
			t.Fatalf("%s decode: %v", c.typ, err)
		}
		if c.typ == "float32" {
			if got.(float32) != c.val.(float32) {
				t.Fatalf("float32 round trip: %v != %v", got, c.val)
			}
			continue
		}
		if got != c.val {
			t.Fatalf("%s round trip: %v != %v", c.typ, got, c.val)
		}
	}
}
