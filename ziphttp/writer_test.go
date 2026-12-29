package ziphttp_test

import (
	"bytes"
	"context"
	"fmt"
	"github.com/webtor-io/torrent-archiver/ziphttp"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

var (
	data = []string{"abra", "cadabra"}
	l    = int64(239)
)

func getLen(s *httptest.Server, begin int64, end int64, data []string) int64 {
	return l
	// var buf bytes.Buffer
	// zw := zip.NewWriter(&buf, begin, end, s.Client())
	// var l int64
	// for _, d := range data {
	// 	zw.CreateHeader(&zip.FileHeader{
	// 		Name: d,
	// 	})
	// 	l += int64(len(d))
	// }
	// zw.Close()
	// l += int64(buf.Len())
	// return l
}

func getBytes(s *httptest.Server, begin int64, end int64, data []string) []byte {
	var buf bytes.Buffer
	zw := ziphttp.NewWriter(&buf, begin, end, s.Client(), nil)
	for _, d := range data {
		header := &ziphttp.FileHeader{
			Name:               d,
			URL:                s.URL + "/" + d,
			UncompressedSize64: uint64(len(d)),
		}
		header.SetMode(os.FileMode(int(0644)))
		zw.CreateHeader(context.Background(), header)
	}
	zw.Close()
	return buf.Bytes()
}

func testReadData(t *testing.T, b []byte, data []string) {
	testRead(t, b, []byte(strings.Join(data, "")))
}

func testRead(t *testing.T, b []byte, data []byte) {
	var wb bytes.Buffer
	r, err := ziphttp.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		log.Fatal(err)
	}
	for _, f := range r.File {
		rc, err := f.Open()
		if err != nil {
			log.Fatal(err)
		}
		io.Copy(&wb, rc)
	}
	if wb.String() != string(data) {
		t.Fatalf("Expected %s got %s", data, wb.Bytes())
	}
}

func testOffset(t *testing.T, s *httptest.Server, i int64, data []string, l int64) {
	b1 := getBytes(s, 0, i, data)
	if i+1 != int64(len(b1)) {
		t.Fatalf("Expected %d got %d", i+1, len(b1))
	}
	b2 := getBytes(s, i+1, -1, data)
	if l-i-1 != int64(len(b2)) {
		t.Fatalf("Expected %d got %d", l-i-1, len(b2))
	}
	b := append(b1, b2...)
	if l != int64(len(b)) {
		t.Fatalf("Expected %d got %d", l, len(b))
	}
	testReadData(t, b, data)
}

func runServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		data := []byte(strings.TrimPrefix(req.URL.String(), "/"))
		if req.Header.Get("Range") != "" {
			parts := strings.Split(strings.TrimPrefix(req.Header.Get("Range"), "bytes="), "-")
			begin, _ := strconv.Atoi(parts[0])
			end, _ := strconv.Atoi(parts[1])
			rw.Write(data[begin : end+1])
		} else {
			rw.Write(data)
		}
	}))
}

var zeros [1 << 20]byte

// sparseFile leaves runs of zeros as holes, so a 5 GB archive takes neither
// memory nor disk.
type sparseFile struct{ *os.File }

func (f sparseFile) Write(p []byte) (int, error) {
	if len(p) <= len(zeros) && bytes.Equal(p, zeros[:len(p)]) {
		_, err := f.Seek(int64(len(p)), io.SeekCurrent)
		return len(p), err
	}
	return f.File.Write(p)
}

func runGBServer(size int) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		f := zeros[:]
		for i := 0; i < size*1024; i++ {
			rw.Write(f)
		}
	}))
}

func TestWrite(t *testing.T) {
	s := runServer()
	defer s.Close()
	l := getLen(s, 0, -1, data)
	b := getBytes(s, 0, -1, data)
	if l != int64(len(b)) {
		t.Fatalf("Expected %d got %d", l, len(b))
	}
	testReadData(t, b, data)
}

func TestWriteWithOffsets(t *testing.T) {
	s := runServer()
	defer s.Close()
	l := getLen(s, 0, -1, data)
	for i := int64(0); i < l; i++ {
		testOffset(t, s, i, data, l)
	}
}

func TestWriteWithOffset33(t *testing.T) {
	s := runServer()
	defer s.Close()
	l := getLen(s, 0, -1, data)
	testOffset(t, s, 33, data, l)
}

func TestWriteWithOffset34(t *testing.T) {
	s := runServer()
	defer s.Close()
	l := getLen(s, 0, -1, data)
	testOffset(t, s, 34, data, l)
}

func Test5GBZipping(t *testing.T) {
	size := 5
	tmp, err := os.Create(filepath.Join(t.TempDir(), "5GB.zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer tmp.Close()
	s := runGBServer(size)
	defer s.Close()
	zw := ziphttp.NewWriter(sparseFile{tmp}, 0, -1, s.Client(), nil)
	header := &ziphttp.FileHeader{
		Name:               fmt.Sprintf("%vGB", size),
		URL:                s.URL,
		UncompressedSize64: uint64(size * 1024 * 1024 * 1024),
	}
	header.SetMode(os.FileMode(int(0644)))
	zw.CreateHeader(context.Background(), header)
	zw.Close()
	n, err := tmp.Seek(0, io.SeekCurrent)
	if err != nil {
		t.Fatal(err)
	}
	if n <= int64(header.UncompressedSize64) {
		t.Fatalf("the archive is %d bytes, less than its file", n)
	}
	r, err := ziphttp.NewReader(tmp, n)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range r.File {
		_, err := f.Open()
		if err != nil {
			t.Fatalf("Got error %v", err)
		}
	}
}

// The writer keeps every entry until Close for the central directory; the
// URL, which carries the user's token, must not stay with it — at a few
// hundred bytes per file it dominated memory of large-torrent requests.
func TestWriteDropsURLAfterEntry(t *testing.T) {
	s := runServer()
	defer s.Close()
	var buf bytes.Buffer
	// The window covers the first file only: one entry is fetched, the
	// other is skipped, and neither may keep its URL.
	zw := ziphttp.NewWriter(&buf, 0, 40, s.Client(), nil)
	for _, d := range data {
		h := &ziphttp.FileHeader{Name: d, URL: s.URL + "/" + d, UncompressedSize64: uint64(len(d))}
		if err := zw.CreateHeader(context.Background(), h); err != nil {
			t.Fatal(err)
		}
		if h.URL != "" {
			t.Errorf("%s: entry still holds its URL after CreateHeader", d)
		}
	}
	_ = zw.Close()
}
