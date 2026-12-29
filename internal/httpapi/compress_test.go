package httpapi

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// failer is what decompress needs of a *testing.T or a *rapid.T.
type failer interface {
	Helper()
	Fatalf(format string, args ...any)
}

// decompress decodes a body in the given coding with the reference
// decoders.
func decompress(t failer, c coding, body []byte) []byte {
	t.Helper()
	var r io.Reader
	switch c {
	case gzipCoding:
		z, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			t.Fatalf("gzip: %v", err)
		}
		r = z
	case zstdCoding:
		z, err := zstd.NewReader(bytes.NewReader(body))
		if err != nil {
			t.Fatalf("zstd: %v", err)
		}
		defer z.Close()
		r = z
	default:
		r = bytes.NewReader(body)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("%s: %v", c, err)
	}
	return out
}

// TestNegotiateCoding checks that the server picks the first listed coding
// that it produces and that a weight of zero does not rule out. Any other
// weight and the case of the name change nothing, and every other header
// means identity.
func TestNegotiateCoding(t *testing.T) {
	cases := map[string]coding{
		"":                          identityCoding,
		"br":                        identityCoding,
		"*":                         identityCoding,
		"gzip":                      gzipCoding,
		"GZip;q=0.001, zstd":        gzipCoding, // the smallest weight above zero
		"deflate, gzip, br, zstd":   gzipCoding,
		"zstd, gzip":                zstdCoding,
		"identity, gzip":            identityCoding,
		" zstd ;q=0.5 , identity":   zstdCoding,
		"gzip;q=0":                  identityCoding,
		"gzip;q=0, zstd":            zstdCoding,
		"gzip; Q=0.000, zstd;q=0.1": zstdCoding,
		"gzip;q=0;foo, zstd":        zstdCoding, // the gzip entry does not parse
		"x-gzip":                    identityCoding,
	}
	for header, want := range cases {
		if got := negotiateCoding(header); got != want {
			t.Errorf("%q: %s, want %s", header, got, want)
		}
	}
}

// compressed runs handler behind WithCompression for one Accept-Encoding.
func compressed(handler http.HandlerFunc, acceptEncoding string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("Accept-Encoding", acceptEncoding)
	resp := httptest.NewRecorder()
	WithCompression(handler).ServeHTTP(resp, req)
	return resp
}

// TestCompressionHeldStatus: a status without a body goes out as written,
// unlabelled and empty. A problem body is compressed and labelled.
func TestCompressionHeldStatus(t *testing.T) {
	empty := compressed(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }, "gzip")
	if empty.Code != http.StatusNoContent || empty.Header().Get("Content-Encoding") != "" || empty.Body.Len() != 0 {
		t.Errorf("empty body: status %d, Content-Encoding %q, %d bytes", empty.Code, empty.Header().Get("Content-Encoding"), empty.Body.Len())
	}
	if vary := empty.Header().Get("Vary"); vary != "Accept-Encoding" {
		t.Errorf("Vary = %q", vary)
	}
	for _, c := range []coding{gzipCoding, zstdCoding} {
		resp := compressed(func(w http.ResponseWriter, _ *http.Request) { writeProblem(w, http.StatusTeapot, "x") }, string(c))
		if resp.Code != http.StatusTeapot || resp.Header().Get("Content-Encoding") != string(c) {
			t.Errorf("%s: status %d, Content-Encoding %q", c, resp.Code, resp.Header().Get("Content-Encoding"))
		}
		var p problem
		if err := json.Unmarshal(decompress(t, c, resp.Body.Bytes()), &p); err != nil || p.Status != http.StatusTeapot {
			t.Errorf("%s: problem body %v (%v)", c, p, err)
		}
	}
}

// TestCompressionAbortWritesNoTrailer checks that a handler that panics
// after writing leaves a compressed body that no decoder reads as
// complete.
func TestCompressionAbortWritesNoTrailer(t *testing.T) {
	// A megabyte of seeded random bytes makes both encoders write whole
	// blocks before the panic. A zstd encoder holds back a smaller input,
	// and the zstd decoder reads an empty body as a valid empty stream.
	payload := make([]byte, 1<<20)
	_, _ = rand.NewChaCha8([32]byte{}).Read(payload)
	abort := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(payload)
		panic(http.ErrAbortHandler)
	})
	for _, c := range []coding{gzipCoding, zstdCoding} {
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.Header.Set("Accept-Encoding", string(c))
		resp := httptest.NewRecorder()
		// The test recovers the abort where net/http would, so the recorder
		// keeps what the compressor wrote before the panic.
		func() {
			defer func() { _ = recover() }()
			WithCompression(abort).ServeHTTP(resp, req)
		}()
		if resp.Body.Len() == 0 {
			t.Fatalf("%s: no compressed byte before the panic", c)
		}
		// The reference decoder reads to the cut and fails there, where a
		// closed stream would have given back the payload.
		var err error
		switch c {
		case gzipCoding:
			var z *gzip.Reader
			if z, err = gzip.NewReader(resp.Body); err == nil {
				_, err = io.ReadAll(z)
			}
		case zstdCoding:
			var z *zstd.Decoder
			if z, err = zstd.NewReader(resp.Body); err == nil {
				_, err = io.ReadAll(z)
				z.Close()
			}
		}
		if err == nil {
			t.Errorf("%s: the truncated body decoded as complete", c)
		}
	}
}
