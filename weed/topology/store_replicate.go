package topology

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/seaweedfs/seaweedfs/weed/util/storagetrace"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/glog"
	"github.com/seaweedfs/seaweedfs/weed/operation"
	"github.com/seaweedfs/seaweedfs/weed/security"
	"github.com/seaweedfs/seaweedfs/weed/stats"
	"github.com/seaweedfs/seaweedfs/weed/storage"
	"github.com/seaweedfs/seaweedfs/weed/storage/needle"
	"github.com/seaweedfs/seaweedfs/weed/storage/types"
	"github.com/seaweedfs/seaweedfs/weed/util"
	util_http "github.com/seaweedfs/seaweedfs/weed/util/http"
	"google.golang.org/grpc"
)

// ReplicatedWrite writes a needle to the local volume and fans it out to all
// remote replica locations. When type=replicate is set, the request is itself
// a forwarded replication and no further remote lookups are performed.
// Returns isUnchanged=true when the local write determined the needle content
// was already present.
func ReplicatedWrite(ctx context.Context, masterFn operation.GetMasterFn, grpcDialOption grpc.DialOption, s *storage.Store, volumeId needle.VolumeId, n *needle.Needle, r *http.Request, contentMd5 string) (isUnchanged bool, err error) {

	//check JWT
	jwt := security.GetJwt(r)

	// check whether this is a replicated write request
	var remoteLocations []operation.Location
	if r.FormValue("type") != "replicate" {
		// this is the initial request
		remoteLocations, err = GetWritableRemoteReplications(s, grpcDialOption, volumeId, masterFn)
		if err != nil {
			glog.V(0).Infoln(err)
			return
		}
	}

	// with no local volume and no replica to forward to, the write would be acknowledged without being stored
	vol := s.GetVolume(volumeId)
	if vol == nil && len(remoteLocations) == 0 {
		err = fmt.Errorf("volume %d not found on %s:%d", volumeId, s.Ip, s.Port)
		glog.V(0).Infoln(err)
		return
	}

	// read fsync value
	fsync := false
	if r.FormValue("fsync") == "true" {
		fsync = true
	}

	replicaCount := len(remoteLocations)

	if replicaCount > 0 {
		// Record replication duration histogram for the overall write operation
		defer func(t time.Time) {
			stats.VolumeServerReplicationHistogram.WithLabelValues(stats.ReplicationOpWrite).Observe(time.Since(t).Seconds())
		}(time.Now())
	}

	// Snapshot the fields the fan-out reads before the concurrent local write
	// mutates the needle (it stamps the volume TTL and flags), so the two cannot
	// race; the fan-out then touches only these locals plus read-only n.Data.
	replicaTtl := n.Ttl
	if vol != nil && replicaTtl == needle.EMPTY_TTL && vol.Ttl != needle.EMPTY_TTL {
		replicaTtl = vol.Ttl
	}
	replicaLastModified := n.LastModified
	replicaIsChunked := n.IsChunkedManifest()
	replicaIsCompressed := n.IsCompressed()
	replicaName := string(n.Name)
	replicaMime := string(n.Mime)
	replicaData := n.Data
	replicaPairMap := make(map[string]string)
	if replicaCount > 0 && n.HasPairs() {
		tmpMap := make(map[string]string)
		if pe := json.Unmarshal(n.Pairs, &tmpMap); pe != nil {
			stats.VolumeServerHandlerCounter.WithLabelValues(stats.ErrorUnmarshalPairs).Inc()
			glog.V(0).Infoln("Unmarshal pairs error:", pe)
		}
		for k, v := range tmpMap {
			replicaPairMap[needle.PairNamePrefix+k] = v
		}
	}

	// Observe replication targets histogram for all operations (including zero)
	stats.VolumeServerReplicationTargets.Observe(float64(replicaCount))

	// Run the local disk write and the replica fan-out concurrently against the
	// buffered needle (latency max(local, replicas), not the sum); ack after both.
	var wg sync.WaitGroup
	var localErr, remoteErr error
	var localIsUnchanged bool

	if vol != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := time.Now()
			inFlightGauge := stats.VolumeServerInFlightRequestsGauge.WithLabelValues(stats.WriteToLocalDisk)
			inFlightGauge.Inc()
			defer inFlightGauge.Dec()

			span := storagetrace.VolumeOperation(ctx, "seaweedfs.volume.write", uint32(volumeId))
			localIsUnchanged, localErr = s.WriteVolumeNeedle(volumeId, n, true, fsync)
			if span.IsRecording() {
				span.SetAttributes(attribute.String("seaweedfs.needle.id", n.Id.String()), attribute.Bool("seaweedfs.replica.forwarded", r.FormValue("type") == "replicate"), attribute.Bool("seaweedfs.write.unchanged", localIsUnchanged), attribute.Bool("seaweedfs.write.fsync", fsync))
				if localErr != nil {
					span.SetStatus(codes.Error, "volume write failed")
				} else if localIsUnchanged {
					span.SetAttributes(attribute.Int64("seaweedfs.record.append_bytes", 0))
				} else {
					span.SetAttributes(attribute.Int64("seaweedfs.record.append_bytes", n.DiskSize(vol.Version())))
				}
			}
			span.End()
			stats.VolumeServerRequestHistogram.WithLabelValues(stats.WriteToLocalDisk).Observe(time.Since(start).Seconds())
			if localErr != nil {
				stats.VolumeServerHandlerCounter.WithLabelValues(stats.ErrorWriteToLocalDisk).Inc()
				localErr = fmt.Errorf("failed to write to local disk: %w", localErr)
				glog.V(0).Infoln(localErr)
			}
		}()
	}

	if replicaCount > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := time.Now()
			inFlightGauge := stats.VolumeServerInFlightRequestsGauge.WithLabelValues(stats.WriteToReplicas)
			inFlightGauge.Inc()
			defer inFlightGauge.Dec()

			remoteErr = DistributedOperation(ctx, remoteLocations, func(ctx context.Context, location operation.Location) error {
				u := url.URL{
					Scheme: "http",
					Host:   location.Url,
					Path:   r.URL.Path,
				}
				q := url.Values{
					"type": {"replicate"},
					"ttl":  {replicaTtl.String()},
				}
				if fsync {
					q.Set("fsync", "true")
				}
				if replicaLastModified > 0 {
					q.Set("ts", strconv.FormatUint(replicaLastModified, 10))
				}
				if replicaIsChunked {
					q.Set("cm", "true")
				}
				u.RawQuery = q.Encode()

				// volume server do not know about encryption
				uploadOption := &operation.UploadOption{
					UploadUrl:         u.String(),
					Filename:          replicaName,
					Cipher:            false,
					IsInputCompressed: replicaIsCompressed,
					IsReplication:     true,
					MimeType:          replicaMime,
					PairMap:           replicaPairMap,
					Jwt:               jwt,
					Md5:               contentMd5,
					MaxAttempts:       1, // fail fast on a dead replica; the client write retries
					StallTimeout:      ReplicaWriteStallTimeout,
					ResponseTimeout:   ReplicaWriteResponseTimeout,
				}

				uploader, uploaderErr := operation.NewUploader()
				if uploaderErr != nil {
					glog.Errorf("replication-UploadData, err:%v, url:%s", uploaderErr, u.String())
					return uploaderErr
				}
				_, uploadErr := uploader.UploadData(ctx, replicaData, uploadOption)
				if uploadErr != nil {
					glog.Errorf("replication-UploadData, err:%v, url:%s", uploadErr, u.String())
				}
				return uploadErr
			})
			stats.VolumeServerRequestHistogram.WithLabelValues(stats.WriteToReplicas).Observe(time.Since(start).Seconds())
			if remoteErr != nil {
				stats.VolumeServerHandlerCounter.WithLabelValues(stats.ErrorWriteToReplicas).Inc()
				stats.VolumeServerReplicationCounter.WithLabelValues(stats.ReplicationOpWrite, stats.ReplicationFailure).Inc()
				reason := classifyReplicationError(remoteErr)
				stats.VolumeServerReplicationFailures.WithLabelValues(stats.ReplicationOpWrite, reason).Inc()
				remoteErr = fmt.Errorf("failed to write to replicas for volume %d: %v", volumeId, remoteErr)
				glog.V(0).Infoln(remoteErr)
			} else {
				stats.VolumeServerReplicationCounter.WithLabelValues(stats.ReplicationOpWrite, stats.ReplicationSuccess).Inc()
			}
		}()
	}

	wg.Wait()

	if localErr != nil {
		return false, localErr
	}
	if remoteErr != nil {
		return false, remoteErr
	}
	return localIsUnchanged, nil
}

// ReplicaWriteStallTimeout and ReplicaWriteResponseTimeout abandon a
// forward to one replica that stops making progress: no byte of the body
// accepted for the stall timeout, or no answer within the response timeout
// once the body is sent. A replica that holds the forward (a full upload
// admission, a stuck disk) would otherwise hold the client's request with it
// until the client gives up, and the client could only blame the primary.
// Failing the forward first answers the client with a 500 that names the
// replica, so its retry can avoid that server. A forward that is slow but
// moving, on a saturated link, is never cut off.
const (
	ReplicaWriteStallTimeout    = 5 * time.Second
	ReplicaWriteResponseTimeout = 5 * time.Second
)

// ReplicatedDelete deletes a needle from the local volume and sends delete
// requests to all remote replica locations. Replica deletes use
// context.Background() so that a client disconnect does not orphan replica
// deletes.
func ReplicatedDelete(masterFn operation.GetMasterFn, grpcDialOption grpc.DialOption, store *storage.Store, volumeId needle.VolumeId, n *needle.Needle, r *http.Request) (size types.Size, err error) {

	//check JWT
	jwt := security.GetJwt(r)

	var remoteLocations []operation.Location
	if r.FormValue("type") != "replicate" {
		remoteLocations, err = GetRemoteReplications(store, grpcDialOption, volumeId, masterFn)
		if err != nil {
			glog.V(0).Infoln(err)
			return
		}
	}

	replicaCount := len(remoteLocations)

	if replicaCount > 0 {
		// Record replication duration and operation counter for delete
		defer func(t time.Time) {
			stats.VolumeServerReplicationHistogram.WithLabelValues(stats.ReplicationOpDelete).Observe(time.Since(t).Seconds())
			if err != nil {
				stats.VolumeServerReplicationCounter.WithLabelValues(stats.ReplicationOpDelete, stats.ReplicationFailure).Inc()
			} else {
				stats.VolumeServerReplicationCounter.WithLabelValues(stats.ReplicationOpDelete, stats.ReplicationSuccess).Inc()
			}
		}(time.Now())
	}

	size, err = store.DeleteVolumeNeedle(volumeId, n)
	if err != nil {
		glog.V(0).Infoln("delete error:", err)
		return
	}

	// Observe replication targets histogram for all operations (including zero)
	stats.VolumeServerReplicationTargets.Observe(float64(replicaCount))

	if replicaCount > 0 { //send to other replica locations
		// background, not r.Context(): a client disconnect must not orphan replica deletes
		if err = DistributedOperation(context.Background(), remoteLocations, func(ctx context.Context, location operation.Location) error {
			url, normalizeErr := util_http.GetGlobalHttpClient().NormalizeHttpScheme(location.Url + r.URL.Path + "?type=replicate")
			if normalizeErr != nil {
				return normalizeErr
			}
			if jwt != "" && (!strings.HasPrefix(url, "https://") || !util_http.GetGlobalHttpClient().IsTLSVerified()) {
				return fmt.Errorf("refusing to forward delete authorization to %s without HTTPS", location.Url)
			}
			return util_http.Delete(url, string(jwt))
		}); err != nil {
			reason := classifyReplicationError(err)
			stats.VolumeServerReplicationFailures.WithLabelValues(stats.ReplicationOpDelete, reason).Inc()
			size = 0
		}
	}
	return
}

type DistributedOperationResult map[string]error

func (dr DistributedOperationResult) Error() error {
	var errs []string
	for k, v := range dr {
		if v != nil {
			errs = append(errs, fmt.Sprintf("[%s]: %v", k, v))
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return errors.New(strings.Join(errs, "\n"))
}

type RemoteResult struct {
	Host  string
	Error error
}

func DistributedOperation(ctx context.Context, locations []operation.Location, op func(ctx context.Context, location operation.Location) error) error {
	length := len(locations)
	if length == 0 {
		return nil
	}

	// cancel outstanding replica ops once the outcome is decided
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// buffered so a straggler (e.g. a replica stalled on a TCP dial timeout) can
	// still deliver its result and exit after we have already returned.
	resultCh := make(chan RemoteResult, length)
	for _, location := range locations {
		go func(location operation.Location) {
			resultCh <- RemoteResult{location.Url, op(ctx, location)}
		}(location)
	}

	ret := DistributedOperationResult(make(map[string]error))
	for i := 0; i < length; i++ {
		result := <-resultCh
		ret[result.Host] = result.Error
		if result.Error != nil {
			// fail fast on the first error instead of waiting for slow replicas
			return ret.Error()
		}
	}
	return ret.Error()
}

func GetRemoteReplications(s *storage.Store, grpcDialOption grpc.DialOption, volumeId needle.VolumeId, masterFn operation.GetMasterFn) ([]operation.Location, error) {
	return getRemoteReplications(s, grpcDialOption, volumeId, masterFn, false)
}

func GetWritableRemoteReplications(s *storage.Store, grpcDialOption grpc.DialOption, volumeId needle.VolumeId, masterFn operation.GetMasterFn) ([]operation.Location, error) {
	return getRemoteReplications(s, grpcDialOption, volumeId, masterFn, true)
}

func getRemoteReplications(s *storage.Store, grpcDialOption grpc.DialOption, volumeId needle.VolumeId, masterFn operation.GetMasterFn, writableOnly bool) (remoteLocations []operation.Location, err error) {

	v := s.GetVolume(volumeId)
	if v != nil && v.ReplicaPlacement.GetCopyCount() == 1 {
		return
	}

	// not on local store, or has replications
	lookupResults, lookupErr := operation.LookupVolumeIds(masterFn, grpcDialOption, []string{volumeId.String()}, false)
	lookupResult := lookupResults[volumeId.String()]
	writableLocations := 0
	if lookupErr == nil {
		if lookupResult == nil {
			err = fmt.Errorf("replicating lookup returned no result for %d", volumeId)
			return
		}
		selfUrl := util.JoinHostPort(s.Ip, s.Port)
		for _, location := range lookupResult.Locations {
			if writableOnly && location.ReadOnly {
				continue
			}
			if !writableOnly && location.ReadOnly && !location.ReadOnlyCanDelete {
				continue
			}
			writableLocations++
			if location.Url != selfUrl {
				remoteLocations = append(remoteLocations, location)
			}
		}
	} else {
		err = fmt.Errorf("replicating lookup failed for %d: %v", volumeId, lookupErr)
		return
	}

	// A master that does not know the volume reports it as an error alongside an
	// empty location list (see findVolumeLocation, which sets both). That is a
	// different fact from "this volume has lost replicas": on a multi-master
	// cluster it means a stale or otherwise wrong peer answered, since lookups
	// are load balanced across all masters. Conflating the two hid a master
	// whose volume location map had frozen and made every write to volumes it
	// had never learned about fail as though they were under-replicated.
	if lookupResult.Error != "" {
		// Drop the cache so the next attempt re-queries; a different master may answer.
		operation.InvalidateVolumeIdLocationCache(volumeId.String())
		err = fmt.Errorf("replicating lookup for volume %d answered %q by master %s: the volume is unknown to that master, not necessarily under-replicated",
			volumeId, lookupResult.Error, masterFn(context.Background()))
		return
	}

	if v != nil {
		// has one local and has remote replications
		copyCount := v.ReplicaPlacement.GetCopyCount()
		if writableLocations < copyCount {
			operation.InvalidateVolumeIdLocationCache(volumeId.String())
			label := "replication"
			if writableOnly {
				label = "writable replication"
			}
			err = fmt.Errorf("%s locations [%d] is less than volume %d replication copy count [%d]",
				label, writableLocations, volumeId, copyCount)
		}
	}

	return
}

// classifyReplicationError maps a Go error to a bounded-cardinality failure
// reason label for the replication_failures_total metric. Returns an empty
// string for nil errors.
func classifyReplicationError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return stats.FailureTimeout
	}
	if errors.Is(err, context.Canceled) {
		return stats.FailureContextCancelled
	}
	errStr := err.Error()
	if strings.Contains(errStr, "connection refused") {
		return stats.FailureConnectionRefused
	}
	return stats.FailureServerError
}
