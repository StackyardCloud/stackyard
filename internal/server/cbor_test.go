package server

import (
	"bytes"
	"encoding/hex"
	"math"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// RFC 8949 Appendix A vectors, including indefinite-length items.
func TestCBORDecodeVectors(t *testing.T) {
	for _, c := range []struct {
		hex  string
		want any
	}{
		{"00", int64(0)},
		{"1864", int64(100)},
		{"1bffffffffffffffff", uint64(math.MaxUint64)},
		{"3903e7", int64(-1000)},
		{"f93c00", 1.0},
		{"f9c400", -4.0},
		{"f90001", 5.960464477539063e-8},
		{"fa47c35000", 100000.0},
		{"fb3ff199999999999a", 1.1},
		{"f4", false},
		{"f5", true},
		{"f6", nil},
		{"f7", nil}, // undefined decodes as null
		{"4401020304", []byte{1, 2, 3, 4}},
		{"6449455446", "IETF"},
		{"62c3bc", "ü"},
		{"83010203", []any{int64(1), int64(2), int64(3)}},
		{"a26161016162820203", map[string]any{"a": int64(1), "b": []any{int64(2), int64(3)}}},
		{"5f42010243030405ff", []byte{1, 2, 3, 4, 5}},
		{"7f657374726561646d696e67ff", "streaming"},
		{"9f018202039f0405ffff", []any{int64(1), []any{int64(2), int64(3)}, []any{int64(4), int64(5)}}},
		{"bf61610161629f0203ffff", map[string]any{"a": int64(1), "b": []any{int64(2), int64(3)}}},
		{"c11a514b67b0", time.Unix(1363896240, 0).UTC()},
		{"c1fb41d452d9ec200000", time.UnixMilli(1363896240500).UTC()},
	} {
		got, err := cborDecode(mustHex(t, c.hex))
		if err != nil {
			t.Fatalf("%s: %v", c.hex, err)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Fatalf("%s: got %#v, want %#v", c.hex, got, c.want)
		}
	}
	for _, h := range []string{"f97c00", "f9fc00", "f97e00"} {
		got, err := cborDecode(mustHex(t, h))
		f, _ := got.(float64)
		if err != nil || !(math.IsInf(f, 0) || math.IsNaN(f)) {
			t.Fatalf("%s: %v %v", h, got, err)
		}
	}
}

func TestCBORDecodeRejectsMalformed(t *testing.T) {
	deep := strings.Repeat("81", cborMaxDepth+2) + "00"
	manyItems := "9a" + "00010001" + strings.Repeat("00", 1<<16+1)
	for name, h := range map[string]string{
		"empty":                     "",
		"truncated head":            "19",
		"truncated string":          "6449",
		"huge byte string header":   "5bffffffffffffffff00",
		"huge array header":         "9bffffffffffffffff",
		"huge map header":           "bbffffffffffffffff",
		"array longer than data":    "9a0000ffff01",
		"too deep":                  deep,
		"too many items":            manyItems,
		"reserved ai":               "1c",
		"indefinite int":            "1f",
		"indefinite tag":            "df",
		"lone break":                "ff",
		"unterminated indefinite":   "9f01",
		"nested indefinite chunk":   "5f5f4101ffff",
		"mixed chunk type":          "5f6161ff",
		"integer map key":           "a10102",
		"duplicate key":             "a2616101616102",
		"unknown tag":               "c249010000000000000000",
		"tag 1 wraps string":        "c16161",
		"tag 1 out of range":        "c1fb7ff0000000000000",
		"simple value 16":           "f0",
		"simple value one byte":     "f820",
		"invalid utf-8":             "62c328",
		"trailing bytes":            "0000",
		"negative integer overflow": "3bffffffffffffffff",
	} {
		if _, err := cborDecode(mustHex(t, h)); err == nil {
			t.Errorf("%s: decoded without error", name)
		}
	}
}

func TestCBORRoundTrip(t *testing.T) {
	ts := time.UnixMilli(1700000000123).UTC()
	in := map[string]any{
		"int": int64(-1), "big": uint64(1 << 40), "f": 2.5, "s": "héllo", "b": []byte{0, 1, 2},
		"t": ts, "whole": time.Unix(1700000000, 0).UTC(), "list": []any{true, false, nil, "x"},
		"nested": map[string]any{"k": []any{int64(1)}}, "strs": []string{"a", "b"}, "n": 7,
	}
	raw, err := cborAppend(nil, in)
	if err != nil {
		t.Fatal(err)
	}
	got, err := cborDecode(raw)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"int": int64(-1), "big": int64(1 << 40), "f": 2.5, "s": "héllo", "b": []byte{0, 1, 2},
		"t": ts, "whole": time.Unix(1700000000, 0).UTC(), "list": []any{true, false, nil, "x"},
		"nested": map[string]any{"k": []any{int64(1)}}, "strs": []any{"a", "b"}, "n": int64(7),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip:\n got %#v\nwant %#v", got, want)
	}
	// Whole-second timestamps are tag 1 over an integer; others over a double.
	if w, _ := cborAppend(nil, time.Unix(1363896240, 0)); !bytes.Equal(w, mustHex(t, "c11a514b67b0")) {
		t.Fatalf("whole-second timestamp: %x", w)
	}
	if _, err := cborAppend(nil, struct{}{}); err == nil {
		t.Fatal("unsupported type encoded")
	}
	if j := cborJSONValue(got).(map[string]any); j["t"] != 1700000000.123 || j["b"] != "AAEC" || j["int"] != -1.0 {
		t.Fatalf("json view: %#v", j)
	}
}

// Random and mutated inputs must never panic, and whatever decodes must
// re-encode and decode to the same value.
func TestCBORDecodeRandomInputNeverPanics(t *testing.T) {
	seeds := [][]byte{
		mustHex(t, "bf61610161629f0203ffff"), mustHex(t, "5f42010243030405ff"),
		mustHex(t, "c1fb41d452d9ec200000"), mustHex(t, "a26161016162820203"),
	}
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 50000; i++ {
		var b []byte
		if i%2 == 0 {
			b = make([]byte, rng.Intn(48))
			rng.Read(b)
		} else {
			b = append([]byte(nil), seeds[rng.Intn(len(seeds))]...)
			for n := rng.Intn(4) + 1; n > 0; n-- {
				b[rng.Intn(len(b))] = byte(rng.Intn(256))
			}
		}
		cborCheckNoPanic(t, b)
	}
}

func FuzzCBORDecode(f *testing.F) {
	for _, h := range []string{"bf61610161629f0203ffff", "5f42010243030405ff", "c11a514b67b0", "9f018202039f0405ffff"} {
		b, _ := hex.DecodeString(h)
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, b []byte) { cborCheckNoPanic(t, b) })
}

func cborCheckNoPanic(t *testing.T, b []byte) {
	t.Helper()
	v, err := cborDecode(b)
	if err != nil {
		return
	}
	raw, err := cborAppend(nil, v)
	if err != nil {
		t.Fatalf("%x decoded but didn't re-encode: %v", b, err)
	}
	again, err := cborDecode(raw)
	if err != nil {
		t.Fatalf("%x re-encoded to undecodable %x: %v", b, raw, err)
	}
	if !cborSameValue(v, again) {
		t.Fatalf("%x: %#v became %#v", b, v, again)
	}
}

// cborSameValue is DeepEqual with NaN equal to NaN.
func cborSameValue(a, b any) bool {
	if fa, ok := a.(float64); ok {
		fb, ok := b.(float64)
		return ok && (fa == fb || (math.IsNaN(fa) && math.IsNaN(fb)))
	}
	switch at := a.(type) {
	case []any:
		bt, ok := b.([]any)
		if !ok || len(at) != len(bt) {
			return false
		}
		for i := range at {
			if !cborSameValue(at[i], bt[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		bt, ok := b.(map[string]any)
		if !ok || len(at) != len(bt) {
			return false
		}
		for k, v := range at {
			if !cborSameValue(v, bt[k]) {
				return false
			}
		}
		return true
	}
	return reflect.DeepEqual(a, b)
}
