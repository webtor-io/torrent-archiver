package ziphttp

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A failed CRC gap read's error must not carry the token and API key in the
// file URL's query, whichever way the read fails.
func TestCRCGapErrorsCarryNoSecrets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/refused") {
			rw.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = rw.Write(make([]byte, 100)) // the whole file, Range ignored
	}))
	defer srv.Close()
	for _, name := range []string{"ignores-range", "refused"} {
		w := NewWriter(io.Discard, 0, -1, srv.Client(), nil)
		h := &FileHeader{URL: srv.URL + "/hash/" + name + "?download=true&token=SECRET-TOKEN&api-key=SECRET-KEY", UncompressedSize64: 100}
		_, err := w.fetchCRCGap(context.Background(), h, 0, 10, 0)
		if err == nil {
			t.Fatalf("%s: no error", name)
		}
		if strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: error leaks the query: %v", name, err)
		}
		if !strings.Contains(err.Error(), "/hash/"+name) {
			t.Errorf("%s: error lost the path: %v", name, err)
		}
	}
}
