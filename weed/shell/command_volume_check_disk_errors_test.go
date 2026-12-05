package shell

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/pb/master_pb"
	"github.com/seaweedfs/seaweedfs/weed/pb/volume_server_pb"
	"github.com/seaweedfs/seaweedfs/weed/storage/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type failingDiskCheckServer struct {
	volume_server_pb.UnimplementedVolumeServerServer
	failIndex bool
	divergent bool
	copies    atomic.Int32
	// unavailableCopies fails that many index reads with a dial-time error, as
	// a DNS timeout on the server's name reaches the client; -1 fails them all.
	unavailableCopies int32
}

func (s *failingDiskCheckServer) VolumeStatus(context.Context, *volume_server_pb.VolumeStatusRequest) (*volume_server_pb.VolumeStatusResponse, error) {
	return nil, status.Error(codes.Unavailable, "injected status failure")
}

func (s *failingDiskCheckServer) CopyFile(_ *volume_server_pb.CopyFileRequest, stream volume_server_pb.VolumeServer_CopyFileServer) error {
	call := s.copies.Add(1)
	if s.unavailableCopies < 0 || call <= s.unavailableCopies {
		return status.Error(codes.Unavailable, "connection error: desc = \"transport: Error while dialing: dial tcp: lookup volume: i/o timeout\"")
	}
	if s.failIndex {
		return status.Error(codes.DataLoss, "injected index failure")
	}
	if s.divergent {
		entry := make([]byte, types.NeedleIdSize+types.OffsetSize+types.SizeSize)
		types.NeedleIdToBytes(entry, types.NeedleId(call))
		types.OffsetToBytes(entry[types.NeedleIdSize:], types.ToOffset(8))
		types.SizeToBytes(entry[types.NeedleIdSize+types.OffsetSize:], types.Size(10))
		return stream.Send(&volume_server_pb.CopyFileResponse{FileContent: entry})
	}
	return nil
}

func TestCheckWritableVolumesPropagatesFailures(t *testing.T) {
	withIndexReadBackoff(t)
	for _, tc := range []struct {
		name                       string
		slow, failIndex, wantError bool
	}{
		{"status-failure", false, false, true},
		{"index-failure", true, true, true},
		{"matching-empty-indices", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			server := grpc.NewServer()
			fake := &failingDiskCheckServer{failIndex: tc.failIndex}
			volume_server_pb.RegisterVolumeServerServer(server, fake)
			go server.Serve(listener)
			t.Cleanup(server.Stop)
			port := uint32(listener.Addr().(*net.TCPAddr).Port)
			now := time.Now()
			replicas := map[uint32][]*VolumeReplica{}
			for _, vid := range []uint32{41, 42} {
				for _, count := range []uint64{2, 1} {
					replicas[vid] = append(replicas[vid], &VolumeReplica{
						location: &location{dataNode: &master_pb.DataNodeInfo{Id: "127.0.0.1:8080", GrpcPort: port}},
						info:     &master_pb.VolumeInformationMessage{Id: vid, FileCount: count, ModifiedAtSecond: now.Unix()},
					})
				}
			}
			vcd := &volumeCheckDisk{writer: io.Discard, now: now, slowMode: tc.slow,
				commandEnv: &CommandEnv{option: &ShellOptions{GrpcDialOption: grpc.WithTransportCredentials(insecure.NewCredentials())}}}
			err = vcd.checkWritableVolumes(replicas)
			if !tc.wantError {
				if err != nil || fake.copies.Load() != 4 {
					t.Fatalf("matching replicas: err=%v index reads=%d, want nil/4", err, fake.copies.Load())
				}
				return
			}
			if err == nil {
				t.Fatal("failed replica checks reported success")
			}
			for _, vid := range []string{"41", "42"} {
				if !strings.Contains(err.Error(), vid) {
					t.Errorf("missing volume %s in error: %v", vid, err)
				}
			}
			if !tc.slow && fake.copies.Load() != 0 {
				t.Fatal("attempted index synchronization after failed status preflight")
			}
		})
	}
}

func TestCheckAllReadOnlyReplicas(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		apply, failIndex, wantError bool
		wantCopies                  int32
	}{
		{"report-matching", false, false, false, 2},
		{"report-divergent", false, false, false, 2},
		{"report-index-failure", false, true, true, 1},
		{"refuse-repair-without-writable-source", true, false, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			var mutations atomic.Int32
			server := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
				mutations.Add(1) // This read-only fixture needs only streaming CopyFile.
				return handler(ctx, req)
			}))
			fake := &failingDiskCheckServer{failIndex: tc.failIndex, divergent: tc.name == "report-divergent"}
			volume_server_pb.RegisterVolumeServerServer(server, fake)
			go server.Serve(listener)
			t.Cleanup(server.Stop)
			var replicas []*VolumeReplica
			for i := 0; i < 2; i++ {
				replicas = append(replicas, &VolumeReplica{
					location: &location{dataNode: &master_pb.DataNodeInfo{Id: "127.0.0.1:8080", GrpcPort: uint32(listener.Addr().(*net.TCPAddr).Port)}},
					info:     &master_pb.VolumeInformationMessage{Id: 43, ReadOnly: true},
				})
			}
			var output bytes.Buffer
			vcd := &volumeCheckDisk{writer: &output, slowMode: true, fixReadOnly: true, applyChanges: tc.apply,
				ewg: NewErrorWaitGroup(1), commandEnv: &CommandEnv{option: &ShellOptions{GrpcDialOption: grpc.WithTransportCredentials(insecure.NewCredentials())}}}
			vcd.checkReadOnlyVolumes(map[uint32][]*VolumeReplica{43: replicas})
			err = vcd.ewg.Wait()
			if (err != nil) != tc.wantError {
				t.Fatalf("error=%v wantError=%v", err, tc.wantError)
			}
			if fake.copies.Load() != tc.wantCopies {
				t.Fatalf("index reads=%d want=%d", fake.copies.Load(), tc.wantCopies)
			}
			if mutations.Load() != 0 {
				t.Fatal("read-only comparison attempted unary/mutating RPC")
			}
			if fake.divergent && !strings.Contains(output.String(), "TWO-SIDED") {
				t.Fatalf("divergence not reported: %s", output.String())
			}
		})
	}
}

func withIndexReadBackoff(t *testing.T) {
	prev := transientRetryBackoff
	transientRetryBackoff = time.Millisecond
	t.Cleanup(func() { transientRetryBackoff = prev })
}

func diskCheckFixture(t *testing.T, fake *failingDiskCheckServer, vids ...uint32) (*volumeCheckDisk, map[uint32][]*VolumeReplica, *bytes.Buffer) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	volume_server_pb.RegisterVolumeServerServer(server, fake)
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	port := uint32(listener.Addr().(*net.TCPAddr).Port)
	replicas := map[uint32][]*VolumeReplica{}
	for _, vid := range vids {
		for _, count := range []uint64{2, 1} {
			replicas[vid] = append(replicas[vid], &VolumeReplica{
				location: &location{dataNode: &master_pb.DataNodeInfo{Id: "127.0.0.1:8080", GrpcPort: port}},
				info:     &master_pb.VolumeInformationMessage{Id: vid, FileCount: count},
			})
		}
	}
	var output bytes.Buffer
	vcd := &volumeCheckDisk{writer: &output, now: time.Now(), slowMode: true, verbose: true, ewg: NewErrorWaitGroup(1),
		commandEnv: &CommandEnv{option: &ShellOptions{GrpcDialOption: grpc.WithTransportCredentials(insecure.NewCredentials())}}}
	return vcd, replicas, &output
}

// One DNS timeout dialing a volume server must not fail the volume's check.
func TestIndexReadRetriesATransientFailure(t *testing.T) {
	withIndexReadBackoff(t)
	fake := &failingDiskCheckServer{unavailableCopies: 2}
	vcd, replicas, output := diskCheckFixture(t, fake, 41)
	if err := vcd.checkWritableVolumes(replicas); err != nil {
		t.Fatalf("transient index read failures failed the check: %v\n%s", err, output)
	}
	if got := fake.copies.Load(); got != 4 {
		t.Fatalf("index reads=%d, want 2 failed and 2 good", got)
	}
	if !strings.Contains(output.String(), "retrying") {
		t.Fatalf("retry not reported: %s", output)
	}
}

// Retries are bounded, and a volume that keeps failing is that volume's
// failure: the other volumes are still checked and the run ends naming it.
func TestPersistentFailureIsReportedPerVolume(t *testing.T) {
	withIndexReadBackoff(t)
	fake := &failingDiskCheckServer{unavailableCopies: -1}
	vcd, replicas, _ := diskCheckFixture(t, fake, 41, 42)
	err := vcd.checkWritableVolumes(replicas)
	if got := fake.copies.Load(); got != 2*transientRetryAttempts {
		t.Fatalf("index reads=%d, want %d attempts for each of the two volumes", got, transientRetryAttempts)
	}
	got := volumeFailureSummary(err)
	if got == nil || got.Error() != "check incomplete on volumes [41 42]" {
		t.Fatalf("summary=%v from %v", got, err)
	}
}

func TestOnlyTransientFailuresAreRetried(t *testing.T) {
	withIndexReadBackoff(t)
	fake := &failingDiskCheckServer{failIndex: true}
	vcd, replicas, _ := diskCheckFixture(t, fake, 41)
	if err := vcd.checkWritableVolumes(replicas); err == nil {
		t.Fatal("data loss reported success")
	}
	if got := fake.copies.Load(); got != 1 {
		t.Fatalf("index reads=%d, a non-transient failure must not be retried", got)
	}
}

// A failure that is not one volume's check stays the command's own error.
func TestNonVolumeFailuresAreNotSummarized(t *testing.T) {
	other := errors.New("got 2 read-only replicas for volume 43 and no writable replicas to fix from")
	err := errors.Join(&volumeCheckError{vid: 41, err: errors.New("x")}, other)
	if got := volumeFailureSummary(err); got != err {
		t.Fatalf("summary=%v, want the joined error unchanged", got)
	}
	if volumeFailureSummary(nil) != nil {
		t.Fatal("nil error summarized")
	}
}
