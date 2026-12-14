package storage

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/pb/master_pb"
	"github.com/seaweedfs/seaweedfs/weed/pb/volume_server_pb"
	"github.com/seaweedfs/seaweedfs/weed/stats"
	"github.com/seaweedfs/seaweedfs/weed/storage/erasure_coding"
	"github.com/seaweedfs/seaweedfs/weed/storage/needle"
	"github.com/seaweedfs/seaweedfs/weed/storage/types"
	"github.com/seaweedfs/seaweedfs/weed/storage/volume_info"
	"github.com/seaweedfs/seaweedfs/weed/util"
)

// setupECStoreWithMixedDisks builds an empty two-location Store
// (HDD + SSD) and starts a goroutine that captures every
// NewEcShardsChan message published after setup. The caller is expected
// to drop an EC shard file plus matching .ecx/.ecj/.vif onto one of the
// locations and then invoke MountEcShards — this mirrors the real
// VolumeEcShardsCopy → VolumeEcShardsMount sequence and avoids racing
// with the startup-scan publish (which uses the location's disk type
// and would otherwise pollute captured messages). The channel synchronizes
// the background receiver with test assertions.
func setupECStoreWithMixedDisks(t *testing.T) (store *Store, drainedShardMsgs <-chan *master_pb.VolumeEcShardInformationMessage, vid needle.VolumeId, collection string, plant func()) {
	t.Helper()
	tempDir := t.TempDir()
	hddDir := filepath.Join(tempDir, "hdd")
	ssdDir := filepath.Join(tempDir, "ssd")
	for _, d := range []string{hddDir, ssdDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	collection = "logs"
	vid = needle.VolumeId(4242)
	const dataShards, parityShards = 10, 4
	const datSize int64 = 10 * 1024 * 1024
	expectedShardSize := calculateExpectedShardSize(datSize, dataShards)
	diskIOProbeConfig := stats.DefaultDiskIOProbeConfig()

	store = NewStore(nil, "localhost", 8080, 18080, "http://localhost:8080", "store-id",
		[]string{hddDir, ssdDir},
		[]int32{100, 100},
		[]util.MinFreeSpace{{}, {}},
		"",
		NeedleMapInMemory,
		[]types.DiskType{types.HardDriveType, types.SsdType},
		nil,
		3,
		diskIOProbeConfig,
	)

	captured := make(chan *master_pb.VolumeEcShardInformationMessage, 16)
	drainedShardMsgs = captured
	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		for {
			select {
			case msg := <-store.NewEcShardsChan:
				select {
				case captured <- msg:
				case <-done:
					return
				}
			case <-store.NewVolumesChan:
			case <-store.DeletedVolumesChan:
			case <-store.DeletedEcShardsChan:
			case <-store.StateUpdateChan:
			case <-done:
				return
			}
		}
	}()
	t.Cleanup(func() {
		store.Close()
		close(done)
		<-exited
	})

	// Caller invokes plant() after the store exists; this mirrors a
	// VolumeEcShardsCopy delivering shard + index files onto the HDD
	// location before a subsequent VolumeEcShardsMount.
	plant = func() {
		t.Helper()
		base := erasure_coding.EcShardFileName(collection, hddDir, int(vid))
		f, err := os.Create(base + erasure_coding.ToExt(0))
		if err != nil {
			t.Fatalf("create shard: %v", err)
		}
		if err := f.Truncate(expectedShardSize); err != nil {
			f.Close()
			t.Fatalf("truncate shard: %v", err)
		}
		f.Close()
		if err := os.WriteFile(base+".ecx", make([]byte, 20), 0o644); err != nil {
			t.Fatalf("write .ecx: %v", err)
		}
		if err := os.WriteFile(base+".ecj", nil, 0o644); err != nil {
			t.Fatalf("write .ecj: %v", err)
		}
		if err := volume_info.SaveVolumeInfo(base+".vif", &volume_server_pb.VolumeInfo{
			Version:     uint32(needle.Version3),
			DatFileSize: datSize,
			EcShardConfig: &volume_server_pb.EcShardConfig{
				DataShards:   dataShards,
				ParityShards: parityShards,
			},
		}); err != nil {
			t.Fatalf("save .vif: %v", err)
		}
	}

	return store, drainedShardMsgs, vid, collection, plant
}

// waitForShardMsg waits for a captured mount message without racing a slice.
func waitForShardMsg(t *testing.T, captured <-chan *master_pb.VolumeEcShardInformationMessage, vid needle.VolumeId) *master_pb.VolumeEcShardInformationMessage {
	t.Helper()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case msg := <-captured:
			if msg.Id == uint32(vid) {
				return msg
			}
		case <-deadline.C:
			t.Fatalf("no NewEcShardsChan message captured for volume %d within 2s", vid)
			return nil
		}
	}
}

// findHeartbeatShard returns the EC-shard heartbeat entry for vid.
func findHeartbeatShard(t *testing.T, hb *master_pb.Heartbeat, vid needle.VolumeId) *master_pb.VolumeEcShardInformationMessage {
	t.Helper()
	for _, msg := range hb.EcShards {
		if msg.Id == uint32(vid) {
			return msg
		}
	}
	t.Fatalf("no heartbeat EcShards entry for volume %d", vid)
	return nil
}

// TestMountEcShards_AppliesSourceDiskType covers the #9423 mount path: a
// shard physically lives on an HDD location, but MountEcShards is told the
// source volume's disk type was "ssd". The volume server must surface that
// "ssd" value on (a) the one-shot NewEcShardsChan notification, (b) the
// in-memory EcVolume, (c) the mounted shard, and (d) the steady-state
// CollectErasureCodingHeartbeat output.
func TestMountEcShards_AppliesSourceDiskType(t *testing.T) {
	store, captured, vid, collection, plant := setupECStoreWithMixedDisks(t)
	plant()

	if err := store.MountEcShards(collection, vid, 0, "ssd"); err != nil {
		t.Fatalf("MountEcShards: %v", err)
	}

	mountMsg := waitForShardMsg(t, captured, vid)
	if mountMsg.DiskType != "ssd" {
		t.Errorf("NewEcShardsChan disk_type = %q, want %q", mountMsg.DiskType, "ssd")
	}

	hb := store.CollectErasureCodingHeartbeat()
	heartbeatMsg := findHeartbeatShard(t, hb, vid)
	if heartbeatMsg.DiskType != "ssd" {
		t.Errorf("heartbeat EcShards disk_type = %q, want %q", heartbeatMsg.DiskType, "ssd")
	}

	// Inspect the in-memory state directly: both the EcVolume and the shard
	// it holds must report the overridden disk type so subsequent
	// unmount/delete messages stay consistent with mount.
	loc := store.Locations[0] // HDD location holds the shard
	ecVol, found := loc.FindEcVolume(vid)
	if !found {
		t.Fatalf("EC volume %d not found on HDD location after mount", vid)
	}
	if got := string(ecVol.DiskType()); got != "ssd" {
		t.Errorf("EcVolume.DiskType() = %q, want %q", got, "ssd")
	}
	shard, ok := ecVol.FindEcVolumeShard(0)
	if !ok {
		t.Fatalf("EcVolume %d has no shard 0 mounted", vid)
	}
	if got := string(shard.DiskType); got != "ssd" {
		t.Errorf("EcVolumeShard.DiskType = %q, want %q", got, "ssd")
	}
}

// TestMountEcShards_FallsBackToLocationDiskTypeWhenEmpty pins the
// pre-#9423 behavior for the empty-source path: disk-scan reload, the
// orphan-shard reconciler, and any other call site that has no
// orchestrator context passes "" and must still get the location's disk
// type on the heartbeat — i.e. the override path must not regress them.
func TestMountEcShards_FallsBackToLocationDiskTypeWhenEmpty(t *testing.T) {
	store, captured, vid, collection, plant := setupECStoreWithMixedDisks(t)
	plant()

	if err := store.MountEcShards(collection, vid, 0, ""); err != nil {
		t.Fatalf("MountEcShards: %v", err)
	}

	mountMsg := waitForShardMsg(t, captured, vid)
	// HDD location -> HardDriveType -> empty disk_type string on the wire.
	if mountMsg.DiskType != string(types.HardDriveType) {
		t.Errorf("NewEcShardsChan disk_type = %q, want %q (location's HDD)", mountMsg.DiskType, string(types.HardDriveType))
	}

	hb := store.CollectErasureCodingHeartbeat()
	heartbeatMsg := findHeartbeatShard(t, hb, vid)
	if heartbeatMsg.DiskType != string(types.HardDriveType) {
		t.Errorf("heartbeat disk_type = %q, want %q", heartbeatMsg.DiskType, string(types.HardDriveType))
	}
}

// writeEcCounts gives the planted volume three .ecx entries and one deleted
// needle, journaled twice so a count of .ecj records would read 2.
func writeEcCounts(t *testing.T, store *Store, collection string, vid needle.VolumeId) {
	t.Helper()
	base := erasure_coding.EcShardFileName(collection, store.Locations[0].Directory, int(vid))
	if err := os.WriteFile(base+".ecx", make([]byte, 3*types.NeedleMapEntrySize), 0o644); err != nil {
		t.Fatalf("write .ecx: %v", err)
	}
	ecj := make([]byte, 2*types.NeedleIdSize)
	types.NeedleIdToBytes(ecj[:types.NeedleIdSize], types.NeedleId(7))
	types.NeedleIdToBytes(ecj[types.NeedleIdSize:], types.NeedleId(7))
	if err := os.WriteFile(base+".ecj", ecj, 0o644); err != nil {
		t.Fatalf("write .ecj: %v", err)
	}
}

// TestMountEcShards_ReportsFileAndDeleteCounts pins the mount notification to
// the counts the full EC heartbeat carries (EcVolume.FileAndDeleteCount):
// every .ecx entry, and the distinct deletes journaled in .ecj.
func TestMountEcShards_ReportsFileAndDeleteCounts(t *testing.T) {
	store, captured, vid, collection, plant := setupECStoreWithMixedDisks(t)
	plant()
	writeEcCounts(t, store, collection, vid)

	if err := store.MountEcShards(collection, vid, 0, ""); err != nil {
		t.Fatalf("MountEcShards: %v", err)
	}

	mountMsg := waitForShardMsg(t, captured, vid)
	if mountMsg.FileCount != 3 || mountMsg.DeleteCount != 1 {
		t.Errorf("NewEcShardsChan counts = (%d, %d), want (3, 1)", mountMsg.FileCount, mountMsg.DeleteCount)
	}

	hb := store.CollectErasureCodingHeartbeat()
	heartbeatMsg := findHeartbeatShard(t, hb, vid)
	if heartbeatMsg.FileCount != 3 || heartbeatMsg.DeleteCount != 1 {
		t.Errorf("heartbeat counts = (%d, %d), want (3, 1)", heartbeatMsg.FileCount, heartbeatMsg.DeleteCount)
	}
}

// TestNewStore_StartupEcMessageReportsFileAndDeleteCounts covers the message
// the startup scan publishes for a shard it loads.
func TestNewStore_StartupEcMessageReportsFileAndDeleteCounts(t *testing.T) {
	store, _, vid, collection, plant := setupECStoreWithMixedDisks(t)
	plant()
	writeEcCounts(t, store, collection, vid)

	restarted := NewStore(nil, "localhost", 8081, 18081, "http://localhost:8081", "store-id-restarted",
		[]string{store.Locations[0].Directory, store.Locations[1].Directory},
		[]int32{100, 100},
		[]util.MinFreeSpace{{}, {}},
		"",
		NeedleMapInMemory,
		[]types.DiskType{types.HardDriveType, types.SsdType},
		nil,
		3,
		stats.DefaultDiskIOProbeConfig(),
	)
	t.Cleanup(restarted.Close)

	for {
		select {
		case msg := <-restarted.NewEcShardsChan:
			if msg.Id != uint32(vid) {
				continue
			}
			if msg.FileCount != 3 || msg.DeleteCount != 1 {
				t.Errorf("startup NewEcShardsChan counts = (%d, %d), want (3, 1)", msg.FileCount, msg.DeleteCount)
			}
			return
		default:
			t.Fatalf("no startup NewEcShardsChan message for volume %d", vid)
		}
	}
}
