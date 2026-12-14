package weed_server

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/filer"
	"github.com/seaweedfs/seaweedfs/weed/mount/meta_cache"
	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/util"
	"github.com/seaweedfs/seaweedfs/weed/util/log_buffer"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type renameAckStream struct {
	grpc.ServerStream
	onSend func(*filer_pb.StreamRenameEntryResponse) error
}

func renameLoggedEvents(t *testing.T, server *FilerServer) []*filer_pb.SubscribeMetadataResponse {
	t.Helper()
	if server.filer.LocalMetaLogBuffer.GetOffset() == 0 {
		return nil
	}
	buffer, _, pooled, err := server.filer.LocalMetaLogBuffer.ReadFromBuffer(log_buffer.NewMessagePosition(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if buffer == nil {
		return nil
	}
	if pooled {
		defer server.filer.LocalMetaLogBuffer.ReleaseMemory(buffer)
	}
	var events []*filer_pb.SubscribeMetadataResponse
	data := buffer.Bytes()
	for len(data) > 0 {
		if len(data) < 4 {
			t.Fatal("truncated log header")
		}
		n := int(util.BytesToUint32(data[:4]))
		if n > len(data)-4 {
			t.Fatal("truncated log entry")
		}
		entry := &filer_pb.LogEntry{}
		if err := proto.Unmarshal(data[4:4+n], entry); err != nil {
			t.Fatal(err)
		}
		event := &filer_pb.SubscribeMetadataResponse{}
		if err := proto.Unmarshal(entry.Data, event); err != nil {
			t.Fatal(err)
		}
		// As a subscriber receives it: under its stream position. The
		// mutation stamp stays in the payload's MutationTsNs, which a rename
		// reply does not carry.
		event.TsNs = entry.TsNs
		event.MutationTsNs = 0
		events = append(events, event)
		data = data[4+n:]
	}
	return events
}

type renameMutateStream struct {
	grpc.ServerStream
	responses []*filer_pb.StreamMutateEntryResponse
}

func (s *renameMutateStream) Context() context.Context                          { return context.Background() }
func (s *renameMutateStream) Recv() (*filer_pb.StreamMutateEntryRequest, error) { return nil, io.EOF }
func (s *renameMutateStream) Send(r *filer_pb.StreamMutateEntryResponse) error {
	s.responses = append(s.responses, proto.Clone(r).(*filer_pb.StreamMutateEntryResponse))
	return nil
}

func TestStreamRenameRepliesMatchCommittedLog(t *testing.T) {
	for _, transport := range []string{"direct", "multiplexed", "disconnected"} {
		for _, shape := range []string{"file", "overwrite", "directory"} {
			t.Run(transport+"/"+shape, func(t *testing.T) {
				store := newTxnRenameStore()
				store.entries["/src"] = newFileEntry("/src", 101)
				store.entries["/src"].Content = []byte("intact source")
				wantLogged := 1
				wantReplies := 2
				if shape == "overwrite" {
					store.entries["/dst"] = newFileEntry("/dst", 202)
					wantLogged = 2
				}
				if shape == "directory" {
					store.entries["/src"] = newDirectoryEntry("/src", 101)
					for _, name := range []string{"a", "b"} {
						store.entries["/src/"+name] = newFileEntry("/src/"+name, 303)
						store.entries["/src/"+name].Content = []byte(name)
					}
					wantLogged = 3
					wantReplies = 6
				}
				server := &FilerServer{filer: newRenameTestFiler(t, store), entryLockTable: util.NewLockTable[util.FullPath]()}
				server.filer.Signature = 77
				req := &filer_pb.StreamRenameEntryRequest{OldDirectory: "/", OldName: "src", NewDirectory: "/", NewName: "dst", Signatures: []int32{88}}
				var replies []*filer_pb.StreamRenameEntryResponse
				if transport == "multiplexed" {
					wire := &renameMutateStream{}
					if err := server.handleStreamMutateRename(&syncStream{stream: wire}, 42, req); err != nil {
						t.Fatal(err)
					}
					if len(wire.responses) != wantReplies+1 {
						t.Fatalf("responses=%d want=%d", len(wire.responses), wantReplies+1)
					}
					for i, r := range wire.responses {
						if r.RequestId != 42 || r.Error != "" || r.IsLast != (i == wantReplies) {
							t.Fatalf("invalid completion frame: %v", r)
						}
						if !r.IsLast {
							replies = append(replies, r.GetRenameResponse())
						}
					}
				} else {
					stream := &renameAckStream{onSend: func(r *filer_pb.StreamRenameEntryResponse) error {
						if transport == "disconnected" {
							return io.ErrClosedPipe
						}
						replies = append(replies, proto.Clone(r).(*filer_pb.StreamRenameEntryResponse))
						return nil
					}}
					err := server.StreamRenameEntry(req, stream)
					if transport == "disconnected" {
						if err == nil || (!errors.Is(err, io.ErrClosedPipe) && !strings.Contains(err.Error(), io.ErrClosedPipe.Error())) {
							t.Fatalf("send error=%v", err)
						}
					} else if err != nil {
						t.Fatal(err)
					}
				}
				logged := renameLoggedEvents(t, server)
				if transport == "disconnected" && shape == "directory" {
					if len(logged) != 0 {
						t.Fatalf("aborted directory stream rename logged %d events", len(logged))
					}
					if _, err := store.FindEntry(context.Background(), "/src"); err != nil {
						t.Fatalf("rolled-back source missing: %v", err)
					}
					return
				}
				if len(logged) != wantLogged {
					t.Fatalf("logged=%d want=%d", len(logged), wantLogged)
				}
				for _, ev := range logged {
					if len(ev.EventNotification.Signatures) != 2 || ev.EventNotification.Signatures[0] != 88 || ev.EventNotification.Signatures[1] != 77 {
						t.Fatalf("lost signatures in log: %v", ev)
					}
				}
				if transport != "disconnected" {
					if len(replies) != wantReplies {
						t.Fatalf("replies=%d want=%d", len(replies), wantReplies)
					}
					if shape == "directory" {
						// Pre-order directory move, child [move, del] pairs, post-order directory del:
						// [move(src, log0), move(a, log1), del(a, log1), move(b, log2), del(b, log2), del(src, log0)]
						wantTs := []int64{logged[0].TsNs, logged[1].TsNs, logged[1].TsNs, logged[2].TsNs, logged[2].TsNs, logged[0].TsNs}
						wantMove := []bool{true, true, false, true, false, false}
						for i, r := range replies {
							if r.TsNs == 0 || r.TsNs != wantTs[i] {
								t.Fatalf("reply %d ts=%d want=%d", i, r.TsNs, wantTs[i])
							}
							if (r.EventNotification.GetNewEntry() != nil) != wantMove[i] {
								t.Fatalf("reply %d move=%v want=%v", i, r.EventNotification.GetNewEntry() != nil, wantMove[i])
							}
						}
					} else {
						loggedEv := logged[len(logged)-1]
						moveResp, delResp := replies[0], replies[1]
						if moveResp.TsNs == 0 || moveResp.TsNs != delResp.TsNs || moveResp.TsNs != loggedEv.TsNs {
							t.Fatalf("timestamp mismatch: move=%d del=%d log=%d", moveResp.TsNs, delResp.TsNs, loggedEv.TsNs)
						}
						if moveResp.EventNotification.GetNewEntry() == nil || delResp.EventNotification.GetNewEntry() != nil {
							t.Fatalf("unexpected move/delete pair: %v / %v", moveResp, delResp)
						}
					}
				}
				if shape == "overwrite" && (logged[0].EventNotification.OldEntry.Name != "dst" || logged[0].EventNotification.NewEntry != nil) {
					t.Fatal("overwrite must publish target deletion before rename")
				}
				if _, err := store.FindEntry(context.Background(), "/src"); err != filer_pb.ErrNotFound {
					t.Fatalf("source not vacated: %v", err)
				}
				dst, err := store.FindEntry(context.Background(), "/dst")
				if err != nil || dst.Inode != 101 {
					t.Fatalf("destination lost: %v %v", dst, err)
				}
				if shape != "directory" && string(dst.Content) != "intact source" {
					t.Fatal("source data changed")
				}
				if shape == "directory" {
					for _, name := range []string{"a", "b"} {
						e, err := store.FindEntry(context.Background(), util.FullPath("/dst/"+name))
						if err != nil || string(e.Content) != name {
							t.Fatalf("child %s lost: %v", name, err)
						}
					}
				}
			})
		}
	}
}

func (s *renameAckStream) Context() context.Context { return context.Background() }
func (s *renameAckStream) Send(resp *filer_pb.StreamRenameEntryResponse) error {
	return s.onSend(resp)
}

// A coarse Windows clock (or a backward clock step) can leave wall time behind
// the filer's monotonic event clock. Exercise the real server response against
// the real mount cache, not a hand-authored replacement rename event.
func TestStreamRenameAckSurvivesClockBehindMetadataFence(t *testing.T) {
	store := newRenameTestStore()
	server := &FilerServer{filer: newRenameTestFiler(t, store), entryLockTable: util.NewLockTable[util.FullPath]()}
	fence := server.filer.LocalDeliveredThroughTsNs(time.Now().Add(time.Hour).UnixNano())
	mapper, err := meta_cache.NewUidGidMapper("", "")
	if err != nil {
		t.Fatal(err)
	}
	cache := meta_cache.NewMetaCache(filepath.Join(t.TempDir(), "cache"), mapper, "/", false,
		func(util.FullPath) {}, func(util.FullPath) bool { return true },
		func(meta_cache.EntryInvalidation) {}, func(util.FullPath) {})
	defer cache.Shutdown()
	for iteration := 0; iteration < 3; iteration++ {
		source := newFileEntry("/config.lock", uint64(100+iteration))
		source.Content = []byte{byte(iteration + 1)}
		if err := store.InsertEntry(context.Background(), source); err != nil {
			t.Fatal(err)
		}
		// A successful lookup may already have fenced this source above wall time.
		if err := cache.InsertEntry(context.Background(), source, fence); err != nil {
			t.Fatal(err)
		}
		responses := 0
		stream := &renameAckStream{onSend: func(resp *filer_pb.StreamRenameEntryResponse) error {
			responses++
			if resp.TsNs <= fence {
				t.Errorf("rename acknowledgment timestamp %d does not exceed prior metadata fence %d", resp.TsNs, fence)
			}
			return cache.ApplyMetadataResponse(context.Background(), &filer_pb.SubscribeMetadataResponse{
				Directory: resp.Directory, EventNotification: resp.EventNotification, TsNs: resp.TsNs,
			}, meta_cache.LocalMetadataResponseApplyOptions)
		}}
		if err := server.StreamRenameEntry(&filer_pb.StreamRenameEntryRequest{OldDirectory: "/", OldName: "config.lock", NewDirectory: "/", NewName: "config"}, stream); err != nil {
			t.Fatal(err)
		}
		if responses == 0 {
			t.Fatal("successful rename delivered no acknowledgment")
		}
		if _, _, err := cache.FindEntry(context.Background(), "/config.lock"); err != filer_pb.ErrNotFound {
			t.Fatalf("iteration %d: successful rename left config.lock cached: %v", iteration, err)
		}
		entry, _, err := cache.FindEntry(context.Background(), "/config")
		if err != nil || entry == nil || len(entry.Content) != 1 || entry.Content[0] != byte(iteration+1) {
			t.Fatalf("iteration %d: destination content lost: %+v, %v", iteration, entry, err)
		}
		if _, err := store.FindEntry(context.Background(), "/config.lock"); err != filer_pb.ErrNotFound {
			t.Fatalf("source persisted after rename: %v", err)
		}
	}
}

func TestStreamRenameDoesNotAcknowledgeFailedCommit(t *testing.T) {
	store := newTxnRenameStore()
	store.entries["/config.lock"] = newFileEntry("/config.lock", 100)
	store.refuse = func(int) error { return errors.New("injected commit failure") }
	server := &FilerServer{filer: newRenameTestFiler(t, store), entryLockTable: util.NewLockTable[util.FullPath]()}
	responses := 0
	stream := &renameAckStream{onSend: func(*filer_pb.StreamRenameEntryResponse) error { responses++; return nil }}
	if err := server.StreamRenameEntry(&filer_pb.StreamRenameEntryRequest{OldDirectory: "/", OldName: "config.lock", NewDirectory: "/", NewName: "config"}, stream); err == nil {
		t.Fatal("expected commit failure")
	}
	if responses != 0 {
		t.Fatalf("failed commit published %d successful namespace changes", responses)
	}
	if events := renameLoggedEvents(t, server); len(events) != 0 {
		t.Fatalf("failed commit published %d log events", len(events))
	}
}

// Internal log files deliberately do not recursively generate metadata events,
// but their caller still needs a namespace acknowledgment after a successful move.
func TestStreamRenameAcknowledgesUnloggedPath(t *testing.T) {
	store := newRenameTestStore()
	dir := filer.SystemLogDir
	store.entries[dir] = newDirectoryEntry(dir, 100)
	store.entries[dir+"/src"] = newFileEntry(dir+"/src", 101)
	server := &FilerServer{filer: newRenameTestFiler(t, store), entryLockTable: util.NewLockTable[util.FullPath]()}
	var replies []*filer_pb.StreamRenameEntryResponse
	stream := &renameAckStream{onSend: func(r *filer_pb.StreamRenameEntryResponse) error { replies = append(replies, r); return nil }}
	if err := server.StreamRenameEntry(&filer_pb.StreamRenameEntryRequest{OldDirectory: dir, OldName: "src", NewDirectory: dir, NewName: "dst"}, stream); err != nil {
		t.Fatal(err)
	}
	if len(replies) != 2 {
		t.Fatalf("successful unlogged rename delivered %d acknowledgments, want 2", len(replies))
	}
	r, del := replies[0], replies[1]
	if r.TsNs == 0 || r.Directory != dir || r.EventNotification.GetOldEntry().GetName() != "src" || r.EventNotification.GetNewEntry().GetName() != "dst" {
		t.Fatalf("invalid move acknowledgment: %v", r)
	}
	if del.TsNs != r.TsNs || del.Directory != dir || del.EventNotification.GetOldEntry().GetName() != "src" || del.EventNotification.GetNewEntry() != nil {
		t.Fatalf("invalid old-name removal acknowledgment: %v", del)
	}
	if len(renameLoggedEvents(t, server)) != 0 {
		t.Fatal("internal log rename recursively generated metadata events")
	}
}
