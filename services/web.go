package services

import (
	"context"
	"crypto/sha1"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/urfave/cli"
	cs "github.com/webtor-io/common-services"
	"github.com/webtor-io/lazymap"

	"github.com/webtor-io/torrent-archiver/internal/fetch"
)

type Web struct {
	host            string
	port            int
	apiKey          string
	apiSecret       string
	torrentProxyUrl string
	ln              net.Listener
	ts              fileSource
	cl              *http.Client
	crcs            *CRCStore
	prefetch        PrefetchConfig
	// refusals keeps upstream's answer to the probe of an archive's first
	// read (see refusal), keyed by that read's URL.
	refusals *lazymap.LazyMap[int]
	// gs drains in-flight requests on Close, up to WEB_SHUTDOWN_TIMEOUT,
	// instead of dropping them with the listener.
	gs *cs.GracefulServer
	// allowedMods is ARCHIVE_SOURCE_MODS: the mods an archive's files may
	// be read through (requestMods).
	allowedMods []string
}

const (
	webHostFlag         = "host"
	webPortFlag         = "port"
	apiKeyFlag          = "api-key"
	apiSecretFlag       = "api-secret"
	torrentProxyUrlFlag = "proxy-url"
	sourceModsFlag      = "archive-source-mods"
)

func NewWeb(c *cli.Context, ts *TorrentStore, cl *http.Client, crcs *CRCStore) (*Web, error) {
	mods, err := parseSourceMods(c.String(sourceModsFlag))
	if err != nil {
		return nil, err
	}
	return &Web{
		host:            c.String(webHostFlag),
		port:            c.Int(webPortFlag),
		ts:              ts,
		cl:              cl,
		crcs:            crcs,
		apiKey:          c.String(apiKeyFlag),
		apiSecret:       c.String(apiSecretFlag),
		torrentProxyUrl: c.String(torrentProxyUrlFlag),
		prefetch:        PrefetchConfigFromCLI(c),
		refusals:        newRefusals(refusalTTL, refusalCap),
		gs:              cs.NewGracefulServer(cs.ShutdownTimeout(c)),
		allowedMods:     mods,
	}, nil
}

// modNameRe is a mod name as thp's services.yaml keys them, every one of
// which it matches: no ":extra", no "/path", and raw-safe in a URL path.
var modNameRe = regexp.MustCompile(`^[a-z0-9-]+$`)

// parseSourceMods reads ARCHIVE_SOURCE_MODS, comma-separated mod names. A
// name that is not one stops the start: passed on as is, "v:1" would be
// thp's ~v with an extra, and an empty name would let "~~v" through.
func parseSourceMods(v string) ([]string, error) {
	if v == "" {
		return nil, nil
	}
	names := strings.Split(v, ",")
	for _, n := range names {
		if !modNameRe.MatchString(n) {
			return nil, errors.Errorf("%s: %q is not a mod name (a-z, 0-9, -)", sourceModsFlag, n)
		}
	}
	return names, nil
}

// requestMods returns the source mods of a request: the mods thp strips
// from X-Origin-Path only, which every file of the archive is then read
// through. X-Path must be X-Origin-Path followed by one or more "~<name>",
// each name in allowed; anything else has none and reads as without mods,
// never a 400. Raw headers: X-Origin-Path defaults to "/" only afterwards.
// rest-api puts thp's ~v (Vault's mod, url-import P3) right before ~arch
// for a directory of a torrent Vault holds whole: <dir>~v~arch.
//
// An allowlist, not any mod thp knows: a mod is a service the read is
// handed to, and a crafted <dir>~hls~arch would have the archiver start
// transcoding every file of the directory internally, past thp's session
// limiter. Only mods that return a file's bytes unchanged may be listed.
//
// A "~<name>" inside the directory's path is no mod here (it is not at the
// end of X-Path), but a directory whose own name ends with one is: thp
// parses /<id>/D~v~arch/... to the same pair as D's ~v~arch (and archives
// D, its X-Origin-Path), so the two cannot be told apart.
//
// An X-Origin-Path with "~" has none either: every file under it has "~" in
// its path and is read plainly (sourceMods.url), so the request's log line
// would name mods no read goes through. thp parses /<id>/T~~v~arch to
// "/T~~v", "/T~".
func requestMods(xPath, xOrigin string, allowed []string) string {
	if xOrigin == "" || strings.Contains(xOrigin, "~") {
		return ""
	}
	rest, ok := strings.CutPrefix(xPath, xOrigin)
	names := strings.Split(rest, "~")
	if !ok || names[0] != "" {
		return ""
	}
	for _, n := range names[1:] {
		if !slices.Contains(allowed, n) {
			return ""
		}
	}
	return rest
}

func RegisterWebFlags(f []cli.Flag) []cli.Flag {
	return append(f,
		cli.StringFlag{
			Name:   webHostFlag,
			Usage:  "listening host",
			Value:  "",
			EnvVar: "WEB_HOST",
		},
		cli.IntFlag{
			Name:   webPortFlag,
			Usage:  "http listening port",
			Value:  8080,
			EnvVar: "WEB_PORT",
		},
		cli.StringFlag{
			Name:   apiKeyFlag,
			Usage:  "api key",
			EnvVar: "API_KEY",
		},
		cli.StringFlag{
			Name:   apiSecretFlag,
			Usage:  "api secret",
			EnvVar: "API_SECRET",
		},
		cli.StringFlag{
			Name:   torrentProxyUrlFlag,
			Usage:  "torrent proxy url",
			EnvVar: "TORRENT_PROXY_URL",
		},
		cli.StringFlag{
			Name:   sourceModsFlag,
			Usage:  "comma-separated thp mods an archive's files may be read through when the request names them right before ~arch; only mods that return a file's bytes unchanged (default: none)",
			EnvVar: "ARCHIVE_SOURCE_MODS",
		},
	)
}

const (
	// refusalTTL is how long a refusal is answered from memory: long
	// enough to absorb a download manager retrying every range at once,
	// short enough that a torrent upstream serves again is archived again
	// within a minute.
	refusalTTL = time.Minute
	// refusalCap bounds the memory: one entry per distinct first-read URL
	// probed within refusalTTL, each holding that URL (token included).
	refusalCap = 1000
)

// probeTimeout caps the silence each of the probe's reads adds before the
// status line: one read, or with source mods a read through them that
// failed and its plain retry, up to twice it. Past it the archive starts as it did
// before there was a probe. A var for the test.
var probeTimeout = 5 * time.Second

// refusedStatuses are upstream answers a retry does not change.
var refusedStatuses = []int{http.StatusForbidden, http.StatusNotFound, http.StatusUnavailableForLegalReasons}

func newRefusals(ttl time.Duration, capacity int) *lazymap.LazyMap[int] {
	return lazymap.New[int](&lazymap.Config{
		Expire:   ttl,
		Capacity: capacity,
		// lazymap runs at most Concurrency loads at once, 10 by default:
		// every archive start would queue behind ten slow probes.
		Concurrency: capacity,
	})
}

// refusal returns the status upstream refuses the window's first read with
// (refusedStatuses), or 0 to go ahead. The probe's answer is kept for
// refusalTTL under that read's URL: the token in it is what upstream
// decides on (a private torrent is refused to one user and served to its
// owner), and the path keeps a 404 for one file from refusing windows that
// never read it. Any other failure is neither kept nor a refusal: the
// archive starts as before, and a transient error stays transient.
//
// A HEAD (head) is answered from memory only. Probed on a miss, it would
// make the seeder load the torrent and keep its readahead for a client that
// may never GET (a link checker, a size query), where a HEAD otherwise
// touches no upstream. Its GET is probed anyway; an entry expiring between
// Status and Get costs one probe.
//
// With source mods, the answer is kept under the read through them, which
// is asked first: Vault's copy may be served where the seeder refuses. A
// probe through the mods that fails is made again without them, and the
// plain answer decides (sourceMods).
func (s *Web) refusal(ctx context.Context, z Archive, mods *sourceMods, begin, end int64, head bool) int {
	fr := z.firstRead(ctx, begin, end)
	if fr == nil {
		return 0
	}
	key, _ := mods.url(fr.url)
	if head {
		if st, ok := s.refusals.Status(key); !ok || st != lazymap.Done {
			return 0
		}
	}
	code, _ := s.refusals.Get(key, func() (int, error) { return s.probe(mods, fr) })
	return code
}

// probe asks upstream about the read with HEAD: the URL, token and Range
// of the GET Write would send, answered without a body and without waiting
// for the swarm. Off the request's context: concurrent requests for the
// same URL share it, and the one that started it may leave first.
func (s *Web) probe(mods *sourceMods, fr *firstRead) (int, error) {
	body, err := mods.wrap(probeHEAD{s.cl}).Fetch(context.Background(), fr.url, fr.begin, fr.end)
	if err == nil {
		_ = body.Close()
		refusalProbes.WithLabelValues(probeOK).Inc()
		return 0, nil
	}
	var fe *fetch.Error
	if errors.As(err, &fe) && slices.Contains(refusedStatuses, fe.Status) {
		refusalProbes.WithLabelValues(probeRefused).Inc()
		log.WithError(err).Info("upstream refuses the archive's first file, refusing the archive")
		return fe.Status, nil
	}
	// Off the request's context, only a read's own timeout ends it.
	outcome := probeError
	if errors.Is(err, context.DeadlineExceeded) {
		outcome = probeTimedOut
	}
	refusalProbes.WithLabelValues(outcome).Inc()
	log.WithError(err).WithField("outcome", outcome).Warn("refusal probe failed, starting the archive unprobed")
	return 0, err
}

// probeHEAD is the probe's read: a HEAD with probeTimeout of its own, so a
// read through the source mods that fails late (thp's limiter holds its 429
// for seconds) or not at all leaves its plain retry, which then decides, a
// whole one.
type probeHEAD struct{ cl *http.Client }

func (p probeHEAD) Fetch(ctx context.Context, url string, begin, end int64) (io.ReadCloser, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	// The probe closes the body unread.
	defer cancel()
	return fetch.HTTP{Client: p.cl, Method: http.MethodHead}.Fetch(ctx, url, begin, end)
}

// maxSelectedPaths bounds the ?paths= selection; a checked folder covers
// its whole subtree with a single path, and rest-api additionally caps the
// selection's encoded byte length, so a legitimate selection stays far
// below this.
const maxSelectedPaths = 1024

// parseSelectedPaths normalizes the repeated ?paths= query values into
// sorted torrent-rooted paths (no leading slash, as in metainfo file
// lists). Sorting makes the selection a set: the ETag and any downstream
// cache key stay identical however the client ordered the values. ok is
// false when the selection exceeds maxSelectedPaths or smuggles a NUL byte
// (which would alias distinct selections in the NUL-joined ETag).
func parseSelectedPaths(values []string) (selected []string, ok bool) {
	if len(values) > maxSelectedPaths {
		return nil, false
	}
	for _, v := range values {
		if strings.ContainsRune(v, 0) {
			return nil, false
		}
		v = strings.Trim(v, "/")
		if v == "" {
			continue
		}
		selected = append(selected, v)
	}
	sort.Strings(selected)
	return slices.Compact(selected), true
}

// parseRange interprets a Range header against the archive size and returns
// the inclusive byte window plus the response status. Only single ranges are
// honored; an absent, malformed, or multi-range header falls back to the full
// archive with 200 (RFC 7233 permits ignoring Range). A syntactically valid
// but unsatisfiable range yields 416.
func parseRange(rng string, size int64) (begin int64, end int64, status int) {
	begin, end, status = 0, size-1, http.StatusOK
	if rng == "" || !strings.HasPrefix(rng, "bytes=") {
		return
	}
	spec := strings.TrimPrefix(rng, "bytes=")
	if strings.Contains(spec, ",") {
		return
	}
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return
	}
	if parts[0] == "" {
		// suffix range: last N bytes
		n, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			return
		}
		if n <= 0 {
			return 0, size - 1, http.StatusRequestedRangeNotSatisfiable
		}
		if n > size {
			n = size
		}
		return size - n, size - 1, http.StatusPartialContent
	}
	b, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return
	}
	if b >= size {
		return 0, size - 1, http.StatusRequestedRangeNotSatisfiable
	}
	e := size - 1
	if parts[1] != "" {
		pe, perr := strconv.ParseInt(parts[1], 10, 64)
		if perr != nil || pe < b {
			return
		}
		if pe < e {
			e = pe
		}
	}
	return b, e, http.StatusPartialContent
}

// archiveFormat maps the requested filename to the archive format. Format
// is carried by the extension (rest-api names the archive <dir>.zip or
// <dir>.tar), so the proxy chain stays format-agnostic; zip is the default.
func archiveFormat(name string) string {
	if strings.HasSuffix(strings.ToLower(name), ".tar") {
		return formatTar
	}
	return formatZip
}

// Listen binds the web port. It runs before any servable starts: the probe
// answers Ready as soon as it listens, and a pod must not read Ready with
// its web port unbound.
func (s *Web) Listen() error {
	addr := fmt.Sprintf("%s:%d", s.host, s.port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return errors.Wrap(err, "failed to web listen to tcp connection")
	}
	s.ln = ln
	return nil
}

func (s *Web) Serve() error {
	if s.ln == nil {
		if err := s.Listen(); err != nil {
			return err
		}
	}
	mux := http.NewServeMux()
	mux.Handle("/", s)
	log.Infof("serving Web at %v", s.ln.Addr())
	return s.gs.Serve(&http.Server{Handler: mux}, s.ln)
}

// ServeHTTP is the archive endpoint. It is a method rather than a closure
// inside Serve so tests can drive it through httptest without a listener.
func (s *Web) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var err error
	infoHash := r.Header.Get("X-Info-Hash")
	if infoHash == "" && r.URL.Query().Get("infohash") != "" {
		infoHash = strings.ToLower(r.URL.Query().Get("infohash"))
	}

	if infoHash == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	// Before X-Origin-Path's default (requestMods). A read the mods fail is
	// made plainly (sourceMods).
	var mods *sourceMods
	m := requestMods(r.Header.Get("X-Path"), r.Header.Get("X-Origin-Path"), s.allowedMods)
	if m != "" {
		mods = &sourceMods{mods: m}
	}
	path := r.Header.Get("X-Origin-Path")
	if path == "" {
		path = "/"
	}
	path = strings.TrimLeft(path, "/")
	token := r.Header.Get("X-Token")
	if token == "" && s.apiSecret != "" {
		t := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{})
		token, err = t.SignedString([]byte(s.apiSecret))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	}
	if token == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	apiKey := r.Header.Get("X-Api-Key")
	if apiKey == "" && s.apiKey != "" {
		apiKey = s.apiKey
	}
	if apiKey == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	baseURL := r.Header.Get("X-Proxy-Url")
	if baseURL == "" && s.torrentProxyUrl != "" {
		baseURL = s.torrentProxyUrl
	}
	if baseURL == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	selected, ok := parseSelectedPaths(r.URL.Query()["paths"])
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	name := filepath.Base(r.URL.Path)
	format := archiveFormat(name)
	log.Infof("got request with infoHash=%s path=%s name=%s selected=%d mods=%q", infoHash, path, name, len(selected), m)

	// From here the request is an archive attempt and is accounted
	// for: the gauge spans the store lookup and Size as well, since
	// the request already holds resources during them. The 404/416
	// exits below are client-side mistakes, not archive outcomes,
	// and stay out of archives_total; so does a HEAD past Size (headers only)
	// and a refusal, which never started an archive (archives_refused_total).
	started := time.Now()
	archivesActive.Inc()
	defer archivesActive.Dec()

	// The file list is computed exactly once per request and shared by
	// Size and Write — resumable downloads issue many Range requests
	// and must never pay (or drift between) repeated filter passes.
	files, err := generateFileList(s.ts, infoHash, path, selected)
	if err != nil {
		log.WithError(err).Error("failed to generate file list")
		recordArchive(format, outcomeError, started)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	// A selection that intersects the torrent to nothing (stale link,
	// mistyped path) must not silently produce an empty archive.
	if len(selected) > 0 && len(files) == 0 {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	var z Archive
	if format == formatTar {
		t := NewTar(s.cl, files, infoHash, path, baseURL, token, apiKey, mods)
		t.SetPrefetch(s.prefetch)
		z = t
	} else {
		zp := NewZip(s.cl, files, infoHash, path, baseURL, token, apiKey, mods, s.crcs)
		zp.SetPrefetch(s.prefetch)
		z = zp
	}

	size, err := z.Size(r.Context())

	if err != nil {
		log.WithError(err).Error("failed to get archive size")
		recordArchive(format, outcomeError, started)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	begin, end, status := parseRange(r.Header.Get("Range"), size)

	// What upstream refuses (a blocked torrent, another user's private
	// one) is refused here, before the status line. Started as an archive,
	// it sent 206 and the first entry's header, failed on the first file,
	// and a download manager retried every range at once.
	if status != http.StatusRequestedRangeNotSatisfiable {
		if code := s.refusal(r.Context(), z, mods, begin, end, r.Method == http.MethodHead); code != 0 {
			archivesRefused.WithLabelValues(strconv.Itoa(code)).Inc()
			http.Error(w, http.StatusText(code), code)
			return
		}
	}

	w.Header().Set("Content-Type", z.ContentType())
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", name))
	w.Header().Set("Accept-Ranges", "bytes")
	// Selection participates in the ETag so differently-filtered
	// archives of the same path never validate against each other;
	// the no-selection ETag stays byte-identical to the old scheme.
	etagSrc := infoHash + path
	if len(selected) > 0 {
		etagSrc += "?paths=" + strings.Join(selected, "\x00")
	}
	w.Header().Set("Etag", fmt.Sprintf("\"%x\"", sha1.Sum([]byte(etagSrc))))
	w.Header().Set("Last-Modified", time.Unix(0, 0).Format(http.TimeFormat))

	if status == http.StatusRequestedRangeNotSatisfiable {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Length", fmt.Sprintf("%v", end-begin+1))
	if status == http.StatusPartialContent {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %v-%v/%v", begin, end, size))
		w.WriteHeader(status)
	}
	// HEAD stops at the headers. net/http silently discards body writes on
	// HEAD, so going on would build the whole archive and read every file
	// from upstream for a client that receives none of it. No archive
	// outcome either: nothing was downloaded.
	if r.Method == http.MethodHead {
		return
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}

	err = z.Write(r.Context(), &meteredWriter{w: w, c: bytesTotal.WithLabelValues(format)}, begin, end)
	outcome := archiveOutcome(r.Context(), err)
	recordArchive(format, outcome, started)
	if err != nil {
		// Response is already committed by the Flush above (status + headers
		// sent, body streaming), so we can't change the status code here —
		// a WriteHeader call now only logs "superfluous response.WriteHeader".
		// A client that hung up is the common case (most aborted
		// downloads) and no fault of ours, so it is not an error-level
		// event; the metric carries the split.
		entry := log.WithError(err).WithField("outcome", outcome)
		if outcome == outcomeClientGone {
			entry.Info("failed to write archive")
		} else {
			entry.Error("failed to write archive")
		}
		return
	}
}

// Close drains in-flight archive downloads (up to WEB_SHUTDOWN_TIMEOUT)
// instead of cutting them with the listener: an archive is one long
// response, and a pod that exits mid-stream leaves the client with a broken
// download. Clients that get cut at the deadline resume with a Range
// request. Close must run before the torrent-store and Redis clients the
// handlers use are closed.
func (s *Web) Close() {
	if s.gs != nil {
		s.gs.Close()
		return
	}
	if s.ln != nil {
		_ = s.ln.Close()
	}
}
