package s3api

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/util"
	util_http "github.com/seaweedfs/seaweedfs/weed/util/http"
)

type streamDst struct {
	contentLength    int64
	transferEncoding string
	bodyLen          int64
	partSHA          []byte
	calls            int32
}

func newStreamDst(t *testing.T) (*httptest.Server, *streamDst) {
	t.Helper()
	rec := &streamDst{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&rec.calls, 1)
		rec.contentLength = r.ContentLength
		if len(r.TransferEncoding) > 0 {
			rec.transferEncoding = r.TransferEncoding[0]
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rec.bodyLen = int64(len(raw))
		req, _ := http.NewRequest(http.MethodPost, "/", bytes.NewReader(raw))
		req.Header = r.Header.Clone()
		mr, err := req.MultipartReader()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		part, err := mr.NextPart()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rec.partSHA, err = io.ReadAll(part)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"size":1}`)
	}))
	return srv, rec
}

func newStreamSrc(t *testing.T, wire []byte, gzipped bool, withLength bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gzipped {
			w.Header().Set("Content-Encoding", "gzip")
		}
		if withLength {
			w.Header().Set("Content-Length", strconv.Itoa(len(wire)))
		} else {
			w.Header().Set("Transfer-Encoding", "chunked")
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(wire)
	}))
}

func assignTo(t *testing.T, srv *httptest.Server) *filer_pb.AssignVolumeResponse {
	t.Helper()
	host, err := neturl(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &filer_pb.AssignVolumeResponse{
		FileId:   "7,streamtest",
		Location: &filer_pb.Location{Url: host, PublicUrl: host},
	}
}

func TestStreamCopyChunkRange_DestinationPostCarriesContentLength(t *testing.T) {
	util_http.InitGlobalHttpClient()
	payload := bytes.Repeat([]byte("seaweed"), 4096)
	src := newStreamSrc(t, payload, false, true)
	defer src.Close()
	dst, rec := newStreamDst(t)
	defer dst.Close()

	s3a := &S3ApiServer{}
	err := s3a.streamCopyChunkRange(context.Background(), []string{src.URL + "/7,src"}, "7,src",
		0, int64(len(payload)), true, assignTo(t, dst), nil, "")
	if err != nil {
		t.Fatalf("stream copy: %v", err)
	}
	if !bytes.Equal(rec.partSHA, payload) {
		t.Fatalf("destination received %d bytes of part data, want %d", len(rec.partSHA), len(payload))
	}
	if rec.transferEncoding == "chunked" {
		t.Fatalf("destination POST was chunked; the volume server cannot size a chunked upload")
	}
	if rec.contentLength != rec.bodyLen {
		t.Fatalf("destination POST Content-Length %d, body was %d bytes", rec.contentLength, rec.bodyLen)
	}
}

func TestStreamCopyChunkRange_GzipPassThroughCarriesCompressedLength(t *testing.T) {
	util_http.InitGlobalHttpClient()
	var wire bytes.Buffer
	zw := gzip.NewWriter(&wire)
	_, _ = zw.Write(bytes.Repeat([]byte("compressible "), 8192))
	_ = zw.Close()
	src := newStreamSrc(t, wire.Bytes(), true, true)
	defer src.Close()
	dst, rec := newStreamDst(t)
	defer dst.Close()

	s3a := &S3ApiServer{}
	err := s3a.streamCopyChunkRange(context.Background(), []string{src.URL + "/7,src"}, "7,src",
		0, int64(wire.Len()*4), true, assignTo(t, dst), nil, "")
	if err != nil {
		t.Fatalf("stream copy: %v", err)
	}
	if !bytes.Equal(rec.partSHA, wire.Bytes()) {
		t.Fatalf("destination did not receive the compressed wire bytes verbatim")
	}
	if rec.contentLength != rec.bodyLen {
		t.Fatalf("destination POST Content-Length %d, body was %d bytes", rec.contentLength, rec.bodyLen)
	}
}

func TestStreamCopyChunkRange_UnsizedSourceStillCopies(t *testing.T) {
	util_http.InitGlobalHttpClient()
	payload := bytes.Repeat([]byte("x"), 100000)
	src := newStreamSrc(t, payload, false, false)
	defer src.Close()
	dst, rec := newStreamDst(t)
	defer dst.Close()

	s3a := &S3ApiServer{}
	err := s3a.streamCopyChunkRange(context.Background(), []string{src.URL + "/7,src"}, "7,src",
		0, int64(len(payload)), false, assignTo(t, dst), nil, "")
	if err != nil {
		t.Fatalf("stream copy: %v", err)
	}
	if !bytes.Equal(rec.partSHA, payload) {
		t.Fatalf("destination received %d bytes of part data, want %d", len(rec.partSHA), len(payload))
	}
	if rec.contentLength > 0 && rec.contentLength != rec.bodyLen {
		t.Fatalf("destination POST Content-Length %d, body was %d bytes", rec.contentLength, rec.bodyLen)
	}
}

func TestStreamCopyChunkRangeFsync(t *testing.T) {
	util_http.InitGlobalHttpClient()
	payload := bytes.Repeat([]byte("copy data"), 512)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer source.Close()

	for _, tc := range []struct {
		name      string
		fsync     bool
		wantQuery string
		status    int
		wantErr   bool
	}{
		{"without sync", false, "", http.StatusCreated, false},
		{"durable copy", true, "true", http.StatusCreated, false},
		{"durable write fails", true, "true", http.StatusInternalServerError, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.URL.Query().Get("fsync"); got != tc.wantQuery {
					t.Errorf("upload fsync=%q, want %q", got, tc.wantQuery)
				}
				reader, err := r.MultipartReader()
				if err != nil {
					t.Error(err)
					http.Error(w, "invalid upload", http.StatusBadRequest)
					return
				}
				part, err := reader.NextPart()
				if err != nil {
					t.Error(err)
					http.Error(w, "missing data", http.StatusBadRequest)
					return
				}
				data, err := io.ReadAll(part)
				if err != nil || !bytes.Equal(data, payload) {
					t.Errorf("copied payload differs: %v", err)
				}
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprintf(w, `{"size":%d}`, len(payload))
			}))
			defer destination.Close()
			assign := &filer_pb.AssignVolumeResponse{
				FileId:   "1,test",
				Location: &filer_pb.Location{Url: strings.TrimPrefix(destination.URL, "http://")},
				Fsync:    tc.fsync,
			}
			err := (&S3ApiServer{}).streamCopyChunkRange(context.Background(), []string{source.URL},
				assign.FileId, 0, int64(len(payload)), true, assign, nil, "")
			if (err != nil) != tc.wantErr {
				t.Fatalf("stream copy error=%v, wantErr=%v", err, tc.wantErr)
			}
		})
	}
}

func TestStreamCopyChunkRangeFallsBackToNextReplica(t *testing.T) {
	util_http.InitGlobalHttpClient()
	payload := bytes.Repeat([]byte("copy data"), 512)
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer healthy.Close()
	missing := httptest.NewServer(http.NotFoundHandler())
	defer missing.Close()
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "disk error", http.StatusInternalServerError)
	}))
	defer failing.Close()
	down := httptest.NewServer(http.NotFoundHandler())
	downURL := down.URL
	down.Close()
	short := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(payload)/2))
		_, _ = w.Write(payload[:len(payload)/2])
	}))
	defer short.Close()

	for _, tc := range []struct {
		name      string
		sources   []string
		wantErr   string
		wantWrite bool
	}{
		{"first replica misses the needle", []string{missing.URL, healthy.URL}, "", true},
		{"first replica errors", []string{failing.URL, healthy.URL}, "", true},
		{"first replica is down", []string{downURL, healthy.URL}, "", true},
		{"healthy replica is last of three", []string{missing.URL, downURL, healthy.URL}, "", true},
		{"first replica serves a shorter needle", []string{short.URL, healthy.URL}, "", true},
		{"only replica serves a shorter needle", []string{short.URL}, fmt.Sprintf("of %d bytes", len(payload)), false},
		{"no replica has the needle", []string{missing.URL, missing.URL}, "404", false},
		{"no source location", nil, "no source location", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var uploads int
			destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				uploads++
				reader, err := r.MultipartReader()
				if err != nil {
					t.Error(err)
					http.Error(w, "invalid upload", http.StatusBadRequest)
					return
				}
				part, err := reader.NextPart()
				if err != nil {
					t.Error(err)
					http.Error(w, "missing data", http.StatusBadRequest)
					return
				}
				data, err := io.ReadAll(part)
				if err != nil || !bytes.Equal(data, payload) {
					t.Errorf("copied payload differs: %v", err)
				}
				w.WriteHeader(http.StatusCreated)
				_, _ = fmt.Fprintf(w, `{"size":%d}`, len(payload))
			}))
			defer destination.Close()
			assign := &filer_pb.AssignVolumeResponse{
				FileId:   "1,test",
				Location: &filer_pb.Location{Url: strings.TrimPrefix(destination.URL, "http://")},
			}
			err := (&S3ApiServer{}).streamCopyChunkRange(context.Background(), tc.sources,
				assign.FileId, 0, int64(len(payload)), true, assign, nil, "")
			if tc.wantErr == "" && err != nil {
				t.Fatalf("stream copy: %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("stream copy error=%v, want it to mention %q", err, tc.wantErr)
			}
			if wrote := uploads > 0; wrote != tc.wantWrite {
				t.Fatalf("destination uploads=%d, wantWrite=%v", uploads, tc.wantWrite)
			}
		})
	}
}

func TestDownloadChunkDataFallsBackToNextReplica(t *testing.T) {
	util_http.InitGlobalHttpClient()
	payload := bytes.Repeat([]byte("chunk"), 1024)
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(payload))
	}))
	defer healthy.Close()
	missing := httptest.NewServer(http.NotFoundHandler())
	defer missing.Close()
	truncated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[:len(payload)/2])
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				conn.Close()
			}
		}
	}))
	defer truncated.Close()
	short := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(payload[:len(payload)/2]))
	}))
	defer short.Close()

	s3a := &S3ApiServer{}
	for _, tc := range []struct {
		name    string
		sources []string
		wantErr bool
	}{
		{"first replica misses the needle", []string{missing.URL, healthy.URL}, false},
		{"first replica breaks off mid-chunk", []string{truncated.URL, healthy.URL}, false},
		{"first replica serves a shorter needle", []string{short.URL, healthy.URL}, false},
		{"only replica serves a shorter needle", []string{short.URL}, true},
		{"no replica has the needle", []string{missing.URL, missing.URL}, true},
		{"no source location", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := s3a.downloadChunkData(tc.sources, "1,test", 0, int64(len(payload)), nil)
			if (err != nil) != tc.wantErr {
				t.Fatalf("download error=%v, wantErr=%v", err, tc.wantErr)
			}
			if !tc.wantErr && !bytes.Equal(data, payload) {
				t.Fatalf("downloaded %d bytes that differ from the %d-byte chunk", len(data), len(payload))
			}
		})
	}
}

func TestDownloadChunkDataSkipsUndecryptableReplica(t *testing.T) {
	util_http.InitGlobalHttpClient()
	plaintext := bytes.Repeat([]byte("secret chunk"), 512)
	key := util.GenCipherKey()
	ciphertext, err := util.Encrypt(plaintext, key)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := util.Encrypt(plaintext, util.GenCipherKey())
	if err != nil {
		t.Fatal(err)
	}
	serve := func(data []byte) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
		}))
	}
	healthy := serve(ciphertext)
	defer healthy.Close()
	short := serve(ciphertext[:len(ciphertext)-7])
	defer short.Close()
	diverged := serve(foreign)
	defer diverged.Close()

	s3a := &S3ApiServer{}
	for _, tc := range []struct {
		name    string
		sources []string
		wantErr string
	}{
		{"first replica serves a shorter needle", []string{short.URL, healthy.URL}, ""},
		{"first replica serves a diverged needle", []string{diverged.URL, healthy.URL}, ""},
		{"only replica serves a shorter needle", []string{short.URL}, "do not decrypt"},
		{"no replica decrypts", []string{diverged.URL, short.URL}, "do not decrypt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := s3a.downloadChunkData(tc.sources, "1,test", 0, int64(len(plaintext)), key)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("download error=%v, want it to mention %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("download: %v", err)
			}
			if !bytes.Equal(data, ciphertext) {
				t.Fatalf("downloaded %d bytes that differ from the %d-byte ciphertext", len(data), len(ciphertext))
			}
		})
	}
}

func TestVolumeLocationUrls(t *testing.T) {
	got := volumeLocationUrls([]*filer_pb.Location{{Url: "a:8080"}, {Url: ""}, nil, {Url: "b:8080"}}, "3,01637037d6")
	want := []string{"http://a:8080/3,01637037d6", "http://b:8080/3,01637037d6"}
	if len(got) != len(want) {
		t.Fatalf("urls=%v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("urls=%v, want %v", got, want)
		}
	}
}

func TestStreamCopyChunkRange_ContentLocation(t *testing.T) {
	util_http.InitGlobalHttpClient()

	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "hello")
	}))
	defer src.Close()

	var got string
	dst := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Seaweed-Content-Location")
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"size":5}`)
	}))
	defer dst.Close()

	assign := &filer_pb.AssignVolumeResponse{
		FileId:   "3,01",
		Location: &filer_pb.Location{Url: strings.TrimPrefix(dst.URL, "http://")},
	}
	s3a := &S3ApiServer{}
	if err := s3a.streamCopyChunkRange(context.Background(), []string{src.URL}, "2,01", 0, 5, true, assign, nil, "/buckets/b/a b"); err != nil {
		t.Fatalf("stream copy: %v", err)
	}
	if got != "/buckets/b/a%20b" {
		t.Errorf("Seaweed-Content-Location = %q, want %q", got, "/buckets/b/a%20b")
	}
}
