package s3api

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/operation"
	"github.com/seaweedfs/seaweedfs/weed/pb"
	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/s3api/s3_constants"
	"github.com/seaweedfs/seaweedfs/weed/security"
	"github.com/seaweedfs/seaweedfs/weed/util"
	util_http "github.com/seaweedfs/seaweedfs/weed/util/http"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// copyAssignFiler hands out destination assignments in order, repeating the
// last, and resolves every source volume to sources.
type copyAssignFiler struct {
	filer_pb.UnimplementedSeaweedFilerServer
	mu          sync.Mutex
	assignments []*filer_pb.AssignVolumeResponse
	assigned    int
	sources     []*filer_pb.Location
}

func (f *copyAssignFiler) AssignVolume(ctx context.Context, req *filer_pb.AssignVolumeRequest) (*filer_pb.AssignVolumeResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := min(f.assigned, len(f.assignments)-1)
	f.assigned++
	return f.assignments[i], nil
}

func (f *copyAssignFiler) LookupVolume(ctx context.Context, req *filer_pb.LookupVolumeRequest) (*filer_pb.LookupVolumeResponse, error) {
	resp := &filer_pb.LookupVolumeResponse{LocationsMap: map[string]*filer_pb.Locations{}}
	for _, vid := range req.VolumeIds {
		resp.LocationsMap[vid] = &filer_pb.Locations{Locations: f.sources}
	}
	return resp, nil
}

func startCopyAssignFiler(t *testing.T, impl *copyAssignFiler) pb.ServerAddress {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	filer_pb.RegisterSeaweedFilerServer(srv, impl)
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	return pb.ServerAddress(fmt.Sprintf("127.0.0.1:1.%d", lis.Addr().(*net.TCPAddr).Port))
}

// silentServer accepts connections and never answers, the way a volume
// server with a full upload admission or a stuck disk holds a request.
func silentServer(t *testing.T) (addr string, connections func() int) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := lis.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		lis.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			c.Close()
		}
	})
	return lis.Addr().String(), func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(conns)
	}
}

// chunkSource serves payload, honoring a Range header.
func chunkSource(t *testing.T, payload []byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start, end := int64(0), int64(len(payload)-1)
		if rng := r.Header.Get("Range"); rng != "" {
			fmt.Sscanf(rng, "bytes=%d-%d", &start, &end)
		}
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.WriteHeader(http.StatusOK)
		w.Write(payload[start : end+1])
	}))
	t.Cleanup(srv.Close)
	return srv
}

// chunkDestination accepts uploads and records the paths written.
func chunkDestination(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"size":1}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), paths...)
	}
}

// A stalled destination must trigger reassignment of the copied chunk.
func TestCopyChunkRangeMovesOffAStalledDestination(t *testing.T) {
	util_http.InitGlobalHttpClient()
	payload := []byte(strings.Repeat("checkpoint", 100<<10))
	src := chunkSource(t, payload)
	stalledAddr, stalledConnections := silentServer(t)
	healthy, healthyPaths := chunkDestination(t)
	healthyAddr := strings.TrimPrefix(healthy.URL, "http://")
	srcAddr := strings.TrimPrefix(src.URL, "http://")

	filer := &copyAssignFiler{
		assignments: []*filer_pb.AssignVolumeResponse{
			{FileId: "3,01637037d6", Location: &filer_pb.Location{Url: stalledAddr}},
			{FileId: "4,02637037d6", Location: &filer_pb.Location{Url: healthyAddr}},
		},
		sources: []*filer_pb.Location{{Url: srcAddr}},
	}
	s3a := &S3ApiServer{
		option: &S3ApiServerOption{
			Filers:         []pb.ServerAddress{startCopyAssignFiler(t, filer)},
			BucketsPath:    "/buckets",
			GrpcDialOption: grpc.WithTransportCredentials(insecure.NewCredentials()),
		},
		stalledServers: operation.NewStalledServers(operation.StalledServerTTL),
	}

	original := &filer_pb.FileChunk{FileId: "7,03637037d6", Offset: 0, Size: uint64(len(payload))}
	part := &filer_pb.FileChunk{FileId: original.FileId, Offset: 0, Size: original.Size}
	start := time.Now()
	dst, err := s3a.copySingleChunkForRangeWithContext(context.Background(), original, part, 0, int64(len(payload))-1, "/buckets/b/k")
	took := time.Since(start)
	require.NoError(t, err, "copy with one stalled destination took %v", took)
	require.Equal(t, "4,02637037d6", dst.FileId)
	require.Equal(t, []string{"/4,02637037d6"}, healthyPaths())
	require.GreaterOrEqual(t, stalledConnections(), 1, "the first attempt never reached the stalled server")
	require.Less(t, took, operation.UploadStallTimeout+operation.GatewayUploadResponseTimeout+5*time.Second)
}

// reassignCopyFiler hands out the destination volumes in turn, one per
// assignment (the last one again once they run out), and serves every source
// volume from src.
type reassignCopyFiler struct {
	filer_pb.UnimplementedSeaweedFilerServer
	src  string
	mu   sync.Mutex
	dsts []*copyVolume
	fids []string
}

func (f *reassignCopyFiler) AssignVolume(context.Context, *filer_pb.AssignVolumeRequest) (*filer_pb.AssignVolumeResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	dst := f.dsts[min(len(f.fids), len(f.dsts)-1)]
	fid := fmt.Sprintf("%d,01637037d6", 3+len(f.fids))
	f.fids = append(f.fids, fid)
	return &filer_pb.AssignVolumeResponse{FileId: fid, Location: &filer_pb.Location{Url: dst.host()}}, nil
}

func (f *reassignCopyFiler) LookupVolume(_ context.Context, req *filer_pb.LookupVolumeRequest) (*filer_pb.LookupVolumeResponse, error) {
	locations := map[string]*filer_pb.Locations{}
	for _, vid := range req.VolumeIds {
		locations[vid] = &filer_pb.Locations{Locations: []*filer_pb.Location{{Url: f.src}}}
	}
	return &filer_pb.LookupVolumeResponse{LocationsMap: locations}, nil
}

func (f *reassignCopyFiler) assigned() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.fids...)
}

type copyVolume struct {
	status       int
	outcome      string
	stallDeletes bool
	server       *httptest.Server
	released     chan struct{}
	mu           sync.Mutex
	uploads      []string
	deletes      []string
	stored       []byte
}

func newCopyVolume(t *testing.T, status int) *copyVolume {
	return startCopyVolume(t, &copyVolume{status: status})
}

func startCopyVolume(t *testing.T, v *copyVolume) *copyVolume {
	v.released = make(chan struct{})
	v.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fid := strings.TrimPrefix(r.URL.Path, "/")
		if r.Method == http.MethodDelete {
			v.mu.Lock()
			v.deletes = append(v.deletes, fid)
			v.mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			if v.stallDeletes {
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
				case <-v.released:
				}
			}
			return
		}
		body, _ := io.ReadAll(r.Body)
		v.mu.Lock()
		v.uploads = append(v.uploads, fid)
		v.stored = uploadedFile(r.Header.Get("Content-Type"), body)
		v.mu.Unlock()
		switch v.status {
		case 0:
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
		case http.StatusCreated:
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"size":%d}`, len(body))
		default:
			if v.outcome != "" {
				w.Header().Set(util_http.WriteOutcomeHeader, v.outcome)
			}
			http.Error(w, "refused", v.status)
		}
	}))
	t.Cleanup(v.server.Close)
	t.Cleanup(func() { close(v.released) })
	return v
}

func uploadedFile(contentType string, body []byte) []byte {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil
	}
	part, err := multipart.NewReader(bytes.NewReader(body), params["boundary"]).NextPart()
	if err != nil {
		return nil
	}
	data, err := io.ReadAll(part)
	if err != nil {
		return nil
	}
	if part.Header.Get("Content-Encoding") == "gzip" {
		if data, err = util.DecompressData(data); err != nil {
			return nil
		}
	}
	return data
}

func (v *copyVolume) host() string { return strings.TrimPrefix(v.server.URL, "http://") }

func (v *copyVolume) got() (uploads, deletes []string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string(nil), v.uploads...), append([]string(nil), v.deletes...)
}

func (v *copyVolume) file() []byte {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.stored
}

const sourceCutMidway = -1

func newReassignCopyServer(t *testing.T, data []byte, srcStatus int, dsts ...*copyVolume) (*S3ApiServer, *reassignCopyFiler) {
	t.Helper()
	util_http.InitGlobalHttpClient()
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case srcStatus == sourceCutMidway:
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data[:len(data)/2])
			w.(http.Flusher).Flush()
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				conn.Close()
			}
		case srcStatus != 0:
			http.Error(w, "source refused", srcStatus)
		default:
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
		}
	}))
	t.Cleanup(src.Close)
	filer := &reassignCopyFiler{src: strings.TrimPrefix(src.URL, "http://"), dsts: dsts}
	return newPutTestServer(t, startFakeFiler(t, filer)), filer
}

func testSSECKey(seed byte) *SSECustomerKey {
	pair := GenerateTestSSECKey(seed)
	return &SSECustomerKey{Algorithm: s3_constants.SSEAlgorithmAES256, Key: pair.Key, KeyMD5: pair.KeyMD5}
}

func sealSSEC(t *testing.T, plain []byte, key *SSECustomerKey) (sealed, iv []byte) {
	t.Helper()
	r, iv, err := CreateSSECEncryptedReader(bytes.NewReader(plain), key)
	if err != nil {
		t.Fatal(err)
	}
	if sealed, err = io.ReadAll(r); err != nil {
		t.Fatal(err)
	}
	return sealed, iv
}

func openSSEC(t *testing.T, sealed []byte, chunk *filer_pb.FileChunk, key *SSECustomerKey) []byte {
	t.Helper()
	if chunk.SseType != filer_pb.SSEType_SSE_C {
		t.Fatalf("the copied chunk is %v, want SSE-C", chunk.SseType)
	}
	meta, err := DeserializeSSECMetadata(chunk.SseMetadata)
	if err != nil {
		t.Fatal(err)
	}
	if meta.KeyMD5 != key.KeyMD5 {
		t.Errorf("the copied chunk names key %s, want the destination key %s", meta.KeyMD5, key.KeyMD5)
	}
	iv, err := base64.StdEncoding.DecodeString(meta.IV)
	if err != nil {
		t.Fatal(err)
	}
	r, err := CreateSSECDecryptedReader(bytes.NewReader(sealed), key, iv)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return plain
}

func TestCopyChunkGoesToAnotherVolumeWhenItsVolumeFails(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef"), 4096)
	const dstPath = "/buckets/b/k"
	plain := &filer_pb.FileChunk{FileId: "7,01637037d6", Size: uint64(len(data))}
	key := util.GenCipherKey()
	ciphertext, err := util.Encrypt(data, key)
	if err != nil {
		t.Fatal(err)
	}
	cipher := &filer_pb.FileChunk{FileId: "7,01637037d6", Size: uint64(len(data)), CipherKey: key}
	rangeChunk := &filer_pb.FileChunk{Offset: 0, Size: 1000}
	rangeMd5 := md5.Sum(data[100:1100])
	srcKey, dstKey := testSSECKey(1), testSSECKey(2)
	sealed, srcIV := sealSSEC(t, data, srcKey)
	srcMeta, err := SerializeSSECMetadata(srcIV, srcKey.KeyMD5, 0)
	if err != nil {
		t.Fatal(err)
	}
	ssec := &filer_pb.FileChunk{FileId: "7,01637037d6", Size: uint64(len(data)), SseType: filer_pb.SSEType_SSE_C, SseMetadata: srcMeta}

	copyWhole := func(s3a *S3ApiServer) (*filer_pb.FileChunk, error) { return s3a.copySingleChunk(plain, dstPath) }
	stores := func(want []byte, etag string) func(*testing.T, *filer_pb.FileChunk, []byte) {
		return func(t *testing.T, dst *filer_pb.FileChunk, stored []byte) {
			if !bytes.Equal(stored, want) {
				t.Errorf("the second volume stored %d bytes, not the %d copied", len(stored), len(want))
			}
			if etag != "" && dst.ETag != etag {
				t.Errorf("ETag %s, want %s: the retry must digest only the bytes it wrote", dst.ETag, etag)
			}
		}
	}
	cases := []struct {
		name    string
		status  int
		outcome string
		copy    func(s3a *S3ApiServer) (*filer_pb.FileChunk, error)
		src     []byte
		check   func(t *testing.T, dst *filer_pb.FileChunk, stored []byte)
	}{
		{"streamed chunk, volume error", http.StatusInternalServerError, "", copyWhole, nil, stores(data, "")},
		{"streamed chunk, connection lost", 0, "", copyWhole, nil, stores(data, "")},
		{"streamed chunk, volume turned read-only before the append", http.StatusConflict, util_http.WriteOutcomeRefusedBeforeAppend, copyWhole, nil, stores(data, "")},
		{"streamed chunk, token expired before the append", http.StatusUnauthorized, util_http.WriteOutcomeExpiredJwtBeforeAppend, copyWhole, nil, stores(data, "")},
		{"streamed range", http.StatusInternalServerError, "", func(s3a *S3ApiServer) (*filer_pb.FileChunk, error) {
			return s3a.copySingleChunkForRange(plain, rangeChunk, 100, 1099, dstPath)
		}, nil, stores(data[100:1100], base64.StdEncoding.EncodeToString(rangeMd5[:]))},
		{"buffered chunk", http.StatusInternalServerError, "", func(s3a *S3ApiServer) (*filer_pb.FileChunk, error) {
			return s3a.copySingleChunk(cipher, dstPath)
		}, ciphertext, stores(ciphertext, "")},
		{"buffered chunk, volume turned read-only before the append", http.StatusConflict, util_http.WriteOutcomeRefusedBeforeAppend, func(s3a *S3ApiServer) (*filer_pb.FileChunk, error) {
			return s3a.copySingleChunk(cipher, dstPath)
		}, ciphertext, stores(ciphertext, "")},
		{"SSE-C chunk re-encrypted under the destination key", http.StatusInternalServerError, "", func(s3a *S3ApiServer) (*filer_pb.FileChunk, error) {
			chunk, _, err := s3a.copyMultipartSSECChunk(ssec, srcKey, dstKey, dstPath)
			return chunk, err
		}, sealed, func(t *testing.T, dst *filer_pb.FileChunk, stored []byte) {
			if got := openSSEC(t, stored, dst, dstKey); !bytes.Equal(got, data) {
				t.Error("the chunk the second volume stored does not decrypt to the source with the destination key and the IV the chunk names")
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bad, good := startCopyVolume(t, &copyVolume{status: c.status, outcome: c.outcome}), newCopyVolume(t, http.StatusCreated)
			src := data
			if c.src != nil {
				src = c.src
			}
			s3a, filer := newReassignCopyServer(t, src, 0, bad, good)
			dst, err := c.copy(s3a)
			if err != nil {
				t.Fatalf("copy: %v", err)
			}
			fids := filer.assigned()
			if len(fids) != 2 {
				t.Fatalf("assigned %v, want a second volume after the first failed", fids)
			}
			if dst.GetFileIdString() != fids[1] {
				t.Errorf("the copied chunk names %s, want the volume it landed on, %s", dst.GetFileIdString(), fids[1])
			}
			if uploads, _ := good.got(); len(uploads) != 1 || uploads[0] != fids[1] {
				t.Errorf("the second volume got %v, want [%s]", uploads, fids[1])
			}
			if _, deletes := bad.got(); len(deletes) != 1 || deletes[0] != fids[0] {
				t.Errorf("the failed volume was asked to delete %v, want [%s]", deletes, fids[0])
			}
			c.check(t, dst, good.file())
		})
	}
}

func TestCopyChunkStaysOnItsVolumeWhenAnotherWouldNotHelp(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 1000)
	plain := &filer_pb.FileChunk{FileId: "7,01637037d6", Size: uint64(len(data))}
	cases := []struct {
		name      string
		dstStatus int
		srcStatus int
		deletes   int
	}{
		{"volume refuses the request", http.StatusBadRequest, 0, 1},
		{"conflict not marked as before the append", http.StatusConflict, 0, 1},
		{"token refused, not marked as expired", http.StatusUnauthorized, 0, 1},
		{"source unreadable", http.StatusCreated, http.StatusInternalServerError, 0},
		{"source cut while streaming", http.StatusCreated, sourceCutMidway, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			first, second := newCopyVolume(t, c.dstStatus), newCopyVolume(t, http.StatusCreated)
			s3a, filer := newReassignCopyServer(t, data, c.srcStatus, first, second)
			if _, err := s3a.copySingleChunk(plain, "/buckets/b/k"); err == nil {
				t.Fatal("copy succeeded")
			}
			if fids := filer.assigned(); len(fids) != 1 {
				t.Errorf("assigned %v, want one volume", fids)
			}
			if _, deletes := first.got(); len(deletes) != c.deletes {
				t.Errorf("the volume was asked to delete %v, want %d", deletes, c.deletes)
			}
		})
	}
}

func TestCopyChunkReassignsBoundedTimes(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 1000)
	plain := &filer_pb.FileChunk{FileId: "7,01637037d6", Size: uint64(len(data))}
	cases := []struct {
		name   string
		status int
		want   int
	}{
		{"failing volumes", http.StatusInternalServerError, copyChunkAssignAttempts},
		{"overloaded volumes", http.StatusTooManyRequests, 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s3a, filer := newReassignCopyServer(t, data, 0, newCopyVolume(t, c.status))
			if _, err := s3a.copySingleChunk(plain, "/buckets/b/k"); err == nil {
				t.Fatal("copy succeeded")
			}
			if fids := filer.assigned(); len(fids) != c.want {
				t.Errorf("assigned %d volumes %v, want %d", len(fids), fids, c.want)
			}
		})
	}
}

func TestCopyChunkCleanupDoesNotWaitOnAStalledVolume(t *testing.T) {
	old := copyCleanupTimeout
	copyCleanupTimeout = 100 * time.Millisecond
	t.Cleanup(func() { copyCleanupTimeout = old })
	data := bytes.Repeat([]byte("x"), 1000)
	plain := &filer_pb.FileChunk{FileId: "7,01637037d6", Size: uint64(len(data))}
	stalled := startCopyVolume(t, &copyVolume{status: http.StatusInternalServerError, stallDeletes: true})
	s3a, filer := newReassignCopyServer(t, data, 0, stalled, newCopyVolume(t, http.StatusCreated))

	type result struct {
		dst *filer_pb.FileChunk
		err error
	}
	done := make(chan result, 1)
	go func() {
		dst, err := s3a.copySingleChunk(plain, "/buckets/b/k")
		done <- result{dst, err}
	}()
	var r result
	select {
	case r = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the copy is still waiting on the cleanup of the stalled volume")
	}
	if r.err != nil {
		t.Fatalf("copy: %v", r.err)
	}
	if fids := filer.assigned(); len(fids) != 2 || r.dst.GetFileIdString() != fids[1] {
		t.Errorf("assigned %v and the chunk names %s, want it on the second volume", fids, r.dst.GetFileIdString())
	}
	if _, deletes := stalled.got(); len(deletes) != 1 {
		t.Errorf("the stalled volume was asked to delete %v, want one fid", deletes)
	}
}

func TestDeleteFailedCopyChunkRenewsExpiredJwt(t *testing.T) {
	var mu sync.Mutex
	var tokens []string
	holder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		tokens = append(tokens, token)
		mu.Unlock()
		if token != "renewed" {
			http.Error(w, "expired", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(holder.Close)
	host := strings.TrimPrefix(holder.URL, "http://")
	assignResult := &filer_pb.AssignVolumeResponse{FileId: "3,01637037d6", Auth: "expired", Location: &filer_pb.Location{Url: host}}

	var lookedUp []string
	deleteFailedCopyChunk(assignResult, func(_ context.Context, fileId string) security.EncodedJwt {
		lookedUp = append(lookedUp, fileId)
		return "renewed"
	})

	if want := []string{"3,01637037d6"}; fmt.Sprint(lookedUp) != fmt.Sprint(want) {
		t.Fatalf("token lookups %v, want %v", lookedUp, want)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"expired", "renewed"}; fmt.Sprint(tokens) != fmt.Sprint(want) {
		t.Fatalf("delete tokens %v, want %v", tokens, want)
	}
}
