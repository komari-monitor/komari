package client

// body_reader_test.go — readMaybeCompressedBody coverage.
//   TestReadPlainBodyAllocs    L41  declared length reads in one buffer
//   TestReadPlainBodyFallback  L58  unknown, lying and gzip lengths
//   BenchmarkReadPlainBody     L96  3KB plain body

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// replayBody restarts from the beginning on Close so one request can be read
// repeatedly while only the reader under test allocates.
type replayBody struct {
	rd      strings.Reader
	payload string
}

func (b *replayBody) Read(p []byte) (int, error) { return b.rd.Read(p) }

func (b *replayBody) Close() error {
	b.rd.Reset(b.payload)
	return nil
}

func plainRequest(payload string, contentLength int64) *http.Request {
	body := &replayBody{payload: payload}
	body.rd.Reset(payload)
	r := httptest.NewRequest("POST", "/v2/rpc", nil)
	r.Body = body
	r.ContentLength = contentLength
	return r
}

func TestReadPlainBodyAllocs(t *testing.T) {
	payload := strings.Repeat("x", 3072)
	want := []byte(payload)
	r := plainRequest(payload, int64(len(payload)))
	var got []byte
	var err error
	allocs := testing.AllocsPerRun(100, func() {
		got, err = readMaybeCompressedBody(r)
	})
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("plain body read: err=%v len=%d", err, len(got))
	}
	if allocs > 1 {
		t.Fatalf("plain body read allocates %.0f times, want <= 1", allocs)
	}
}

func TestReadPlainBodyFallback(t *testing.T) {
	payload := strings.Repeat("y", 3072)
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	if _, err := zw.Write([]byte(payload)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name          string
		contentLength int64
		encoding      string
		src           io.Reader
		want          string
	}{
		{"unknown length", -1, "", strings.NewReader(payload), payload},
		{"declared longer than body", int64(len(payload) + 1000), "", strings.NewReader(payload), payload},
		{"declared shorter than body", 16, "", strings.NewReader(payload), payload},
		{"oversized declaration", 1<<20 + 1, "", strings.NewReader(payload), payload},
		{"gzip", int64(compressed.Len()), "gzip", bytes.NewReader(compressed.Bytes()), payload},
		{"empty", 0, "", strings.NewReader(""), ""},
	}
	for _, tc := range cases {
		r := httptest.NewRequest("POST", "/v2/rpc", io.NopCloser(tc.src))
		r.ContentLength = tc.contentLength
		if tc.encoding != "" {
			r.Header.Set("Content-Encoding", tc.encoding)
		}
		got, err := readMaybeCompressedBody(r)
		if err != nil || string(got) != tc.want {
			t.Errorf("%s: err=%v len=%d, want len=%d", tc.name, err, len(got), len(tc.want))
		}
	}
}

func BenchmarkReadPlainBody(b *testing.B) {
	payload := strings.Repeat("x", 3072)
	r := plainRequest(payload, int64(len(payload)))
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := readMaybeCompressedBody(r); err != nil {
			b.Fatal(err)
		}
	}
}
