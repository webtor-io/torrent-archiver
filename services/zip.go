package services

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/webtor-io/torrent-archiver/internal/fetch"

	"github.com/webtor-io/torrent-archiver/ziphttp"

	"github.com/pkg/errors"

	log "github.com/sirupsen/logrus"
)

type file struct {
	path     string
	size     uint64
	modified time.Time
}

type Zip struct {
	// files is the (possibly selection-filtered) list computed once by the
	// handler; Size and Write must consume the same slice so Content-Length
	// always matches the streamed bytes.
	files    []file
	infoHash string
	path     string
	baseURL  string
	token    string
	apiKey   string
	// vault, when non-nil, reads every file through thp's ~v mod (fileURL)
	// and falls back to the seeder (vaultReads).
	vault *vaultReads
	cl    *http.Client
	// crcs, when non-nil, lets resumed downloads keep correct central
	// directory checksums (see ziphttp.CRCResumer).
	crcs *CRCStore
	// prefetch, when enabled, reads upcoming small files ahead of the
	// stream (see Prefetcher); zero value = off.
	prefetch PrefetchConfig
}

func (s *Zip) ContentType() string {
	return "application/zip"
}

func NewZip(cl *http.Client, files []file, infoHash string, path string, baseURL string, token string, apiKey string, vault *vaultReads, crcs *CRCStore) *Zip {
	return &Zip{
		files:    files,
		infoHash: infoHash,
		path:     path,
		baseURL:  baseURL,
		token:    token,
		apiKey:   apiKey,
		vault:    vault,
		cl:       cl,
		crcs:     crcs,
	}
}

func (s *Zip) url(path string) string {
	return fileURL(s.baseURL, s.infoHash, path, s.vault != nil, s.token, s.apiKey)
}

func (s *Zip) folderHeader(name string, modified time.Time) *ziphttp.FileHeader {
	return &ziphttp.FileHeader{
		Name:     name,
		Modified: modified,
	}
}

func (s *Zip) writeFile(ctx context.Context, zw *ziphttp.Writer, f file, fw *folderWalker, preseed map[string]uint32) error {
	err := fw.walk(f, func(name string) error {
		log.Debugf("adding folder=%s", name)
		return zw.CreateHeader(ctx, s.folderHeader(name, f.modified))
	})
	if err != nil {
		return err
	}
	// debug-level: per-file, fires once per archived entry — at info it was ~25 GB/day
	// of Loki ingest on a multi-thousand-file torrent. url omitted: it carries token+api-key.
	log.Debugf("adding file=%s", f.path)
	fh := &ziphttp.FileHeader{
		Name:               strings.TrimPrefix(f.path, s.path+"/"),
		URL:                s.url(f.path),
		UncompressedSize64: f.size,
		Modified:           f.modified,
		CRCKey:             f.path,
		// Cached full-file CRC pre-seeds the central directory entry for
		// files outside this request's window; the writer overrides it
		// whenever it observes the complete content itself.
		CRC32: preseed[f.path],
	}
	return zw.CreateHeader(ctx, fh)
}

// SetPrefetch enables read-ahead of upcoming small files for Write.
func (s *Zip) SetPrefetch(cfg PrefetchConfig) { s.prefetch = cfg }

func (s *Zip) Size(ctx context.Context) (size int64, err error) {
	var buf bytes.Buffer

	zw := ziphttp.NewWriter(&buf, 0, -1, nil, nil)
	fw := newFolderWalker(s.path)
	for _, f := range s.files {
		err = fw.walk(f, func(name string) error {
			return zw.CreateHeader(ctx, s.folderHeader(name, f.modified))
		})
		if err != nil {
			return 0, err
		}
		header := &ziphttp.FileHeader{
			Name:               strings.TrimPrefix(f.path, s.path+"/"),
			Method:             ziphttp.Store,
			UncompressedSize64: f.size,
			Modified:           f.modified,
		}
		cerr := zw.CreateHeader(ctx, header)
		if cerr != nil {
			err = cerr
			_ = zw.Close()
			return
		}

		size += int64(f.size)
	}
	_ = zw.Close()
	size += int64(buf.Len())
	return
}

// firstRead walks the entries as Write does, without the CRC store: it
// only changes which bytes of a file are read, not which file.
func (s *Zip) firstRead(ctx context.Context, start int64, end int64) *firstRead {
	fr := &firstRead{}
	zw := ziphttp.NewWriter(io.Discard, start, end, nil, nil)
	zw.SetFetcher(fr)
	fw := newFolderWalker(s.path)
	for _, f := range s.files {
		if s.writeFile(ctx, zw, f, fw, nil) != nil {
			break
		}
	}
	return fr.got()
}

func (s *Zip) Write(ctx context.Context, w io.Writer, start int64, end int64) error {
	var resumer ziphttp.CRCResumer
	preseed := map[string]uint32{}
	if s.crcs != nil {
		r := s.crcs.Resumer(s.infoHash)
		resumer = r
		// The central directory is only ever emitted by windows reaching
		// the archive's tail, and a window starting at 0 observes every
		// checksum itself — so the cache lookup is needed just for
		// resumed/ranged requests.
		if start > 0 {
			paths := make([]string, len(s.files))
			for i, f := range s.files {
				paths[i] = f.path
			}
			preseed = r.Preseed(ctx, paths)
		}
	}
	zw := ziphttp.NewWriter(w, start, end, s.cl, resumer)
	zw.SetFetcher(newFetcher(s.vault.wrap(fetch.HTTP{Client: s.cl}), s.prefetch, s.files, s.url))
	defer func(zw *ziphttp.Writer) {
		_ = zw.Close()
	}(zw)
	log.Infof("start building archive for path=%s infoHash=%s files=%d", s.path, s.infoHash, len(s.files))
	fw := newFolderWalker(s.path)
	for _, f := range s.files {
		err := s.writeFile(ctx, zw, f, fw, preseed)
		if err != nil {
			return errors.Wrapf(err, "failed to write %s", f.path)
		}
	}
	log.Infof("finish building archive for path=%s infoHash=%s", s.path, s.infoHash)
	return nil
}
