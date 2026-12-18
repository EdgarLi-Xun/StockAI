package core

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

// CanonicalJSON serializes value identically to Python's
// json.dumps(value, ensure_ascii=False, sort_keys=True, separators=(",", ":"), allow_nan=False).
// Keys are sorted lexicographically by UTF-8/Unicode code point, HTML characters (<, >, &)
// are NOT escaped, NaN/Inf are rejected, and integer-valued float64 values keep a trailing ".0"
// just like Python floats while integer types render without decimals.
func CanonicalJSON(value any) ([]byte, error) {
	var buf bytes.Buffer
	if err := writeCanonical(&buf, value); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Digest returns the lowercase hex SHA-256 of raw bytes or CanonicalJSON(value).
func Digest(value any) (string, error) {
	if b, ok := value.([]byte); ok {
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:]), nil
	}
	raw, err := CanonicalJSON(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// DigestString returns lowercase hex SHA-256 of UTF-8 string bytes, matching Python's
// hashlib.sha256(value.encode()).hexdigest().
func DigestString(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// DecodeJSONUseNumber decodes JSON preserving exact numeric literals via json.Number.
func DecodeJSONUseNumber(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

func writeCanonical(buf *bytes.Buffer, value any) error {
	if value == nil {
		buf.WriteString("null")
		return nil
	}
	switch v := value.(type) {
	case bool:
		if v {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
		return nil
	case string:
		return writeJSONString(buf, v)
	case json.Number:
		s := string(v)
		if s == "" {
			return errors.New("empty json.Number")
		}
		// Reject NaN/Inf and invalid numbers.
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return fmt.Errorf("invalid json number: %q", s)
		}
		buf.WriteString(s)
		return nil
	case int:
		buf.WriteString(strconv.FormatInt(int64(v), 10))
		return nil
	case int8:
		buf.WriteString(strconv.FormatInt(int64(v), 10))
		return nil
	case int16:
		buf.WriteString(strconv.FormatInt(int64(v), 10))
		return nil
	case int32:
		buf.WriteString(strconv.FormatInt(int64(v), 10))
		return nil
	case int64:
		buf.WriteString(strconv.FormatInt(v, 10))
		return nil
	case uint:
		buf.WriteString(strconv.FormatUint(uint64(v), 10))
		return nil
	case uint8:
		buf.WriteString(strconv.FormatUint(uint64(v), 10))
		return nil
	case uint16:
		buf.WriteString(strconv.FormatUint(uint64(v), 10))
		return nil
	case uint32:
		buf.WriteString(strconv.FormatUint(uint64(v), 10))
		return nil
	case uint64:
		buf.WriteString(strconv.FormatUint(v, 10))
		return nil
	case float32:
		return writePythonFloat(buf, float64(v), 32)
	case float64:
		return writePythonFloat(buf, v, 64)
	case []any:
		buf.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonical(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
		return nil
	case map[string]any:
		return writeCanonicalMap(buf, v)
	case json.RawMessage:
		var parsed any
		if err := DecodeJSONUseNumber(v, &parsed); err != nil {
			return err
		}
		return writeCanonical(buf, parsed)
	}

	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Pointer:
		if rv.IsNil() {
			buf.WriteString("null")
			return nil
		}
		return writeCanonical(buf, rv.Elem().Interface())
	case reflect.Slice:
		if rv.IsNil() {
			buf.WriteString("null")
			return nil
		}
		buf.WriteByte('[')
		for i := 0; i < rv.Len(); i++ {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonical(buf, rv.Index(i).Interface()); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
		return nil
	case reflect.Array:
		buf.WriteByte('[')
		for i := 0; i < rv.Len(); i++ {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonical(buf, rv.Index(i).Interface()); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
		return nil
	case reflect.Map:
		if rv.IsNil() {
			buf.WriteString("null")
			return nil
		}
		if rv.Type().Key().Kind() != reflect.String {
			return fmt.Errorf("canonical json requires string map keys, got %s", rv.Type().Key())
		}
		m := make(map[string]any, rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			m[iter.Key().String()] = iter.Value().Interface()
		}
		return writeCanonicalMap(buf, m)
	case reflect.Struct:
		// Marshal struct with standard JSON (preserving field tags and omitempty),
		// then decode with UseNumber and re-emit canonically.
		var tmp bytes.Buffer
		enc := json.NewEncoder(&tmp)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(value); err != nil {
			return err
		}
		var parsed any
		if err := DecodeJSONUseNumber(bytes.TrimSpace(tmp.Bytes()), &parsed); err != nil {
			return err
		}
		return writeCanonical(buf, parsed)
	default:
		return fmt.Errorf("unsupported type for canonical json: %T", value)
	}
}

func writeCanonicalMap(buf *bytes.Buffer, m map[string]any) error {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	buf.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		if err := writeJSONString(buf, k); err != nil {
			return err
		}
		buf.WriteByte(':')
		if err := writeCanonical(buf, m[k]); err != nil {
			return err
		}
	}
	buf.WriteByte('}')
	return nil
}

func writeJSONString(buf *bytes.Buffer, s string) error {
	var tmp bytes.Buffer
	enc := json.NewEncoder(&tmp)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return err
	}
	// json.Encoder.Encode appends a trailing newline.
	b := tmp.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	buf.Write(b)
	return nil
}

func writePythonFloat(buf *bytes.Buffer, v float64, bitSize int) error {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return errors.New("out of range float values are not JSON compliant")
	}
	s := strconv.FormatFloat(v, 'g', -1, bitSize)
	if !strings.ContainsAny(s, ".eE") {
		s += ".0"
	}
	buf.WriteString(s)
	return nil
}

// CompactJSON encodes value without HTML escaping and without extra whitespace,
// preserving struct/slice field order (matching Python's json_text / db.dumps).
func CompactJSON(value any) ([]byte, error) {
	var tmp bytes.Buffer
	enc := json.NewEncoder(&tmp)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return nil, err
	}
	b := tmp.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b, nil
}
