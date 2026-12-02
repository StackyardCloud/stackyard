package server

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"
	"unicode/utf8"
)

// A small, bounded CBOR (RFC 8949) codec for the Smithy RPC v2 CBOR protocol
// (cbor_rpc.go). Decoding yields nil, bool, int64, uint64, float64, string,
// []byte, time.Time (tag 1), []any and map[string]any; anything else in the
// data model Smithy doesn't use (non-text map keys, simple values other than
// false/true/null/undefined, tags other than 1) is refused.
//
// ponytail: hand-written instead of a module; go.mod has no CBOR codec and the
// protocol needs only this subset.

const (
	cborMaxDepth = 32      // nested arrays, maps and tags
	cborMaxItems = 1 << 16 // data items in one document
)

var errCBORTruncated = errors.New("cbor: unexpected end of data")

type cborDecoder struct {
	b     []byte
	pos   int
	items int
}

// cborDecode decodes exactly one data item filling b.
func cborDecode(b []byte) (any, error) {
	d := &cborDecoder{b: b}
	v, err := d.item(0)
	if err != nil {
		return nil, err
	}
	if d.pos != len(b) {
		return nil, errors.New("cbor: trailing bytes after the data item")
	}
	return v, nil
}

func (d *cborDecoder) remaining() int { return len(d.b) - d.pos }

// head reads an initial byte and its argument. indefinite reports ai 31.
func (d *cborDecoder) head() (major byte, ai byte, arg uint64, indefinite bool, err error) {
	if d.remaining() < 1 {
		return 0, 0, 0, false, errCBORTruncated
	}
	ib := d.b[d.pos]
	d.pos++
	major, ai = ib>>5, ib&0x1f
	switch {
	case ai < 24:
		return major, ai, uint64(ai), false, nil
	case ai <= 27:
		n := 1 << (ai - 24)
		if d.remaining() < n {
			return 0, 0, 0, false, errCBORTruncated
		}
		raw := d.b[d.pos : d.pos+n]
		d.pos += n
		switch n {
		case 1:
			arg = uint64(raw[0])
		case 2:
			arg = uint64(binary.BigEndian.Uint16(raw))
		case 4:
			arg = uint64(binary.BigEndian.Uint32(raw))
		default:
			arg = binary.BigEndian.Uint64(raw)
		}
		return major, ai, arg, false, nil
	case ai == 31:
		return major, ai, 0, true, nil
	}
	return 0, 0, 0, false, fmt.Errorf("cbor: reserved additional information %d", ai)
}

// count charges one data item against the document budget.
func (d *cborDecoder) count() error {
	d.items++
	if d.items > cborMaxItems {
		return fmt.Errorf("cbor: more than %d data items", cborMaxItems)
	}
	return nil
}

// isBreak consumes a break code (0xff) if one is next.
func (d *cborDecoder) isBreak() (bool, error) {
	if d.remaining() < 1 {
		return false, errCBORTruncated
	}
	if d.b[d.pos] == 0xff {
		d.pos++
		return true, nil
	}
	return false, nil
}

func (d *cborDecoder) item(depth int) (any, error) {
	if depth > cborMaxDepth {
		return nil, fmt.Errorf("cbor: nesting deeper than %d", cborMaxDepth)
	}
	if err := d.count(); err != nil {
		return nil, err
	}
	major, ai, arg, indefinite, err := d.head()
	if err != nil {
		return nil, err
	}
	if indefinite && (major < 2 || major == 6) {
		return nil, fmt.Errorf("cbor: major type %d can't be indefinite", major)
	}
	switch major {
	case 0:
		if arg > math.MaxInt64 {
			return arg, nil
		}
		return int64(arg), nil
	case 1:
		if arg > math.MaxInt64 {
			return nil, errors.New("cbor: negative integer out of range")
		}
		return -1 - int64(arg), nil
	case 2, 3:
		raw, err := d.str(major, arg, indefinite)
		if err != nil {
			return nil, err
		}
		if major == 2 {
			return raw, nil
		}
		if !utf8.Valid(raw) {
			return nil, errors.New("cbor: text string is not valid UTF-8")
		}
		return string(raw), nil
	case 4:
		return d.array(arg, indefinite, depth)
	case 5:
		return d.mapItem(arg, indefinite, depth)
	case 6:
		return d.tag(arg, depth)
	}
	return d.simple(ai, arg, indefinite)
}

// str reads a byte or text string. Lengths are checked against the bytes
// actually present before anything is sliced, and the result is a copy.
func (d *cborDecoder) str(major byte, n uint64, indefinite bool) ([]byte, error) {
	if !indefinite {
		if n > uint64(d.remaining()) {
			return nil, errCBORTruncated
		}
		out := append([]byte(nil), d.b[d.pos:d.pos+int(n)]...)
		d.pos += int(n)
		return out, nil
	}
	out := []byte{}
	for {
		brk, err := d.isBreak()
		if err != nil {
			return nil, err
		}
		if brk {
			return out, nil
		}
		if err := d.count(); err != nil {
			return nil, err
		}
		m, _, cn, ind, err := d.head()
		if err != nil {
			return nil, err
		}
		// Chunks are definite strings of the same major type (RFC 8949 3.2.3).
		if m != major || ind {
			return nil, errors.New("cbor: invalid indefinite-length string chunk")
		}
		if cn > uint64(d.remaining()) {
			return nil, errCBORTruncated
		}
		out = append(out, d.b[d.pos:d.pos+int(cn)]...)
		d.pos += int(cn)
	}
}

func (d *cborDecoder) array(n uint64, indefinite bool, depth int) ([]any, error) {
	// Every element takes at least one byte, so a count beyond what's left is
	// a lie; never size an allocation from it.
	if !indefinite && n > uint64(d.remaining()) {
		return nil, errCBORTruncated
	}
	capHint := 0
	if n < 64 {
		capHint = int(n)
	}
	out := make([]any, 0, capHint)
	for i := uint64(0); indefinite || i < n; i++ {
		if indefinite {
			brk, err := d.isBreak()
			if err != nil {
				return nil, err
			}
			if brk {
				break
			}
		}
		v, err := d.item(depth + 1)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func (d *cborDecoder) mapItem(n uint64, indefinite bool, depth int) (map[string]any, error) {
	if !indefinite && n > uint64(d.remaining()/2) {
		return nil, errCBORTruncated
	}
	capHint := 0
	if n < 64 {
		capHint = int(n)
	}
	out := make(map[string]any, capHint)
	for i := uint64(0); indefinite || i < n; i++ {
		if indefinite {
			brk, err := d.isBreak()
			if err != nil {
				return nil, err
			}
			if brk {
				break
			}
		}
		k, err := d.item(depth + 1)
		if err != nil {
			return nil, err
		}
		key, ok := k.(string)
		if !ok {
			return nil, errors.New("cbor: map keys must be text strings")
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("cbor: duplicate map key %q", key)
		}
		v, err := d.item(depth + 1)
		if err != nil {
			return nil, err
		}
		out[key] = v
	}
	return out, nil
}

// tag accepts tag 1 (epoch seconds), the only tag Smithy's supported types use.
func (d *cborDecoder) tag(tag uint64, depth int) (any, error) {
	if tag != 1 {
		return nil, fmt.Errorf("cbor: unsupported tag %d", tag)
	}
	v, err := d.item(depth + 1)
	if err != nil {
		return nil, err
	}
	var secs float64
	switch n := v.(type) {
	case int64:
		secs = float64(n)
	case uint64:
		secs = float64(n)
	case float64:
		secs = n
	default:
		return nil, errors.New("cbor: tag 1 must wrap a number")
	}
	// ±1e11 s is beyond year 5000 either way; it keeps the conversion exact.
	if math.IsNaN(secs) || math.Abs(secs) > 1e11 {
		return nil, errors.New("cbor: timestamp out of range")
	}
	return time.UnixMilli(int64(math.Round(secs * 1000))).UTC(), nil
}

func (d *cborDecoder) simple(ai byte, arg uint64, indefinite bool) (any, error) {
	if indefinite {
		return nil, errors.New("cbor: unexpected break")
	}
	switch ai {
	case 20:
		return false, nil
	case 21:
		return true, nil
	case 22, 23: // null; undefined decodes as null (Smithy RPC v2)
		return nil, nil
	case 25:
		return cborHalf(uint16(arg)), nil
	case 26:
		return float64(math.Float32frombits(uint32(arg))), nil
	case 27:
		return math.Float64frombits(arg), nil
	}
	return nil, fmt.Errorf("cbor: unsupported simple value %d", arg)
}

// cborHalf widens an IEEE 754 half-precision value.
func cborHalf(h uint16) float64 {
	sign := 1.0
	if h&0x8000 != 0 {
		sign = -1
	}
	exp := int(h>>10) & 0x1f
	frac := float64(h & 0x3ff)
	switch exp {
	case 0:
		return sign * math.Ldexp(frac, -24)
	case 31:
		if frac == 0 {
			return math.Inf(int(sign))
		}
		return math.NaN()
	}
	return sign * math.Ldexp(frac+1024, exp-25)
}

// ---- encoding ----

func cborHead(dst []byte, major byte, n uint64) []byte {
	m := major << 5
	switch {
	case n < 24:
		return append(dst, m|byte(n))
	case n <= math.MaxUint8:
		return append(dst, m|24, byte(n))
	case n <= math.MaxUint16:
		return binary.BigEndian.AppendUint16(append(dst, m|25), uint16(n))
	case n <= math.MaxUint32:
		return binary.BigEndian.AppendUint32(append(dst, m|26), uint32(n))
	}
	return binary.BigEndian.AppendUint64(append(dst, m|27), n)
}

func cborAppendInt(dst []byte, n int64) []byte {
	if n >= 0 {
		return cborHead(dst, 0, uint64(n))
	}
	return cborHead(dst, 1, uint64(-1-n))
}

// cborAppend encodes v with definite lengths, the smallest integer heads,
// float64 for floats and map keys in sorted order. Timestamps go out as tag 1
// over integer seconds, or a float when there are milliseconds.
func cborAppend(dst []byte, v any) ([]byte, error) {
	switch t := v.(type) {
	case nil:
		return append(dst, 0xf6), nil
	case bool:
		if t {
			return append(dst, 0xf5), nil
		}
		return append(dst, 0xf4), nil
	case int:
		return cborAppendInt(dst, int64(t)), nil
	case int32:
		return cborAppendInt(dst, int64(t)), nil
	case int64:
		return cborAppendInt(dst, t), nil
	case uint64:
		return cborHead(dst, 0, t), nil
	case float32:
		return cborAppend(dst, float64(t))
	case float64:
		return binary.BigEndian.AppendUint64(append(dst, 0xfb), math.Float64bits(t)), nil
	case string:
		return append(cborHead(dst, 3, uint64(len(t))), t...), nil
	case []byte:
		return append(cborHead(dst, 2, uint64(len(t))), t...), nil
	case time.Time:
		dst = append(dst, 0xc1)
		ms := t.UnixMilli()
		if ms%1000 == 0 {
			return cborAppendInt(dst, ms/1000), nil
		}
		return cborAppend(dst, float64(ms)/1000)
	case []string:
		dst = cborHead(dst, 4, uint64(len(t)))
		for _, s := range t {
			dst = append(cborHead(dst, 3, uint64(len(s))), s...)
		}
		return dst, nil
	case []any:
		dst = cborHead(dst, 4, uint64(len(t)))
		for _, item := range t {
			var err error
			if dst, err = cborAppend(dst, item); err != nil {
				return nil, err
			}
		}
		return dst, nil
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		dst = cborHead(dst, 5, uint64(len(keys)))
		for _, k := range keys {
			dst = append(cborHead(dst, 3, uint64(len(k))), k...)
			var err error
			if dst, err = cborAppend(dst, t[k]); err != nil {
				return nil, err
			}
		}
		return dst, nil
	}
	return nil, fmt.Errorf("cbor: can't encode %T", v)
}

// cborJSONValue rewrites a decoded CBOR value into the shapes encoding/json
// produces (float64 numbers, base64 blobs, epoch-second timestamps), so one
// model check and one set of handlers serve both wire formats.
func cborJSONValue(v any) any {
	switch t := v.(type) {
	case int64:
		return float64(t)
	case uint64:
		return float64(t)
	case []byte:
		return base64.StdEncoding.EncodeToString(t)
	case time.Time:
		return float64(t.UnixMilli()) / 1000
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = cborJSONValue(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, item := range t {
			out[k] = cborJSONValue(item)
		}
		return out
	}
	return v
}
