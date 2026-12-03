//go:build go1.27

package json_test

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"math"
	"runtime"
	"strings"
	"testing"
)

type rvSample struct {
	ID      uint64  `json:"id"`
	Neg     int64   `json:"neg"`
	Small   int8    `json:"small"`
	USmall  uint8   `json:"usmall"`
	Ratio   float64 `json:"ratio"`
	Name    string  `json:"name"`
	Escaped string  `json:"escaped"`
	OK      bool    `json:"ok"`
	Empty   string  `json:"empty"`
	Opt     int     `json:"opt"`
}

func makeSuspendingPipe(t *testing.T, payload string, chunkSize int) io.ReadCloser {
	t.Helper()
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		for i := 0; i < len(payload); i += chunkSize {
			end := i + chunkSize
			if end > len(payload) {
				end = len(payload)
			}
			runtime.Gosched()
			if _, err := pw.Write([]byte(payload[i:end])); err != nil {
				return
			}
		}
	}()
	return pr
}

func TestReadValueFastSuspendingReader(t *testing.T) {
	payload := `{
		"id": 4294967297,
		"neg": -987654321,
		"small": 127,
		"usmall": 255,
		"ratio": 3.25e-1,
		"name": "simple-ascii-value",
		"escaped": "line1\n\"quoted\"\u0041\u4e2d",
		"ok": true,
		"empty": null,
		"opt": 0
	}`
	want := rvSample{
		ID:      4294967297,
		Neg:     -987654321,
		Small:   127,
		USmall:  255,
		Ratio:   0.325,
		Name:    "simple-ascii-value",
		Escaped: "line1\n\"quoted\"A中",
		OK:      true,
		Empty:   "preexisting",
		Opt:     0,
	}

	// Test []byte decode (d.rd == nil) as well as suspending io.Pipe readers
	// split at 1, 2, 3, and 7 bytes so every token boundary crosses a yield.
	t.Run("bytes", func(t *testing.T) {
		orig := []byte(payload)
		cp := append([]byte(nil), orig...)
		var got rvSample
		got.Empty = "preexisting"
		if err := json.Unmarshal(cp, &got); err != nil {
			t.Fatalf("Unmarshal failed: %v", err)
		}
		if got != want {
			t.Fatalf("got %+v, want %+v", got, want)
		}
		if !bytes.Equal(cp, orig) {
			t.Fatalf("Unmarshal mutated input []byte")
		}
	})

	for _, chunk := range []int{1, 2, 3, 7} {
		t.Run("pipe-chunk", func(t *testing.T) {
			r := makeSuspendingPipe(t, payload, chunk)
			defer r.Close()
			var got rvSample
			got.Empty = "preexisting"
			if err := json.NewDecoder(r).Decode(&got); err != nil {
				t.Fatalf("chunk=%d Decode failed: %v", chunk, err)
			}
			if got != want {
				t.Fatalf("chunk=%d got %+v, want %+v", chunk, got, want)
			}
		})
	}

	// Stream multiple values over a single suspending io.Pipe.
	t.Run("pipe-stream-multi", func(t *testing.T) {
		stream := `{"id":1,"name":"a","ok":true} {"id":2,"name":"b","ok":false} {"id":3,"name":"c","ok":true}`
		r := makeSuspendingPipe(t, stream, 2)
		defer r.Close()
		dec := json.NewDecoder(r)
		for wantID := uint64(1); wantID <= 3; wantID++ {
			var got rvSample
			if err := dec.Decode(&got); err != nil {
				t.Fatalf("item %d Decode failed: %v", wantID, err)
			}
			if got.ID != wantID {
				t.Fatalf("item %d got ID=%d", wantID, got.ID)
			}
		}
		var extra rvSample
		if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
			t.Fatalf("expected io.EOF after stream, got %v", err)
		}
	})
}

func TestReadValueFastTruncatedAndTopLevelEOF(t *testing.T) {
	// Top-level primitives right at EOF (d.needMore(pos+n) == true) must work
	// identically for both []byte (d.rd == nil) and suspending io.Reader.
	t.Run("top-level-number-eof", func(t *testing.T) {
		var u uint64
		if err := json.Unmarshal([]byte("42"), &u); err != nil || u != 42 {
			t.Fatalf("Unmarshal(42) = %d, %v", u, err)
		}
		var i int64
		if err := json.Unmarshal([]byte("0"), &i); err != nil || i != 0 {
			t.Fatalf("Unmarshal(0) = %d, %v", i, err)
		}
		var f float64
		if err := json.Unmarshal([]byte("123"), &f); err != nil || f != 123 {
			t.Fatalf("Unmarshal(123->float64) = %v, %v", f, err)
		}
		r := makeSuspendingPipe(t, "42", 1)
		defer r.Close()
		var u2 uint64
		if err := json.NewDecoder(r).Decode(&u2); err != nil || u2 != 42 {
			t.Fatalf("Decode(pipe 42) = %d, %v", u2, err)
		}
	})

	truncated := []string{
		"",
		"   ",
		"{",
		`{"id":`,
		`{"name":"unterminated`,
		`{"id":123`,
		`{"ok":tru`,
		`{"ok":fal`,
		`{"name":nul`,
		`"unterm`,
		`{"id":1,`,
	}
	for _, in := range truncated {
		var v rvSample
		if err := json.Unmarshal([]byte(in), &v); err == nil {
			t.Fatalf("Unmarshal(%q) unexpectedly succeeded: %+v", in, v)
		}
		r := makeSuspendingPipe(t, in, 1)
		var v2 rvSample
		err := json.NewDecoder(r).Decode(&v2)
		_ = r.Close()
		if err == nil {
			t.Fatalf("Decode(pipe %q) unexpectedly succeeded: %+v", in, v2)
		}
	}
}

func TestReadValueFastErrorsAndJsontextSemantics(t *testing.T) {
	// Syntax errors, type mismatches, and integer overflows.
	invalidCases := []string{
		`{"ok":truX}`,
		`{"id":01}`,
		`{"id":}`,
		`{123:"x"}`,
		`{"id":"not-a-number"}`,
		`{"name":123}`,
		`{"small":128}`,
		`{"small":-129}`,
		`{"usmall":256}`,
		`{"usmall":-1}`,
		`{"ratio":"nan"}`,
		`123 456`,
	}
	for _, in := range invalidCases {
		var v rvSample
		if err := json.Unmarshal([]byte(in), &v); err == nil {
			t.Fatalf("Unmarshal(%q) expected error, got nil (%+v)", in, v)
		}
	}

	// Non-finite float rejects by default; valid float succeeds.
	var f float64
	if err := json.Unmarshal([]byte(`-1.5e2`), &f); err != nil || math.Abs(f+150) > 1e-9 {
		t.Fatalf("Unmarshal(-1.5e2) = %v, %v", f, err)
	}

	// Duplicate object member names in jsontext.Decoder.ReadValue.
	t.Run("duplicate-names", func(t *testing.T) {
		dec := jsontext.NewDecoder(strings.NewReader(`{"a":1,"a":2}`))
		if tok, err := dec.ReadToken(); err != nil || tok.Kind() != '{' {
			t.Fatalf("ReadToken('{') = %v, %v", tok, err)
		}
		if v, err := dec.ReadValue(); err != nil || string(v) != `"a"` {
			t.Fatalf("first key = %q, %v", v, err)
		}
		if v, err := dec.ReadValue(); err != nil || string(v) != `1` {
			t.Fatalf("first val = %q, %v", v, err)
		}
		if _, err := dec.ReadValue(); err == nil {
			t.Fatalf("expected duplicate name error on second \"a\", got nil")
		}

		decAllow := jsontext.NewDecoder(strings.NewReader(`{"a":1,"a":2}`), jsontext.AllowDuplicateNames(true))
		if _, err := decAllow.ReadToken(); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{`"a"`, `1`, `"a"`, `2`} {
			v, err := decAllow.ReadValue()
			if err != nil || string(v) != want {
				t.Fatalf("AllowDuplicateNames ReadValue = %q, %v; want %s", v, err, want)
			}
		}
	})

	// PeekKind cached valid position AND cached error before ReadValue.
	t.Run("peek-before-readvalue", func(t *testing.T) {
		dec := jsontext.NewDecoder(strings.NewReader(`{"k":"v","n":7}`))
		if k := dec.PeekKind(); k != '{' {
			t.Fatalf("PeekKind = %v, want '{'", k)
		}
		if _, err := dec.ReadToken(); err != nil {
			t.Fatal(err)
		}
		if k := dec.PeekKind(); k != '"' {
			t.Fatalf("PeekKind key = %v, want '\"'", k)
		}
		if v, err := dec.ReadValue(); err != nil || string(v) != `"k"` {
			t.Fatalf("ReadValue key = %q, %v", v, err)
		}
		if k := dec.PeekKind(); k != '"' {
			t.Fatalf("PeekKind val = %v, want '\"'", k)
		}
		if v, err := dec.ReadValue(); err != nil || string(v) != `"v"` {
			t.Fatalf("ReadValue val = %q, %v", v, err)
		}
		if k := dec.PeekKind(); k != '"' {
			t.Fatalf("PeekKind key2 = %v, want '\"'", k)
		}
		if v, err := dec.ReadValue(); err != nil || string(v) != `"n"` {
			t.Fatalf("ReadValue key2 = %q, %v", v, err)
		}
		if k := dec.PeekKind(); k != '0' {
			t.Fatalf("PeekKind val2 = %v, want '0'", k)
		}
		if v, err := dec.ReadValue(); err != nil || string(v) != `7` {
			t.Fatalf("ReadValue val2 = %q, %v", v, err)
		}

		// Cached PeekKind error must be returned by ReadValue.
		bad := jsontext.NewDecoder(strings.NewReader(`{invalid}`))
		if _, err := bad.ReadToken(); err != nil {
			t.Fatal(err)
		}
		if k := bad.PeekKind(); k != 0 {
			t.Fatalf("expected invalid PeekKind, got %v", k)
		}
		if _, err := bad.ReadValue(); err == nil {
			t.Fatalf("expected cached PeekKind error from ReadValue, got nil")
		}
	})

	// Previous ReadValue buffer invalidation on non-bytes.Buffer io.Reader.
	t.Run("invalidate-previous-read", func(t *testing.T) {
		dec := jsontext.NewDecoder(strings.NewReader(`"first" "second"`))
		v1, err := dec.ReadValue()
		if err != nil || string(v1) != `"first"` {
			t.Fatalf("v1 = %q, %v", v1, err)
		}
		v2, err := dec.ReadValue()
		if err != nil || string(v2) != `"second"` {
			t.Fatalf("v2 = %q, %v", v2, err)
		}
		if v1[0] != '#' {
			t.Fatalf("expected previous ReadValue buffer invalidated with '#', got %q", v1)
		}
	})
}
