package s3api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/glog"
	"github.com/seaweedfs/seaweedfs/weed/operation"
	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/security"
	util_http "github.com/seaweedfs/seaweedfs/weed/util/http"
)

// copyChunkAssignAttempts bounds how many volumes one copied chunk may be
// offered to, as PutObject bounds each of its chunks.
const copyChunkAssignAttempts = 3

// copyUploadError marks a failure of the destination volume while a copied
// chunk was written to it, the only kind another volume can cure; a copy that
// could not read its source is not one. An error from the uploader carries its
// own status; a streamed copy's POST records the volume server's HTTP status,
// 0 when no response came back, and its write outcome header.
type copyUploadError struct {
	fromUploader bool
	status       int
	outcome      string
	err          error
}

func (e *copyUploadError) Error() string { return e.err.Error() }
func (e *copyUploadError) Unwrap() error { return e.err }

// assignmentServers lists the servers holding an assigned volume, the
// primary first.
func assignmentServers(assignResult *filer_pb.AssignVolumeResponse) []string {
	servers := []string{assignResult.GetLocation().GetUrl()}
	for _, replica := range assignResult.GetReplicas() {
		servers = append(servers, replica.GetUrl())
	}
	return servers
}

// orderLocationsAvoidingStalled places replicas whose servers have not
// recently stalled ahead of those that have, while keeping every replica as a
// fallback.
func (s3a *S3ApiServer) orderLocationsAvoidingStalled(locations []*filer_pb.Location) []*filer_pb.Location {
	if s3a == nil || s3a.stalledServers == nil || len(locations) <= 1 {
		return locations
	}
	healthy := make([]*filer_pb.Location, 0, len(locations))
	var stalled []*filer_pb.Location
	for _, loc := range locations {
		if loc.GetUrl() == "" {
			continue
		}
		if _, isStalled := s3a.stalledServers.FirstStalled([]string{loc.Url}); isStalled {
			stalled = append(stalled, loc)
		} else {
			healthy = append(healthy, loc)
		}
	}
	return append(healthy, stalled...)
}

// reassignable reports whether another volume might take a chunk whose upload
// failed with err, and whether the failure is back-pressure, which earns one
// fresh volume only. The uploader's errors are judged as PutObject judges its
// chunks' (operation.ShouldReassignUpload); a streamed POST by its status the
// same way: a transport failure, a 5xx, an overload refusal, or a 409 or 401
// the volume marked as made before it appended the needle (a volume turned
// read-only, a token expired in the queue).
func reassignable(err error) (retry, backpressure bool) {
	var ue *copyUploadError
	if !errors.As(err, &ue) {
		return false, false
	}
	if ue.fromUploader {
		return operation.ShouldReassignUpload(ue.err), operation.IsUploadBackpressure(ue.err)
	}
	overloaded := ue.status == http.StatusTooManyRequests || ue.status == http.StatusServiceUnavailable
	refusedBeforeAppend := ue.status == http.StatusConflict && ue.outcome == util_http.WriteOutcomeRefusedBeforeAppend ||
		ue.status == http.StatusUnauthorized && ue.outcome == util_http.WriteOutcomeExpiredJwtBeforeAppend
	return ue.status == 0 || ue.status >= http.StatusInternalServerError || overloaded || refusedBeforeAppend, overloaded
}

// uploadCopiedChunk writes one destination chunk with upload to the volume
// assignResult names. When that volume fails the write in a way another one
// would not, it asks for a fresh assignment and writes the chunk there, up to
// copyChunkAssignAttempts volumes, as PutObject does for its chunks: a copy
// that met a full, lost or overloaded volume used to fail outright. Each
// failed write may have stored the needle before it failed, and no chunk will
// name it, so its fid is deleted; a failure before the write reached the
// volume, such as a source that could not be read, leaves nothing to delete.
// On success dstChunk names the volume the chunk landed on. size is the
// expected size for the assignment.
func (s3a *S3ApiServer) uploadCopiedChunk(dstChunk *filer_pb.FileChunk, assignResult *filer_pb.AssignVolumeResponse, dstPath string, size uint64, upload func(*filer_pb.AssignVolumeResponse) error) error {
	backpressureReassigned := false
	var tried []string
	for attempt := 1; ; attempt++ {
		err := upload(assignResult)
		if err == nil {
			return s3a.setChunkFileId(dstChunk, assignResult)
		}
		var ue *copyUploadError
		if !errors.As(err, &ue) {
			// nothing reached the volume, a failed source read for one
			return err
		}
		currentServers := assignmentServers(assignResult)
		s3a.stalledServers.NoteFailure(currentServers, err)
		failedTarget := assignResult
		if errors.Is(err, operation.ErrUploadStalled) {
			go deleteFailedCopyChunk(failedTarget, s3a.lookupVolumeJwt)
		} else {
			deleteFailedCopyChunk(failedTarget, s3a.lookupVolumeJwt)
		}
		retry, backpressure := reassignable(err)
		if !retry || attempt == copyChunkAssignAttempts || backpressure && backpressureReassigned {
			return err
		}
		backpressureReassigned = backpressureReassigned || backpressure
		for _, srv := range currentServers {
			if srv != "" && !slices.Contains(tried, srv) {
				tried = append(tried, srv)
			}
		}
		glog.V(1).Infof("copy to %s: chunk %s failed, assigning another volume (attempt %d/%d): %v", dstPath, assignResult.FileId, attempt+1, copyChunkAssignAttempts, err)
		var next *filer_pb.AssignVolumeResponse
		assignErr := s3a.stalledServers.Pick(func(avoid []string) ([]string, error) {
			combined := slices.Clone(avoid)
			for _, srv := range tried {
				if !slices.Contains(combined, srv) {
					combined = append(combined, srv)
				}
			}
			res, err := s3a.assignNewVolume(dstPath, size, combined...)
			if err != nil {
				return nil, err
			}
			next = res
			return assignmentServers(res), nil
		})
		if assignErr != nil {
			return fmt.Errorf("reassign volume after %w: %w", err, assignErr)
		}
		assignResult = next
	}
}

// copyCleanupTimeout bounds each delete of a failed copy chunk, its answer
// included, so a holder that stalls cannot hold up the copy's next volume.
var copyCleanupTimeout = 10 * time.Second

// deleteFailedCopyChunk best-effort removes the needle a failed copy write may
// have stored from each holder of its assignment, as PutObject drops a failed
// chunk; a failed delete leaves it unreferenced. The write token may have
// expired by then, so a holder that refuses it gets one delete under a token
// from lookupJwt.
func deleteFailedCopyChunk(assignResult *filer_pb.AssignVolumeResponse, lookupJwt func(context.Context, string) security.EncodedJwt) {
	jwt := assignResult.Auth
	hosts := []string{assignResult.GetLocation().GetUrl()}
	for _, replica := range assignResult.GetReplicas() {
		if url := replica.GetUrl(); url != "" && url != hosts[0] {
			hosts = append(hosts, url)
		}
	}
	for _, host := range hosts {
		if host == "" {
			continue
		}
		deleteUrl := fmt.Sprintf("http://%s/%s?type=replicate&%s=%s", host, assignResult.FileId, operation.ReplicateSourceParam, operation.ReplicateSourceClient)
		status, body, err := deleteCopyChunkFrom(deleteUrl, jwt)
		if status == http.StatusUnauthorized {
			ctx, cancel := context.WithTimeout(context.Background(), copyCleanupTimeout)
			token := lookupJwt(ctx, assignResult.FileId)
			cancel()
			if token != "" {
				jwt = string(token)
				status, body, err = deleteCopyChunkFrom(deleteUrl, jwt)
			}
		}
		if err != nil {
			// a read cut off after the answer began still has its status
			glog.V(1).Infof("copy cleanup: delete failed chunk %s from %s: status %d: %s: %v", assignResult.FileId, host, status, body, err)
			continue
		}
		switch status {
		case http.StatusNotFound, http.StatusNoContent, http.StatusAccepted, http.StatusOK:
		default:
			glog.V(1).Infof("copy cleanup: delete failed chunk %s from %s: status %d: %s", assignResult.FileId, host, status, body)
		}
	}
}

// deleteCopyChunkFrom sends one delete and reads the start of its answer, for
// the log, within copyCleanupTimeout.
func deleteCopyChunkFrom(url, jwt string) (status int, body []byte, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), copyCleanupTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, url, nil)
	if err != nil {
		return 0, nil, err
	}
	if jwt != "" {
		req.Header.Set("Authorization", security.BearerPrefix+jwt)
	}
	resp, err := util_http.GetGlobalHttpClient().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer util_http.CloseResponse(resp)
	body, err = io.ReadAll(io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, body, err
}
