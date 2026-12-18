package services

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
)

// rest-api exports a directory of a torrent Vault holds whole as
// /<id>/<dir>~v~arch/<name>.zip. thp strips ~v from X-Origin-Path only, and
// the archiver then reads each file through thp's ~v mod at its usual URL +
// "~v/" + its escaped base name (the name rest-api puts after a file's ~v); a
// file whose path has "~" is read as without ~v. The header pairs are what
// thp e078c5d sends for each URL (url_parser.go:201-219, web.go:693-694),
// recorded through its mux. Every read goes through fileURL: the HEAD probe,
// prefetch, and every Range window, in both formats; the archive's bytes are
// those of the same archive read without ~v.
func TestHandler_VaultReadsThroughMod(t *testing.T) {
	files := filesNamed("T/a-100", "T/d #1%/c #%-30", "T/x~y-20")
	const q = "?download=true&token=tok&api-key=k"
	plain := []string{
		"/deadbeef/T%2Fa-100" + q,
		"/deadbeef/T%2Fd%20%231%25%2Fc%20%23%25-30" + q,
		"/deadbeef/T%2Fx~y-20" + q,
	}
	vault := []string{
		"/deadbeef/T%2Fa-100~v/a-100" + q,
		"/deadbeef/T%2Fd%20%231%25%2Fc%20%23%25-30~v/c%20%23%25-30" + q,
		"/deadbeef/T%2Fx~y-20" + q,
	}
	const absent = "\x00"
	cases := []struct {
		name, xPath, xOrigin string
		want                 []string
	}{
		{"root: /<id>/~v~arch", "/~v", "/", vault},
		{"one level: /<id>/T~v~arch", "/T~v", "/T", vault},
		{"nested, space % #: /<id>/T/d%20%231%25~v~arch", "/T/d #1%~v", "/T/d #1%", vault[1:2]},
		{"today: /<id>/T~arch", "/T", "/T", plain},
		// Directory "T~v/d~v", which rest-api leaves without ~v: thp strips
		// "~v/d~v" from X-Origin-Path. Not this archive's mod, though X-Path
		// holds "~v" and ends with it.
		{"~v inside a directory path: /<id>/T~v/d~v~arch", "/T~v/d~v", "/T", plain},
		// Directory "T~v", which rest-api leaves without ~v: thp's parse
		// loses the difference, the pair is the one of /<id>/T~v~arch, and
		// the archive reads through the mod (of "T", thp's X-Origin-Path).
		{"directory named T~v: /<id>/T~v~arch/T~v.zip", "/T~v", "/T", vault},
		// Raw headers: X-Origin-Path defaults to "/" only afterwards.
		{"no X-Origin-Path", "/~v", absent, plain},
		{"no thp headers", absent, absent, plain},
	}
	for _, format := range []string{formatZip, formatTar} {
		for _, c := range cases {
			t.Run(format+"/"+c.name, func(t *testing.T) {
				u := newUpstream(0)
				defer u.srv.Close()
				var mu sync.Mutex
				var seen []string
				rec := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					seen = append(seen, r.RequestURI)
					mu.Unlock()
					u.srv.Config.Handler.ServeHTTP(w, r)
				}))
				defer rec.Close()
				// get serves one request and returns its body and the
				// distinct URLs it read, sorted.
				get := func(xPath, rng string, prefetch PrefetchConfig) ([]byte, []string) {
					t.Helper()
					mu.Lock()
					seen = nil
					mu.Unlock()
					web := newTestWeb(&upstream{srv: rec}, files)
					web.prefetch = prefetch
					r := archiveRequest(context.Background(), "x."+format)
					r.Header.Set("X-Token", "tok")
					if xPath != absent {
						r.Header.Set("X-Path", xPath)
					}
					if c.xOrigin != absent {
						r.Header.Set("X-Origin-Path", c.xOrigin)
					}
					if rng != "" {
						r.Header.Set("Range", rng)
					}
					w := httptest.NewRecorder()
					web.ServeHTTP(w, r)
					if w.Code != http.StatusOK && w.Code != http.StatusPartialContent {
						t.Fatalf("range %q: status %d", rng, w.Code)
					}
					mu.Lock()
					defer mu.Unlock()
					urls := slices.Clone(seen)
					slices.Sort(urls)
					return w.Body.Bytes(), slices.Compact(urls)
				}
				want := slices.Sorted(slices.Values(c.want))
				for _, rng := range []string{"", "bytes=150-", "bytes=-40"} {
					for _, pf := range []PrefetchConfig{{}, {Depth: 3, MaxFile: 2000, Budget: 1 << 20}} {
						body, urls := get(c.xPath, rng, pf)
						if rng == "" && !slices.Equal(urls, want) {
							t.Errorf("prefetch %d: upstream got\n%q\nwant\n%q", pf.Depth, urls, want)
						}
						for _, u := range urls {
							if !slices.Contains(want, u) {
								t.Errorf("range %q prefetch %d: upstream got %q, not one of %q", rng, pf.Depth, u, want)
							}
						}
						// Without ~v: X-Path as thp sends it for /<id>/<dir>~arch.
						if twin, _ := get(c.xOrigin, rng, pf); !bytes.Equal(body, twin) {
							t.Errorf("range %q prefetch %d: the archive differs from the one read without ~v", rng, pf.Depth)
						}
					}
				}
			})
		}
	}
}
