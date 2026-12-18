package services

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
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
// prefetch, and every Range window, in both formats, for every file at every
// depth and under a ?paths= selection; the archive's bytes, Content-Length
// and ETag are those of the same archive read without ~v.
func TestHandler_VaultReadsThroughMod(t *testing.T) {
	files := filesNamed(
		"T/a-100",
		"T/d #1%/c #%-30",
		"T/x~y-20",
		"T/S/g-50",
		"T/S/E/h-60",
		"T/S/E/F/f-400",
		"T/S/q~r/n-15",
	)
	single := filesNamed("s-70")
	const q = "?download=true&token=tok&api-key=k"
	// The URL of each of files, in their order.
	plain := []string{
		"/deadbeef/T%2Fa-100" + q,
		"/deadbeef/T%2Fd%20%231%25%2Fc%20%23%25-30" + q,
		"/deadbeef/T%2Fx~y-20" + q,
		"/deadbeef/T%2FS%2Fg-50" + q,
		"/deadbeef/T%2FS%2FE%2Fh-60" + q,
		"/deadbeef/T%2FS%2FE%2FF%2Ff-400" + q,
		"/deadbeef/T%2FS%2Fq~r%2Fn-15" + q,
	}
	vault := []string{
		"/deadbeef/T%2Fa-100~v/a-100" + q,
		"/deadbeef/T%2Fd%20%231%25%2Fc%20%23%25-30~v/c%20%23%25-30" + q,
		"/deadbeef/T%2Fx~y-20" + q,
		"/deadbeef/T%2FS%2Fg-50~v/g-50" + q,
		"/deadbeef/T%2FS%2FE%2Fh-60~v/h-60" + q,
		"/deadbeef/T%2FS%2FE%2FF%2Ff-400~v/f-400" + q,
		"/deadbeef/T%2FS%2Fq~r%2Fn-15" + q,
	}
	of := func(urls []string, i ...int) (r []string) {
		for _, n := range i {
			r = append(r, urls[n])
		}
		return r
	}
	const absent = "\x00"
	cases := []struct {
		name, xPath, xOrigin string
		want                 []string
		// paths is the ?paths= selection as rest-api passes it: sorted,
		// torrent-rooted, no leading slash.
		paths []string
		// files is the torrent's, files when nil.
		files fixedFiles
	}{
		{"root: /<id>/~v~arch", "/~v", "/", vault, nil, nil},
		{"one level: /<id>/T~v~arch", "/T~v", "/T", vault, nil, nil},
		{"nested, space % #: /<id>/T/d%20%231%25~v~arch", "/T/d #1%~v", "/T/d #1%", of(vault, 1), nil, nil},
		{"today: /<id>/T~arch", "/T", "/T", plain, nil, nil},
		// Directory "T~v/d~v", which rest-api leaves without ~v: thp strips
		// "~v/d~v" from X-Origin-Path. Not this archive's mod, though X-Path
		// holds "~v" and ends with it.
		{"~v inside a directory path: /<id>/T~v/d~v~arch", "/T~v/d~v", "/T", plain, nil, nil},
		// Directory "T~v", which rest-api leaves without ~v: thp's parse
		// loses the difference, the pair is the one of /<id>/T~v~arch, and
		// the archive reads through the mod (of "T", thp's X-Origin-Path).
		{"directory named T~v: /<id>/T~v~arch/T~v.zip", "/T~v", "/T", vault, nil, nil},
		// Raw headers: X-Origin-Path defaults to "/" only afterwards.
		{"no X-Origin-Path", "/~v", absent, plain, nil, nil},
		{"no thp headers", absent, absent, plain, nil, nil},
		// Subfolders: a file is named by its torrent path, not the
		// archive's, at any depth; under "q~r" it goes without ~v.
		{"two levels, with a subfolder: /<id>/T/S/E~v~arch", "/T/S/E~v", "/T/S/E", of(vault, 4, 5), nil, nil},
		{"three levels: /<id>/T/S/E/F~v~arch", "/T/S/E/F~v", "/T/S/E/F", of(vault, 5), nil, nil},
		{"folder of folders: /<id>/T/S~v~arch", "/T/S~v", "/T/S", of(vault, 3, 4, 5, 6), nil, nil},
		// A selection narrows the files, the archive's mod stays.
		{"selection at the root: /<id>/~v~arch?paths=", "/~v", "/", of(vault, 0, 5), []string{"T/S/E/F/f-400", "T/a-100"}, nil},
		{"selection in a subfolder: /<id>/T/S~v~arch?paths=", "/T/S~v", "/T/S", of(vault, 3, 4), []string{"T/S/E/h-60", "T/S/g-50"}, nil},
		{"selected folder, its whole subtree", "/T~v", "/T", of(vault, 4, 5), []string{"T/S/E"}, nil},
		{"selected folder and files", "/T~v", "/T", of(vault, 0, 1, 4, 5), []string{"T/S/E", "T/a-100", "T/d #1%/c #%-30"}, nil},
		{"selected file and folder with ~", "/T~v", "/T", of(vault, 2, 3, 6), []string{"T/S/g-50", "T/S/q~r", "T/x~y-20"}, nil},
		{"selection today: /<id>/T~arch?paths=", "/T", "/T", of(plain, 0, 4, 5), []string{"T/S/E", "T/a-100"}, nil},
		// A single-file torrent: its only file has no "/", and is its own
		// base name.
		{"single-file torrent: /<id>/~v~arch", "/~v", "/", []string{"/deadbeef/s-70~v/s-70" + q}, nil, single},
		{"single-file torrent today: /<id>/~arch", "/", "/", []string{"/deadbeef/s-70" + q}, nil, single},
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
				query := url.Values{"download": {"true"}, "paths": c.paths}.Encode()
				// get serves one request and returns its response and the
				// distinct URLs it read, sorted.
				get := func(xPath, rng string, prefetch PrefetchConfig) (*httptest.ResponseRecorder, []string) {
					t.Helper()
					mu.Lock()
					seen = nil
					mu.Unlock()
					fs := files
					if c.files != nil {
						fs = c.files
					}
					web := newTestWeb(&upstream{srv: rec}, fs)
					web.prefetch = prefetch
					r := archiveRequest(context.Background(), "x."+format+"?"+query)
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
					return w, slices.Compact(urls)
				}
				want := slices.Sorted(slices.Values(c.want))
				for _, rng := range []string{"", "bytes=150-", "bytes=-40"} {
					for _, pf := range []PrefetchConfig{{}, {Depth: 3, MaxFile: 2000, Budget: 1 << 20}} {
						w, urls := get(c.xPath, rng, pf)
						if rng == "" && !slices.Equal(urls, want) {
							t.Errorf("prefetch %d: upstream got\n%q\nwant\n%q", pf.Depth, urls, want)
						}
						for _, u := range urls {
							if !slices.Contains(want, u) {
								t.Errorf("range %q prefetch %d: upstream got %q, not one of %q", rng, pf.Depth, u, want)
							}
						}
						if cl, _ := strconv.Atoi(w.Header().Get("Content-Length")); cl != w.Body.Len() {
							t.Errorf("range %q prefetch %d: Content-Length %d, body %d", rng, pf.Depth, cl, w.Body.Len())
						}
						// Without ~v: X-Path as thp sends it for /<id>/<dir>~arch.
						twin, _ := get(c.xOrigin, rng, pf)
						if !bytes.Equal(w.Body.Bytes(), twin.Body.Bytes()) {
							t.Errorf("range %q prefetch %d: the archive differs from the one read without ~v", rng, pf.Depth)
						}
						for _, h := range []string{"Content-Length", "Content-Range", "Etag"} {
							if w.Header().Get(h) != twin.Header().Get(h) {
								t.Errorf("range %q prefetch %d: %s %q, without ~v %q", rng, pf.Depth, h, w.Header().Get(h), twin.Header().Get(h))
							}
						}
					}
				}
			})
		}
	}
}
