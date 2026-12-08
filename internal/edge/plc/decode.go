package plc

import (
	"encoding/binary"
	"fmt"
	"math"
	"strings"
)

// DecodeValue 按点表类型把一个字段从原始字节解码为 Go 值。
//
// 西门子 S7 默认大端字节序。字符串按 C 类型处理：以 0x00 或空格结尾，两端空白裁剪。
func DecodeValue(raw []byte, typ string, length int, bit int) (any, error) {
	switch typ {
	case "bool":
		if bit < 0 || bit > 7 {
			return nil, fmt.Errorf("invalid bit %d", bit)
		}
		if len(raw) < 1 {
			return false, nil
		}
		return raw[0]&(1<<uint(bit)) != 0, nil
	case "byte", "uint8":
		if len(raw) < 1 {
			return nil, errShortRead(1, len(raw))
		}
		return raw[0], nil
	case "int8":
		if len(raw) < 1 {
			return nil, errShortRead(1, len(raw))
		}
		return int8(raw[0]), nil
	case "int16":
		if len(raw) < 2 {
			return nil, errShortRead(2, len(raw))
		}
		return int16(binary.BigEndian.Uint16(raw)), nil
	case "uint16":
		if len(raw) < 2 {
			return nil, errShortRead(2, len(raw))
		}
		return binary.BigEndian.Uint16(raw), nil
	case "int32":
		if len(raw) < 4 {
			return nil, errShortRead(4, len(raw))
		}
		return int32(binary.BigEndian.Uint32(raw)), nil
	case "uint32":
		if len(raw) < 4 {
			return nil, errShortRead(4, len(raw))
		}
		return binary.BigEndian.Uint32(raw), nil
	case "float32":
		if len(raw) < 4 {
			return nil, errShortRead(4, len(raw))
		}
		return math.Float32frombits(binary.BigEndian.Uint32(raw)), nil
	case "float64":
		if len(raw) < 8 {
			return nil, errShortRead(8, len(raw))
		}
		return math.Float64frombits(binary.BigEndian.Uint64(raw)), nil
	case "string":
		if length <= 0 {
			return nil, fmt.Errorf("string length must be > 0")
		}
		if len(raw) < length {
			return nil, errShortRead(length, len(raw))
		}
		return decodeS7String(raw[:length]), nil
	default:
		return nil, fmt.Errorf("unsupported type %q", typ)
	}
}

// EncodeValue 是 DecodeValue 的逆操作，仿真端与控制面注入时使用。
func EncodeValue(v any, typ string, length int, bit int) ([]byte, error) {
	switch typ {
	case "bool":
		if bit < 0 || bit > 7 {
			return nil, fmt.Errorf("invalid bit %d", bit)
		}
		b := make([]byte, FieldWidth(typ, length))
		if truthyNumber(v) {
			b[0] = 1 << uint(bit)
		}
		return b, nil
	case "byte", "uint8":
		b := make([]byte, 1)
		b[0] = byte(toInt64(v))
		return b, nil
	case "int8":
		return []byte{byte(int8(toInt64(v)))}, nil
	case "int16":
		b := make([]byte, 2)
		binary.BigEndian.PutUint16(b, uint16(int16(toInt64(v))))
		return b, nil
	case "uint16":
		b := make([]byte, 2)
		binary.BigEndian.PutUint16(b, uint16(toInt64(v)))
		return b, nil
	case "int32":
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, uint32(int32(toInt64(v))))
		return b, nil
	case "uint32":
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, uint32(toInt64(v)))
		return b, nil
	case "float32":
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, math.Float32bits(float32(toFloat(v))))
		return b, nil
	case "float64":
		b := make([]byte, 8)
		binary.BigEndian.PutUint64(b, math.Float64bits(toFloat(v)))
		return b, nil
	case "string":
		if length <= 0 {
			return nil, fmt.Errorf("string length must be > 0")
		}
		b := make([]byte, length)
		s := fmt.Sprint(v)
		copy(b, s)
		return b, nil
	default:
		return nil, fmt.Errorf("unsupported type %q", typ)
	}
}

func decodeS7String(b []byte) string {
	if i := indexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return strings.TrimSpace(string(b))
}

func indexByte(b []byte, c byte) int {
	for i := range b {
		if b[i] == c {
			return i
		}
	}
	return -1
}

func errShortRead(want, got int) error {
	return fmt.Errorf("short read: need %d bytes, got %d", want, got)
}

func toInt64(v any) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int8:
		return int64(n)
	case int16:
		return int64(n)
	case int32:
		return int64(n)
	case int64:
		return n
	case uint8:
		return int64(n)
	case uint16:
		return int64(n)
	case uint32:
		return int64(n)
	case uint64:
		return int64(n)
	case float32:
		return int64(n)
	case float64:
		return int64(n)
	case bool:
		if n {
			return 1
		}
		return 0
	}
	return 0
}

func toFloat(v any) float64 {
	switch n := v.(type) {
	case float32:
		return float64(n)
	case float64:
		return n
	}
	return float64(toInt64(v))
}

func truthyNumber(v any) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	return toFloat(v) != 0
}
