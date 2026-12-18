package services

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// asThp answers a read through mods as thp does for mods that return the
// file's bytes unchanged: as the file's own read. thp strips every trailing
// "~<mod>" it knows; here "a" and "v".
func asThp(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		for {
			q := strings.TrimSuffix(strings.TrimSuffix(p, "~v"), "~a")
			if q == p {
				break
			}
			p = q
		}
		r = r.Clone(r.Context())
		r.URL.Path, r.URL.RawPath = p, ""
		h.ServeHTTP(w, r)
	})
}

// rest-api exports a directory of a torrent Vault holds whole as
// /<id>/<dir>~v~arch/<name>.zip. thp strips ~v from X-Origin-Path only, and
// with v in ARCHIVE_SOURCE_MODS the archiver then reads each file at its
// usual URL with "~v" right before "?"; a file whose path has "~" is read
// plainly. The header pairs are what thp e078c5d sends for each URL
// (url_parser.go:196-219, web.go:693-694), but for those marked synthetic:
// thp always sends both, X-Origin-Path being X-Path less every trailing mod
// it knows ("a" here is a mod, as asThp knows it). Every read goes through the
// mods: the HEAD probe, prefetch, and every Range window, in both formats,
// for every file at every depth and under a ?paths= selection; the
// archive's bytes, Content-Length and ETag are those of the same archive
// read without mods. A pair whose mods are not all listed reads plainly.
func TestHandler_SourceMods(t *testing.T) {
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
	modded := []string{
		"/deadbeef/T%2Fa-100~v" + q,
		"/deadbeef/T%2Fd%20%231%25%2Fc%20%23%25-30~v" + q,
		"/deadbeef/T%2Fx~y-20" + q,
		"/deadbeef/T%2FS%2Fg-50~v" + q,
		"/deadbeef/T%2FS%2FE%2Fh-60~v" + q,
		"/deadbeef/T%2FS%2FE%2FF%2Ff-400~v" + q,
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
		// allow is ARCHIVE_SOURCE_MODS.
		name, allow, xPath, xOrigin string
		want                        []string
		// paths is the ?paths= selection as rest-api passes it: sorted,
		// torrent-rooted, no leading slash.
		paths []string
		// files is the torrent's, files when nil.
		files fixedFiles
	}{
		{"root: /<id>/~v~arch", "v", "/~v", "/", modded, nil, nil},
		{"one level: /<id>/T~v~arch", "v", "/T~v", "/T", modded, nil, nil},
		{"nested, space % #: /<id>/T/d%20%231%25~v~arch", "v", "/T/d #1%~v", "/T/d #1%", of(modded, 1), nil, nil},
		{"today: /<id>/T~arch", "v", "/T", "/T", plain, nil, nil},
		// Directory "T~v/d~v", which rest-api leaves without ~v: thp strips
		// "~v/d~v" from X-Origin-Path. Not this archive's mod, though X-Path
		// holds "~v" and ends with it.
		{"~v inside a directory path: /<id>/T~v/d~v~arch", "v", "/T~v/d~v", "/T", plain, nil, nil},
		// Directory "T~v", which rest-api leaves without ~v: thp's parse
		// loses the difference, the pair is the one of /<id>/T~v~arch, and
		// the archive reads through the mod (of "T", thp's X-Origin-Path).
		{"directory named T~v: /<id>/T~v~arch/T~v.zip", "v", "/T~v", "/T", modded, nil, nil},
		// Raw headers: X-Origin-Path defaults to "/" only afterwards.
		{"synthetic: no X-Origin-Path", "v", "/~v", absent, plain, nil, nil},
		{"synthetic: no X-Origin-Path, X-Path ~v", "v", "~v", absent, plain, nil, nil},
		{"synthetic: no thp headers", "v", absent, absent, plain, nil, nil},
		{"synthetic: X-Origin-Path a prefix of the name: /T2~v, /T", "v", "/T2~v", "/T", plain, nil, nil},
		{"synthetic: X-Path not under X-Origin-Path: ~v, /T", "v", "~v", "/T", plain, nil, nil},
		// The allowlist: every mod listed, or none passed.
		{"ARCHIVE_SOURCE_MODS empty", "", "/T~v", "/T", plain, nil, nil},
		{"unlisted: /<id>/T~hls~arch", "v", "/T~hls", "/T", plain, nil, nil},
		{"one unlisted, last: ~v~hls", "v", "/T~v~hls", "/T", plain, nil, nil},
		{"one unlisted, first: ~hls~v", "v", "/T~hls~v", "/T", plain, nil, nil},
		{"extra: ~v:1", "v", "/T~v:1", "/T", plain, nil, nil},
		{"mod path: ~v/x", "v", "/T~v/x", "/T", plain, nil, nil},
		{"synthetic: empty name: ~~v", "v", "/T~~v", "/T", plain, nil, nil},
		// The same URL as thp parses it: "~" is no mod, X-Origin-Path keeps it,
		// and every file under it has "~" in its path.
		{"empty name: /<id>/T~~v~arch", "v", "/T~~v", "/T~", []string{"/deadbeef/T~%2Fa-100" + q}, nil, filesNamed("T~/a-100")},
		{"two listed, in order: ~a~v", "a,v", "/T~a~v", "/T",
			[]string{"/deadbeef/T%2Fa-100~a~v" + q, "/deadbeef/T%2Fx~y-20" + q}, []string{"T/a-100", "T/x~y-20"}, nil},
		// Subfolders: a file is named by its torrent path, not the
		// archive's, at any depth; under "q~r" it goes without mods.
		{"two levels, with a subfolder: /<id>/T/S/E~v~arch", "v", "/T/S/E~v", "/T/S/E", of(modded, 4, 5), nil, nil},
		{"three levels: /<id>/T/S/E/F~v~arch", "v", "/T/S/E/F~v", "/T/S/E/F", of(modded, 5), nil, nil},
		{"folder of folders: /<id>/T/S~v~arch", "v", "/T/S~v", "/T/S", of(modded, 3, 4, 5, 6), nil, nil},
		// A selection narrows the files, the archive's mods stay.
		{"selection at the root: /<id>/~v~arch?paths=", "v", "/~v", "/", of(modded, 0, 5), []string{"T/S/E/F/f-400", "T/a-100"}, nil},
		{"selection in a subfolder: /<id>/T/S~v~arch?paths=", "v", "/T/S~v", "/T/S", of(modded, 3, 4), []string{"T/S/E/h-60", "T/S/g-50"}, nil},
		{"selected folder, its whole subtree", "v", "/T~v", "/T", of(modded, 4, 5), []string{"T/S/E"}, nil},
		{"selected folder and files", "v", "/T~v", "/T", of(modded, 0, 1, 4, 5), []string{"T/S/E", "T/a-100", "T/d #1%/c #%-30"}, nil},
		{"selected file and folder with ~", "v", "/T~v", "/T", of(modded, 2, 3, 6), []string{"T/S/g-50", "T/S/q~r", "T/x~y-20"}, nil},
		{"selection today: /<id>/T~arch?paths=", "v", "/T", "/T", of(plain, 0, 4, 5), []string{"T/S/E", "T/a-100"}, nil},
		// A single-file torrent: its only file has no "/".
		{"single-file torrent: /<id>/~v~arch", "v", "/~v", "/", []string{"/deadbeef/s-70~v" + q}, nil, single},
		{"single-file torrent today: /<id>/~arch", "v", "/", "/", []string{"/deadbeef/s-70" + q}, nil, single},
	}
	for _, format := range []string{formatZip, formatTar} {
		for _, c := range cases {
			t.Run(format+"/"+c.name, func(t *testing.T) {
				allowed, err := parseSourceMods(c.allow)
				if err != nil {
					t.Fatal(err)
				}
				u := newUpstream(0)
				defer u.srv.Close()
				var mu sync.Mutex
				var seen []string
				thp := asThp(u.srv.Config.Handler)
				rec := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					seen = append(seen, r.RequestURI)
					mu.Unlock()
					thp.ServeHTTP(w, r)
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
					web.allowedMods = allowed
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
						// Without mods: X-Path as thp sends it for /<id>/<dir>~arch.
						twin, _ := get(c.xOrigin, rng, pf)
						if !bytes.Equal(w.Body.Bytes(), twin.Body.Bytes()) {
							t.Errorf("range %q prefetch %d: the archive differs from the one read without mods", rng, pf.Depth)
						}
						for _, h := range []string{"Content-Length", "Content-Range", "Etag"} {
							if w.Header().Get(h) != twin.Header().Get(h) {
								t.Errorf("range %q prefetch %d: %s %q, without mods %q", rng, pf.Depth, h, w.Header().Get(h), twin.Header().Get(h))
							}
						}
					}
				}
			})
		}
	}
}

// ARCHIVE_SOURCE_MODS takes thp's mod names alone: a name with an extra, a
// path, a "~" or nothing at all would be passed on as is, so it stops the
// start instead.
func TestParseSourceMods(t *testing.T) {
	for v, want := range map[string][]string{"": nil, "v": {"v"}, "a,v": {"a", "v"}, "link-seeder,v": {"link-seeder", "v"}} {
		if got, err := parseSourceMods(v); err != nil || !slices.Equal(got, want) {
			t.Errorf("parseSourceMods(%q) = %q, %v; want %q", v, got, err, want)
		}
	}
	for _, v := range []string{"v:1", "v/x", "~v", "v,", ",v", "v,,a", " v", "V", "v?x", "v%7E"} {
		if got, err := parseSourceMods(v); err == nil {
			t.Errorf("parseSourceMods(%q) = %q, want an error", v, got)
		}
	}
}

// The request's mods, which its log line names, are only those its reads go
// through: none without X-Origin-Path, nor under one holding "~", whose
// every file has "~" in its path.
func TestRequestMods(t *testing.T) {
	for _, c := range []struct{ xPath, xOrigin, want string }{
		{"/T~v", "/T", "~v"},
		{"/~v", "/", "~v"},
		{"~v", "", ""},
		{"/T~~v", "/T~", ""},
		{"/T~zz~v", "/T~zz", ""},
	} {
		if got := requestMods(c.xPath, c.xOrigin, []string{"v"}); got != c.want {
			t.Errorf("requestMods(%q, %q) = %q, want %q", c.xPath, c.xOrigin, got, c.want)
		}
	}
}

// A read through the mods is the file's plain URL with the mods right
// before "?", which thp parses back to the file's path and the mods: the
// path's escaping hides no "~" in it, nor "/" or "?". A path with "~"
// stays plain, its "~v" ending included; so does every URL without mods.
func TestSourceModsURL(t *testing.T) {
	var none *sourceMods
	for _, base := range []string{"http://thp", "http://h/p~v"} {
		for _, p := range []string{"s-70", "T/a-100", "T/d #1%/c #%-30", "T/q?r/s&t=u#v", "T/a~v", "T/x~y-20", "T/x~v/y", "~v", "T~v/f", "a~a~v"} {
			plain := fileURL(base, "deadbeef", p, "tok", "k")
			if got, ok := none.url(plain); got != plain || ok {
				t.Errorf("nil: url(%q) = %q, %v", plain, got, ok)
			}
			for _, mods := range []string{"~v", "~a~v"} {
				got, ok := (&sourceMods{mods: mods}).url(plain)
				if strings.Contains(p, "~") {
					if got != plain || ok {
						t.Errorf("%s: url(%q) = %q, %v; want it unchanged", mods, plain, got, ok)
					}
					continue
				}
				u, err := url.Parse(got)
				pu, _ := url.Parse(plain)
				if !ok || err != nil || u.Path != pu.Path+mods || u.RawQuery != pu.RawQuery || u.Host != pu.Host {
					t.Errorf("%s: url(%q) = %q, %v; thp reads path %q query %q", mods, plain, got, ok, u.Path, u.RawQuery)
				}
			}
		}
	}
}

// modUpstream stands in for thp with the ~v mod in front of plain: a read
// through ~v is answered as fail says for its method (a status, -1 to drop
// the connection, 0 to let plain answer), every other read by plain. reqs
// logs every request and failed each failed ~v read once (a transport retry
// repeats it), as "METHOD URI Range".
type modUpstream struct {
	srv    *httptest.Server
	mu     sync.Mutex
	reqs   []string
	failed []string
}

// modded reports whether a request URI is a read through ~v.
func modded(uri string) bool { return strings.Contains(uri, "~v?") }

func newModUpstream(plain http.Handler, fail func(method string) int) *modUpstream {
	u := &modUpstream{}
	thp := asThp(plain)
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := r.Method + " " + r.RequestURI + " " + r.Header.Get("Range")
		code := 0
		if modded(r.RequestURI) {
			code = fail(r.Method)
		}
		u.mu.Lock()
		u.reqs = append(u.reqs, req)
		if code != 0 && !slices.Contains(u.failed, req) {
			u.failed = append(u.failed, req)
		}
		u.mu.Unlock()
		switch {
		case code > 0:
			w.WriteHeader(code)
		case code < 0:
			conn, _, _ := w.(http.Hijacker).Hijack()
			_ = conn.Close()
		default:
			thp.ServeHTTP(w, r)
		}
	}))
	return u
}

func (u *modUpstream) take() (reqs, failed []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	reqs, failed = u.reqs, u.failed
	u.reqs, u.failed = nil, nil
	return reqs, failed
}

// modWeb is a handler with v in ARCHIVE_SOURCE_MODS.
func modWeb(u *modUpstream, files fixedFiles) *Web {
	web := newTestWeb(&upstream{srv: u.srv}, files)
	web.allowedMods = []string{"v"}
	return web
}

// logHook records the standard logger's entries until the test ends.
func logHook(t *testing.T) *logtest.Hook {
	old := log.StandardLogger().ReplaceHooks(make(log.LevelHooks))
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(old) })
	return logtest.NewGlobal()
}

func warnings(h *logtest.Hook) (w []*log.Entry) {
	for _, e := range h.AllEntries() {
		if e.Level == log.WarnLevel {
			w = append(w, e)
		}
	}
	return w
}

func fallbacks(label string) float64 {
	return testutil.ToFloat64(sourceModsFallbacks.WithLabelValues(label))
}

// When Vault's mod does not answer with Vault's copy, thp reads the file
// from itself as an external caller, and its session limiter answers the
// archive's sixth big file with 429. A read through the mods that fails
// before its first byte is made again without them, on the seeder as an
// archive without mods reads it, and so is every read of the request after
// it: the probe's, the CRC gap's, prefetches and live reads alike. The
// archive is the one read without mods; each fallback is one warning with
// the status alone, and one count.
func TestHandler_SourceModsFallBack(t *testing.T) {
	files := filesNamed("T/a-100", "T/x~y-20", "T/b-50", "T/S/c-60", "T/d-30", "T/e-40")
	const depth = 3
	cases := []struct {
		name string
		fail map[string]int // by method, see modUpstream
		// label is the count's, status the warning's.
		label, status string
	}{
		{"GET 429", map[string]int{http.MethodGet: 429}, "4xx", "429"},
		{"GET 404", map[string]int{http.MethodGet: 404}, "4xx", "404"},
		{"GET 502", map[string]int{http.MethodGet: 502}, "5xx", "502"},
		{"GET dropped", map[string]int{http.MethodGet: -1}, "error", "error"},
		{"HEAD and GET 429", map[string]int{http.MethodHead: 429, http.MethodGet: 429}, "4xx", "429"},
		// The plain probe decides: the archive is served, not refused with
		// the mod's 403.
		{"HEAD and GET 403", map[string]int{http.MethodHead: 403, http.MethodGet: 403}, "4xx", "403"},
	}
	hook := logHook(t)
	for _, format := range []string{formatZip, formatTar} {
		for _, c := range cases {
			t.Run(format+"/"+c.name, func(t *testing.T) {
				plain := newUpstream(0)
				defer plain.srv.Close()
				u := newModUpstream(plain.srv.Config.Handler, func(m string) int { return c.fail[m] })
				defer u.srv.Close()
				get := func(xPath, rng string, pf PrefetchConfig) *httptest.ResponseRecorder {
					t.Helper()
					web := modWeb(u, files)
					web.prefetch = pf
					r := archiveRequest(context.Background(), "x."+format)
					r.Header.Set("X-Token", "tok")
					r.Header.Set("X-Path", xPath)
					r.Header.Set("X-Origin-Path", "/T")
					if rng != "" {
						r.Header.Set("Range", rng)
					}
					w := httptest.NewRecorder()
					web.ServeHTTP(w, r)
					return w
				}
				for _, rng := range []string{"", "bytes=150-", "bytes=600-1100", "bytes=-40"} {
					for _, pf := range []PrefetchConfig{{}, {Depth: depth, MaxFile: 2000, Budget: 1 << 20}} {
						if pf.Depth > 0 && rng == "bytes=600-1100" {
							// Prefetches past a window's end outlive the
							// request here (a recorder's context is never
							// canceled) and race the counts below. A window
							// to the archive's end waits for each it starts.
							continue
						}
						twin := get("/T", rng, pf)
						u.take()
						hook.Reset()
						counted := fallbacks(c.label)
						w := get("/T~v", rng, pf)
						reqs, failed := u.take()
						at := fmt.Sprintf("range %q prefetch %d", rng, pf.Depth)

						if w.Code != twin.Code || (w.Code != http.StatusOK && w.Code != http.StatusPartialContent) {
							t.Fatalf("%s: status %d, without mods %d", at, w.Code, twin.Code)
						}
						if !bytes.Equal(w.Body.Bytes(), twin.Body.Bytes()) {
							t.Errorf("%s: the archive differs from the one read without mods", at)
						}
						for _, h := range []string{"Content-Length", "Content-Range", "Etag"} {
							if w.Header().Get(h) != twin.Header().Get(h) {
								t.Errorf("%s: %s %q, without mods %q", at, h, w.Header().Get(h), twin.Header().Get(h))
							}
						}
						if rng == "" && len(failed) == 0 {
							t.Fatalf("%s: no read failed through ~v, the fixture is not exercised (upstream saw %q)", at, reqs)
						}
						if got := fallbacks(c.label) - counted; got != float64(len(failed)) {
							t.Errorf("%s: source_mods_fallbacks_total{%s} +%v, want +%d (%q)", at, c.label, got, len(failed), failed)
						}
						warns := warnings(hook)
						if len(warns) != len(failed) {
							t.Errorf("%s: %d warnings for %d fallbacks", at, len(warns), len(failed))
						}
						for _, e := range warns {
							if len(e.Data) != 1 || e.Data["status"] != c.status || strings.ContainsAny(e.Message, "/?") {
								t.Errorf("%s: warning %q %v, want the status %s and nothing else", at, e.Message, e.Data, c.status)
							}
						}
						// Sticky: past the first failure, a read goes plain
						// at once. Live reads are sequential, so nothing
						// goes through ~v after it but the transport's
						// retries of that very read (a dropped connection
						// is retried on each reused one); the mod fails
						// every ~v read, so excluding the failed ones would
						// pass a fallback per read. Only the prefetches
						// started before it may still go through ~v.
						if first := slices.IndexFunc(reqs, func(r string) bool { return slices.Contains(failed, r) }); pf.Depth == 0 && first >= 0 {
							rest := reqs[first+1:]
							for len(rest) > 0 && rest[0] == reqs[first] {
								rest = rest[1:]
							}
							for _, r := range rest {
								if modded(r) {
									t.Errorf("%s: %q went through ~v after %q failed", at, r, reqs[first])
								}
							}
						} else if pf.Depth > 0 && len(failed) > 1+depth {
							t.Errorf("%s: %d reads failed through ~v, want at most the live one and %d prefetches: %q", at, len(failed), depth, failed)
						}
						if slices.ContainsFunc(failed, func(r string) bool { return strings.HasPrefix(r, http.MethodHead) }) &&
							slices.ContainsFunc(reqs, func(r string) bool { return strings.HasPrefix(r, http.MethodGet) && modded(r) }) {
							t.Errorf("%s: the probe fell back, and a GET still went through ~v: %q", at, reqs)
						}
					}
				}
			})
		}
	}
}

// The probe's refusal is the plain read's when the read through the mods
// fails: the mod's 429 is no refusal, the seeder's 403 is.
func TestHandler_SourceModsProbeFallbackRefuses(t *testing.T) {
	plain := newStatusUpstream(http.StatusForbidden, 0)
	defer plain.srv.Close()
	u := newModUpstream(plain.srv.Config.Handler, func(string) int { return http.StatusTooManyRequests })
	defer u.srv.Close()
	for _, format := range []string{formatZip, formatTar} {
		refused, counted := refusedCount(http.StatusForbidden), fallbacks("4xx")
		r := archiveRequest(context.Background(), "x."+format)
		r.Header.Set("X-Path", "/T~v")
		r.Header.Set("X-Origin-Path", "/T")
		w := httptest.NewRecorder()
		modWeb(u, filesNamed("T/a-100", "T/b-50")).ServeHTTP(w, r)
		reqs, _ := u.take()
		if w.Code != http.StatusForbidden {
			t.Errorf("%s: status %d, want the seeder's 403 (upstream saw %q)", format, w.Code, reqs)
		}
		if len(reqs) != 2 || !strings.HasPrefix(reqs[0], "HEAD /deadbeef/T%2Fa-100~v?") || !strings.HasPrefix(reqs[1], "HEAD /deadbeef/T%2Fa-100?") {
			t.Errorf("%s: upstream saw %q, want the probe through ~v, then plain, and nothing else", format, reqs)
		}
		if got := refusedCount(http.StatusForbidden) - refused; got != 1 {
			t.Errorf("%s: archives_refused_total{403} +%v, want +1", format, got)
		}
		if got := fallbacks("4xx") - counted; got != 1 {
			t.Errorf("%s: source_mods_fallbacks_total{4xx} +%v, want +1", format, got)
		}
	}
}

// The probe's answer is kept under the URL it asked first: the mods' answer
// is not the plain read's, nor the other way round.
func TestHandler_SourceModsProbeKeptApart(t *testing.T) {
	plain := newStatusUpstream(http.StatusForbidden, 0)
	defer plain.srv.Close()
	u := newModUpstream(plain.srv.Config.Handler, func(string) int { return http.StatusOK })
	defer u.srv.Close()
	web := modWeb(u, filesNamed("T/a-100", "T/b-50"))
	for i, c := range []struct {
		xPath string
		code  int
	}{{"/T~v", http.StatusOK}, {"/T", http.StatusForbidden}, {"/T~v", http.StatusOK}} {
		r := archiveRequest(context.Background(), "x.zip")
		r.Header.Set("X-Path", c.xPath)
		r.Header.Set("X-Origin-Path", "/T")
		w := httptest.NewRecorder()
		web.ServeHTTP(w, r)
		if w.Code != c.code {
			t.Errorf("request %d, X-Path %s: status %d, want %d", i, c.xPath, w.Code, c.code)
		}
	}
}

// Each of the probe's reads waits probeTimeout of its own: thp's limiter
// holds its 429 for seconds, and a read through the mods that fails late,
// or not at all, must still leave the plain read, which decides, time to
// answer.
func TestHandler_SourceModsProbeFallbackHasItsOwnTimeout(t *testing.T) {
	defer func(d time.Duration) { probeTimeout = d }(probeTimeout)
	probeTimeout = time.Second
	for _, c := range []struct {
		name string
		hold time.Duration // before the mod's 429
	}{{"late 429", 600 * time.Millisecond}, {"no answer", 1500 * time.Millisecond}} {
		t.Run(c.name, func(t *testing.T) {
			plain := newStatusUpstream(http.StatusForbidden, 600*time.Millisecond)
			defer plain.srv.Close()
			u := newModUpstream(plain.srv.Config.Handler, func(string) int {
				time.Sleep(c.hold)
				return http.StatusTooManyRequests
			})
			defer u.srv.Close()
			r := archiveRequest(context.Background(), "x.zip")
			r.Header.Set("X-Path", "/T~v")
			r.Header.Set("X-Origin-Path", "/T")
			w := httptest.NewRecorder()
			modWeb(u, filesNamed("T/a-100")).ServeHTTP(w, r)
			if w.Code != http.StatusForbidden {
				t.Errorf("status %d, want the seeder's 403 within its own probeTimeout", w.Code)
			}
		})
	}
}

// A read cut by the client leaving is not the mods' failure: it is neither
// retried nor counted.
func TestHandler_SourceModsClientGoneIsNoFallback(t *testing.T) {
	plain := newUpstream(0)
	defer plain.srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	u := newModUpstream(plain.srv.Config.Handler, func(m string) int {
		if m == http.MethodGet {
			cancel() // the client leaves while the read is under way
			return http.StatusTooManyRequests
		}
		return 0
	})
	defer u.srv.Close()
	hook := logHook(t)
	counted := fallbacks("4xx") + fallbacks("5xx") + fallbacks("error")
	r := archiveRequest(ctx, "x.zip")
	r.Header.Set("X-Path", "/T~v")
	r.Header.Set("X-Origin-Path", "/T")
	modWeb(u, filesNamed("T/a-100", "T/b-50")).ServeHTTP(httptest.NewRecorder(), r)
	reqs, _ := u.take()
	if got := fallbacks("4xx") + fallbacks("5xx") + fallbacks("error") - counted; got != 0 {
		t.Errorf("source_mods_fallbacks_total +%v, want +0", got)
	}
	if w := warnings(hook); len(w) != 0 {
		t.Errorf("warnings %v, want none", w)
	}
	if slices.ContainsFunc(reqs, func(r string) bool { return strings.HasPrefix(r, "GET") && !modded(r) }) {
		t.Errorf("upstream saw a plain GET: %q", reqs)
	}
}
