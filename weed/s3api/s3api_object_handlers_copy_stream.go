package s3api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"

	"github.com/seaweedfs/seaweedfs/weed/filer"
	"github.com/seaweedfs/seaweedfs/weed/glog"
	"github.com/seaweedfs/seaweedfs/weed/operation"
	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/security"
	util_http "github.com/seaweedfs/seaweedfs/weed/util/http"
)

// canStreamCopyChunk reports whether the chunk-copy fast path can use the
// io.Pipe streaming variant. The streaming path bypasses both the s3-side
// download buffer and the s3-side multipart-encode buffer, holding only the
// io.Pipe internal buffer (~32 KiB) per copy in flight. It does not work
// when bytes need to be transformed in transit:
//
//   - SSE-C / SSE-KMS / SSE-S3: bytes need to be re-encrypted with a
//     different key on the destination, so they have to land in memory.
//   - Per-chunk CipherKey (per-chunk encryption from the source): the
//     source bytes need to be decrypted before being re-uploaded.
//
// In both cases the caller falls back to the buffered copySingleChunk path,
// which already handles those transformations correctly. The streaming
// path is still safe for IsCompressed chunks — gzip is end-to-end and we
// just forward the wire bytes (with the destination Content-Encoding
// header set to whatever the source actually returned).
func canStreamCopyChunk(chunk *filer_pb.FileChunk) bool {
	if len(chunk.CipherKey) > 0 {
		return false
	}
	if chunk.GetSseType() != filer_pb.SSEType_NONE {
		return false
	}
	return true
}

// streamCopyChunkRange copies size bytes starting at offset from the first of
// srcUrls (one per source replica) that serves the chunk to
// the destination volume identified by assignResult, using io.Pipe to avoid
// buffering the chunk in memory.
func (s3a *S3ApiServer) streamCopyChunkRange(
	ctx context.Context,
	srcUrls []string, srcFileId string,
	offset, size int64,
	isFullChunk bool,
	assignResult *filer_pb.AssignVolumeResponse,
	digestWriter io.Writer,
	objectPath string,
) error {
	if size > int64(math.MaxInt32) {
		return fmt.Errorf("chunk size %d exceeds maximum int32 size", size)
	}
	watchCtx, watch := operation.NewProgressWatch(ctx, operation.UploadStallTimeout, operation.GatewayUploadResponseTimeout)
	defer watch.Stop()
	streamCtx, cancel := context.WithCancel(watchCtx)
	defer cancel()
	dstUrl := fmt.Sprintf("http://%s/%s", assignResult.Location.Url, assignResult.FileId)
	if assignResult.Fsync {
		dstUrl += "?fsync=true"
	}
	dstJwt := security.EncodedJwt(assignResult.Auth)
	srcJwt := string(filer.JwtForVolumeServer(srcFileId))

	srcResp, srcUrl, err := openCopySource(streamCtx, srcUrls, srcJwt, offset, size, isFullChunk)
	if err != nil {
		if stalled := operation.StalledCause(watchCtx); stalled != nil {
			return fmt.Errorf("source GET %v: %w", srcUrls, stalled)
		}
		return err
	}
	defer util_http.CloseResponse(srcResp)

	bodyIsGzipped := srcResp.Header.Get("Content-Encoding") == "gzip"

	pipeReader, pipeWriter := io.Pipe()
	mw := multipart.NewWriter(pipeWriter)
	contentType := mw.FormDataContentType()

	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", mime.FormatMediaType("form-data",
		map[string]string{"name": "file", "filename": ""}))
	h.Set("Idempotency-Key", dstUrl)
	if bodyIsGzipped {
		h.Set("Content-Encoding", "gzip")
	}

	var contentLength int64 = -1
	if srcResp.ContentLength >= 0 {
		var framing bytes.Buffer
		fmw := multipart.NewWriter(&framing)
		if err := fmw.SetBoundary(mw.Boundary()); err != nil {
			pipeReader.CloseWithError(err)
			return fmt.Errorf("multipart boundary: %w", err)
		}
		if _, err := fmw.CreatePart(h); err != nil {
			pipeReader.CloseWithError(err)
			return fmt.Errorf("multipart framing: %w", err)
		}
		if err := fmw.Close(); err != nil {
			pipeReader.CloseWithError(err)
			return fmt.Errorf("multipart framing: %w", err)
		}
		contentLength = int64(framing.Len()) + srcResp.ContentLength
	}

	// A failed POST says nothing of which leg broke; the source's own read
	// error does. Only a destination failure is worth another volume.
	srcBody := &copySourceReader{ctx: streamCtx, r: srcResp.Body}
	producerDone := make(chan struct{})
	go func() {
		defer close(producerDone)
		var producerErr error
		defer func() {
			pipeWriter.CloseWithError(producerErr)
		}()

		fw, err := mw.CreatePart(h)
		if err != nil {
			producerErr = fmt.Errorf("multipart create part: %w", err)
			return
		}

		src := io.Reader(srcBody)
		if digestWriter != nil && !bodyIsGzipped {
			src = io.TeeReader(srcBody, digestWriter)
		}
		if _, err := io.Copy(fw, src); err != nil {
			if shouldLogStreamError(err) {
				glog.V(2).Infof("stream copy %s offset=%d size=%d: %v",
					srcUrl, offset, size, err)
			}
			producerErr = fmt.Errorf("stream copy: %w", err)
			return
		}

		if err := mw.Close(); err != nil {
			producerErr = fmt.Errorf("multipart close: %w", err)
			return
		}
	}()

	req, err := http.NewRequestWithContext(watch.Trace(streamCtx), http.MethodPost, dstUrl, io.NopCloser(watch.Body(pipeReader)))
	if err != nil {
		pipeReader.CloseWithError(err)
		cancel()
		<-producerDone
		return fmt.Errorf("create POST request: %w", err)
	}
	req.Header.Set("Content-Type", contentType)
	if contentLength >= 0 {
		req.ContentLength = contentLength
	}
	for k, v := range contentLocationPairMap(objectPath) {
		req.Header.Set(k, v)
	}
	if dstJwt != "" {
		req.Header.Set("Authorization", security.BearerPrefix+string(dstJwt))
	}

	client, err := operation.WatchedHttpClient()
	if err != nil {
		pipeReader.CloseWithError(err)
		cancel()
		<-producerDone
		return fmt.Errorf("POST client: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		pipeReader.CloseWithError(err)
		cancel()
		<-producerDone
		if stalled := operation.StalledCause(watchCtx); stalled != nil {
			err = stalled
		}
		if srcBody.err != nil {
			return fmt.Errorf("read %s: %w", srcUrl, srcBody.err)
		}
		return &copyUploadError{err: operation.NewUploadStatusError(0, fmt.Errorf("POST: %w", err))}
	}
	watch.Responded()
	defer util_http.CloseResponse(resp)

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &copyUploadError{
			status:  resp.StatusCode,
			outcome: resp.Header.Get(util_http.WriteOutcomeHeader),
			err:     operation.NewUploadStatusError(resp.StatusCode, fmt.Errorf("POST %s: %s: %s", dstUrl, resp.Status, bytes.TrimSpace(body))),
		}
	}
	return nil
}

// openCopySource opens the source chunk on the first replica that serves it and
// returns the response with the URL it came from.
func openCopySource(ctx context.Context, srcUrls []string, srcJwt string, offset, size int64, isFullChunk bool) (*http.Response, string, error) {
	if len(srcUrls) == 0 {
		return nil, "", fmt.Errorf("source GET: no source location")
	}
	var errs []error
	for _, srcUrl := range srcUrls {
		srcReq, err := http.NewRequestWithContext(ctx, http.MethodGet, srcUrl, nil)
		if err != nil {
			errs = append(errs, fmt.Errorf("create source GET: %w", err))
			continue
		}
		if srcJwt != "" {
			srcReq.Header.Set("Authorization", security.BearerPrefix+srcJwt)
		}
		if isFullChunk {
			srcReq.Header.Set("Accept-Encoding", "gzip")
		} else {
			srcReq.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+size-1))
		}

		srcResp, err := util_http.GetGlobalHttpClient().Do(srcReq)
		if err != nil {
			errs = append(errs, fmt.Errorf("source GET: %w", err))
			if ctx.Err() != nil {
				break
			}
			continue
		}
		if srcResp.StatusCode >= 400 {
			util_http.CloseResponse(srcResp)
			errs = append(errs, fmt.Errorf("source GET %s: %s", srcUrl, srcResp.Status))
			continue
		}
		if srcResp.Header.Get("Content-Encoding") == "" && srcResp.ContentLength >= 0 && srcResp.ContentLength < size {
			util_http.CloseResponse(srcResp)
			errs = append(errs, fmt.Errorf("source GET %s: %d of %d bytes", srcUrl, srcResp.ContentLength, size))
			continue
		}
		return srcResp, srcUrl, nil
	}
	return nil, "", errors.Join(errs...)
}

func shouldLogStreamError(err error) bool {
	return err != nil && err != io.ErrClosedPipe
}

type copySourceReader struct {
	ctx context.Context
	r   io.Reader
	err error
}

func (s *copySourceReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil && err != io.EOF && s.err == nil && s.ctx.Err() == nil {
		s.err = err
	}
	return n, err
}
