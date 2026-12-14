package filer

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/util"
	"github.com/seaweedfs/seaweedfs/weed/util/log_buffer"
	"github.com/seaweedfs/seaweedfs/weed/wdclient"
)

// cappedListStore mirrors stores such as FoundationDB which enforce a smaller
// maximum than the caller's requested directory-list limit.
type cappedListStore struct {
	*stubFilerStore
	max int64
}

func (s *cappedListStore) ListDirectoryEntries(ctx context.Context, dirPath util.FullPath, startFileName string, includeStartFile bool, limit int64, each ListEachEntryFunc) (string, error) {
	if limit > s.max {
		limit = s.max
	}
	return s.stubFilerStore.ListDirectoryEntries(ctx, dirPath, startFileName, includeStartFile, limit, each)
}

func (s *cappedListStore) ListDirectoryPrefixedEntries(ctx context.Context, dirPath util.FullPath, startFileName string, includeStartFile bool, limit int64, prefix string, each ListEachEntryFunc) (string, error) {
	if limit > s.max {
		limit = s.max
	}
	return s.stubFilerStore.ListDirectoryPrefixedEntries(ctx, dirPath, startFileName, includeStartFile, limit, prefix, each)
}

func seedFullDayOfLogs(t *testing.T, f *Filer, day string, filerIds ...string) (map[string][]*filer_pb.LogEntry, []int64) {
	t.Helper()
	ctx := context.Background()
	dayStart, err := time.Parse("2006-01-02", day)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{SystemLogDir, SystemLogDir + "/" + day} {
		if err := f.Store.InsertEntry(ctx, &Entry{FullPath: util.FullPath(dir), Attr: Attr{Mode: 0o755 | 1<<31}}); err != nil {
			t.Fatal(err)
		}
	}
	chunksByID := make(map[string][]*filer_pb.LogEntry, 24*60*len(filerIds))
	var allTsNs []int64
	for m := 0; m < 24*60; m++ {
		minuteStart := dayStart.Add(time.Duration(m) * time.Minute)
		for i, id := range filerIds {
			name := fmt.Sprintf("%02d-%02d.%s", m/60, m%60, id)
			chunkID := "1,0" + name
			entry := &Entry{
				FullPath: util.NewFullPath(SystemLogDir+"/"+day, name),
				Chunks:   []*filer_pb.FileChunk{{FileId: chunkID, Size: 1}},
			}
			if err := f.Store.InsertEntry(ctx, entry); err != nil {
				t.Fatal(err)
			}
			firstTs := minuteStart.Add(50*time.Second + time.Duration(i)*time.Nanosecond).UnixNano()
			secondTs := minuteStart.Add(100*time.Second + time.Duration(i)*time.Nanosecond).UnixNano()
			chunksByID[chunkID] = []*filer_pb.LogEntry{{TsNs: firstTs}, {TsNs: secondTs}}
			allTsNs = append(allTsNs, firstTs, secondTs)
		}
	}
	slices.Sort(allTsNs)
	return chunksByID, allTsNs
}

func TestPersistedLogReadsPaginateStoreCappedListings(t *testing.T) {
	stub := newStubFilerStore()
	store := &cappedListStore{stubFilerStore: stub, max: 1000}
	f, _ := newTestFilerWithStubStore(t)
	f.Store = NewFilerStoreWrapper(store)

	day := "2026-10-28"
	chunksByID, allTsNs := seedFullDayOfLogs(t, f, day, "filerA")
	start := time.Date(2026, 10, 28, 0, 0, 0, 0, time.UTC)

	origLoad := loadLogFileEntriesFn
	loadLogFileEntriesFn = func(_ *wdclient.MasterClient, c *filer_pb.FileChunk) ([]*filer_pb.LogEntry, bool, error) {
		return chunksByID[c.GetFileIdString()], true, nil
	}
	defer func() { loadLogFileEntriesFn = origLoad }()

	t.Run("CollectLogFileRefs", func(t *testing.T) {
		refs, _, err := f.CollectLogFileRefs(context.Background(), log_buffer.NewMessagePosition(start.UnixNano(), 0), 0)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := len(refs), 24*60; got != want {
			t.Fatalf("refs = %d, want all %d minute files", got, want)
		}
	})

	t.Run("collectPersistedLogBuffer", func(t *testing.T) {
		visitor, err := f.collectPersistedLogBuffer(context.Background(), log_buffer.NewMessagePosition(start.UnixNano(), 0), 0)
		if err != nil {
			t.Fatal(err)
		}
		defer visitor.Close()

		var got []int64
		for {
			entry, err := visitor.GetNext()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, entry.GetTsNs())
		}
		if !slices.Equal(got, allTsNs) {
			t.Fatalf("read %d entries, want all %d entries", len(got), len(allTsNs))
		}
	})
}

func TestPersistedLogReadsUseUTCRegardlessOfStartPositionTimezone(t *testing.T) {
	f, _ := newTestFilerWithStubStore(t)

	utcTime := time.Date(2026, 10, 28, 16, 0, 30, 0, time.UTC)
	entryTsNs := utcTime.Add(10 * time.Second).UnixNano()

	ctx := context.Background()
	for _, dir := range []string{SystemLogDir, SystemLogDir + "/2026-10-28"} {
		if err := f.Store.InsertEntry(ctx, &Entry{FullPath: util.FullPath(dir), Attr: Attr{Mode: 0o755 | 1<<31}}); err != nil {
			t.Fatal(err)
		}
	}
	chunkId := "1,016-00.filerA"
	if err := f.Store.InsertEntry(ctx, &Entry{
		FullPath: util.NewFullPath(SystemLogDir+"/2026-10-28", "16-00.filerA"),
		Chunks:   []*filer_pb.FileChunk{{FileId: chunkId, Size: 1}},
	}); err != nil {
		t.Fatal(err)
	}

	origLoad := loadLogFileEntriesFn
	loadLogFileEntriesFn = func(_ *wdclient.MasterClient, c *filer_pb.FileChunk) ([]*filer_pb.LogEntry, bool, error) {
		if c.GetFileIdString() == chunkId {
			return []*filer_pb.LogEntry{{TsNs: entryTsNs}}, true, nil
		}
		return nil, true, nil
	}
	defer func() { loadLogFileEntriesFn = origLoad }()

	for _, loc := range []*time.Location{
		time.FixedZone("UTC+9", 9*3600),
		time.FixedZone("UTC+2", 2*3600),
		time.FixedZone("UTC-7", -7*3600),
	} {
		pos := log_buffer.MessagePosition{Time: utcTime.In(loc)}

		has, err := f.HasPersistedLogFiles(pos)
		if err != nil {
			t.Fatalf("%s HasPersistedLogFiles: %v", loc, err)
		}
		if !has {
			t.Fatalf("%s HasPersistedLogFiles = false, want true for 2026-10-28 UTC", loc)
		}

		refs, _, err := f.CollectLogFileRefs(ctx, pos, 0)
		if err != nil {
			t.Fatalf("%s CollectLogFileRefs: %v", loc, err)
		}
		if len(refs) != 1 {
			t.Fatalf("%s CollectLogFileRefs = %d refs, want 1", loc, len(refs))
		}

		visitor, err := f.collectPersistedLogBuffer(ctx, pos, 0)
		if err != nil {
			t.Fatalf("%s collectPersistedLogBuffer: %v", loc, err)
		}
		entry, err := visitor.GetNext()
		visitor.Close()
		if err != nil || entry.GetTsNs() != entryTsNs {
			t.Fatalf("%s visitor.GetNext() = (%v, %v), want TsNs=%d", loc, entry, err, entryTsNs)
		}
	}
}

func TestPersistedLogReadsAcrossDayBoundaries(t *testing.T) {
	t.Run("midnight scan start when previous day has no 23-59 file", func(t *testing.T) {
		f, _ := newTestFilerWithStubStore(t)
		ctx := context.Background()
		for _, dir := range []string{
			SystemLogDir,
			SystemLogDir + "/2026-10-27",
			SystemLogDir + "/2026-10-28",
		} {
			if err := f.Store.InsertEntry(ctx, &Entry{FullPath: util.FullPath(dir), Attr: Attr{Mode: 0o755 | 1<<31}}); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.Store.InsertEntry(ctx, &Entry{
			FullPath: util.NewFullPath(SystemLogDir+"/2026-10-27", "23-58.filerA"),
			Chunks:   []*filer_pb.FileChunk{{FileId: "1,0prev", Size: 1}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.Store.InsertEntry(ctx, &Entry{
			FullPath: util.NewFullPath(SystemLogDir+"/2026-10-28", "00-00.filerA"),
			Chunks:   []*filer_pb.FileChunk{{FileId: "1,0curr", Size: 1}},
		}); err != nil {
			t.Fatal(err)
		}

		start := time.Date(2026, 10, 28, 0, 0, 30, 0, time.UTC)
		wantTsNs := time.Date(2026, 10, 28, 0, 0, 45, 0, time.UTC).UnixNano()

		origLoad := loadLogFileEntriesFn
		loadLogFileEntriesFn = func(_ *wdclient.MasterClient, c *filer_pb.FileChunk) ([]*filer_pb.LogEntry, bool, error) {
			if c.GetFileIdString() == "1,0curr" {
				return []*filer_pb.LogEntry{{TsNs: wantTsNs}}, true, nil
			}
			return nil, true, nil
		}
		defer func() { loadLogFileEntriesFn = origLoad }()

		visitor, err := f.collectPersistedLogBuffer(ctx, log_buffer.NewMessagePosition(start.UnixNano(), 0), 0)
		if err != nil {
			t.Fatal(err)
		}
		defer visitor.Close()

		entry, err := visitor.GetNext()
		if err != nil || entry.GetTsNs() != wantTsNs {
			t.Fatalf("GetNext() = (%v, %v), want TsNs=%d", entry, err, wantTsNs)
		}
	})

	t.Run("filer absent on intermediate day resumes on later day", func(t *testing.T) {
		f, _ := newTestFilerWithStubStore(t)
		ctx := context.Background()
		for _, dir := range []string{
			SystemLogDir,
			SystemLogDir + "/2026-10-27",
			SystemLogDir + "/2026-10-28",
			SystemLogDir + "/2026-10-29",
		} {
			if err := f.Store.InsertEntry(ctx, &Entry{FullPath: util.FullPath(dir), Attr: Attr{Mode: 0o755 | 1<<31}}); err != nil {
				t.Fatal(err)
			}
		}

		type seededFile struct {
			day, name, chunkId string
			tsNs               int64
		}
		tA1 := time.Date(2026, 10, 27, 10, 0, 10, 0, time.UTC).UnixNano()
		tB1 := time.Date(2026, 10, 27, 10, 0, 20, 0, time.UTC).UnixNano()
		tB2 := time.Date(2026, 10, 27, 10, 1, 20, 0, time.UTC).UnixNano()
		tB3 := time.Date(2026, 10, 28, 10, 0, 20, 0, time.UTC).UnixNano()
		tB4 := time.Date(2026, 10, 28, 10, 1, 20, 0, time.UTC).UnixNano()
		tA2 := time.Date(2026, 10, 29, 10, 0, 10, 0, time.UTC).UnixNano()

		files := []seededFile{
			{"2026-10-27", "10-00.filerA", "1,0a1", tA1},
			{"2026-10-27", "10-00.filerB", "1,0b1", tB1},
			{"2026-10-27", "10-01.filerB", "1,0b2", tB2},
			{"2026-10-28", "10-00.filerB", "1,0b3", tB3},
			{"2026-10-28", "10-01.filerB", "1,0b4", tB4},
			{"2026-10-29", "10-00.filerA", "1,0a2", tA2},
		}
		byChunk := map[string]int64{}
		for _, sf := range files {
			byChunk[sf.chunkId] = sf.tsNs
			if err := f.Store.InsertEntry(ctx, &Entry{
				FullPath: util.NewFullPath(SystemLogDir+"/"+sf.day, sf.name),
				Chunks:   []*filer_pb.FileChunk{{FileId: sf.chunkId, Size: 1}},
			}); err != nil {
				t.Fatal(err)
			}
		}

		origLoad := loadLogFileEntriesFn
		loadLogFileEntriesFn = func(_ *wdclient.MasterClient, c *filer_pb.FileChunk) ([]*filer_pb.LogEntry, bool, error) {
			if ts, ok := byChunk[c.GetFileIdString()]; ok {
				return []*filer_pb.LogEntry{{TsNs: ts}}, true, nil
			}
			return nil, true, nil
		}
		defer func() { loadLogFileEntriesFn = origLoad }()

		start := time.Date(2026, 10, 27, 10, 0, 0, 0, time.UTC)
		visitor, err := f.collectPersistedLogBuffer(ctx, log_buffer.NewMessagePosition(start.UnixNano(), 0), 0)
		if err != nil {
			t.Fatal(err)
		}
		defer visitor.Close()

		var got []int64
		for {
			entry, err := visitor.GetNext()
			if err != nil {
				break
			}
			got = append(got, entry.GetTsNs())
		}
		want := []int64{tA1, tB1, tB2, tB3, tB4, tA2}
		if len(got) != len(want) {
			t.Fatalf("got %d entries %v, want %d %v", len(got), got, len(want), want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("entry[%d] = %d, want %d", i, got[i], want[i])
			}
		}
	})
}

// countingListStore counts the entries the store's listings hand out.
type countingListStore struct {
	*stubFilerStore
	listed atomic.Int64
}

func (s *countingListStore) ListDirectoryEntries(ctx context.Context, dirPath util.FullPath, startFileName string, includeStartFile bool, limit int64, eachEntryFunc ListEachEntryFunc) (string, error) {
	return s.stubFilerStore.ListDirectoryEntries(ctx, dirPath, startFileName, includeStartFile, limit, func(entry *Entry) (bool, error) {
		s.listed.Add(1)
		return eachEntryFunc(entry)
	})
}

func (s *countingListStore) ListDirectoryPrefixedEntries(ctx context.Context, dirPath util.FullPath, startFileName string, includeStartFile bool, limit int64, prefix string, eachEntryFunc ListEachEntryFunc) (string, error) {
	return s.stubFilerStore.ListDirectoryPrefixedEntries(ctx, dirPath, startFileName, includeStartFile, limit, prefix, func(entry *Entry) (bool, error) {
		s.listed.Add(1)
		return eachEntryFunc(entry)
	})
}

var listingTestFilerIds = []string{"0000abcd", "0000beef", "0000cafe"}

// fillLogDay puts one log file per minute and filer, up to lastMinute, into
// the day's metadata log directory, the way the filers write them.
func fillLogDay(store *stubFilerStore, day string, lastMinute int, withChunks bool) {
	dayDir := util.NewFullPath(SystemLogDir, day)
	store.entries[string(dayDir)] = &Entry{FullPath: dayDir, Attr: Attr{Mode: os.ModeDir | 0755}}
	for m := 0; m <= lastMinute; m++ {
		for _, filerId := range listingTestFilerIds {
			p := util.NewFullPath(string(dayDir), fmt.Sprintf("%02d-%02d.%s", m/60, m%60, filerId))
			entry := &Entry{FullPath: p}
			if withChunks {
				entry.Chunks = []*filer_pb.FileChunk{{FileId: "1,0a", Size: 10}}
			}
			store.entries[string(p)] = entry
		}
	}
}

// The scan for a cursor at 12:30:30 starts one flush interval earlier, at
// 12:29:30, so it wants the files of 12-29 and 12-30 from each filer.
var listingTestCursor = time.Date(2026, 10, 25, 12, 30, 30, 0, time.UTC)

// TestCollectLogFileRefsListsFromScanStart: the start day's files before the
// scan start's minute are not listed at all, and the refs are the ones a
// whole-day listing followed by the name filter gave.
func TestCollectLogFileRefsListsFromScanStart(t *testing.T) {
	store := &countingListStore{stubFilerStore: newStubFilerStore()}
	f := newReplayTestFiler(store)
	fillLogDay(store.stubFilerStore, "2026-10-25", 12*60+30, true)

	refs, _, err := f.CollectLogFileRefs(context.Background(), log_buffer.NewMessagePosition(listingTestCursor.UnixNano(), -2), 0)
	if err != nil {
		t.Fatalf("CollectLogFileRefs: %v", err)
	}
	want := map[int64]int{
		time.Date(2026, 10, 25, 12, 29, 0, 0, time.UTC).UnixNano(): len(listingTestFilerIds),
		time.Date(2026, 10, 25, 12, 30, 0, 0, time.UTC).UnixNano(): len(listingTestFilerIds),
	}
	got := map[int64]int{}
	for _, ref := range refs {
		got[ref.FileTsNs]++
	}
	if len(got) != len(want) || got[time.Date(2026, 10, 25, 12, 29, 0, 0, time.UTC).UnixNano()] != len(listingTestFilerIds) || got[time.Date(2026, 10, 25, 12, 30, 0, 0, time.UTC).UnixNano()] != len(listingTestFilerIds) {
		t.Fatalf("refs by file minute = %v, want %v", got, want)
	}
	// the day directory, then the six files
	if n := store.listed.Load(); n != 1+2*int64(len(listingTestFilerIds)) {
		t.Fatalf("listed %d entries for %d log files", n, len(refs))
	}
}

// TestPersistedLogScanListsFromScanStart: the same for the pass that reads the
// persisted log for a subscription.
func TestPersistedLogScanListsFromScanStart(t *testing.T) {
	store := &countingListStore{stubFilerStore: newStubFilerStore()}
	f := newReplayTestFiler(store)
	// cached mode: the files hold no chunks, so nothing is read from volumes
	f.persistedLogCache = newPersistedLogCache(1 << 20)
	fillLogDay(store.stubFilerStore, "2026-10-25", 12*60+30, false)

	v, err := f.collectPersistedLogBuffer(context.Background(), log_buffer.NewMessagePosition(listingTestCursor.UnixNano(), -2), 0)
	if err != nil {
		t.Fatalf("collectPersistedLogBuffer: %v", err)
	}
	if len(v.perFilerIteratorMap) != len(listingTestFilerIds) {
		t.Fatalf("iterators for %d filers, want %d", len(v.perFilerIteratorMap), len(listingTestFilerIds))
	}
	// the day directory, then the six files
	if n := store.listed.Load(); n != 1+2*int64(len(listingTestFilerIds)) {
		t.Fatalf("listed %d entries, want %d", n, 1+2*len(listingTestFilerIds))
	}
}

// TestCollectLogFileRefsListsLaterDaysWhole: only the start day is listed from
// the scan start's minute; a scan that runs into the next day lists that day
// from its beginning.
func TestCollectLogFileRefsListsLaterDaysWhole(t *testing.T) {
	store := &countingListStore{stubFilerStore: newStubFilerStore()}
	f := newReplayTestFiler(store)
	fillLogDay(store.stubFilerStore, "2026-10-25", 24*60-1, true)
	fillLogDay(store.stubFilerStore, "2026-10-26", 9, true)

	cursor := time.Date(2026, 10, 25, 23, 58, 30, 0, time.UTC)
	refs, _, err := f.CollectLogFileRefs(context.Background(), log_buffer.NewMessagePosition(cursor.UnixNano(), -2), 0)
	if err != nil {
		t.Fatalf("CollectLogFileRefs: %v", err)
	}
	// 23-57, 23-58 and 23-59 of the first day, then 00-00 to 00-09
	if wantRefs := (3 + 10) * len(listingTestFilerIds); len(refs) != wantRefs {
		t.Fatalf("refs = %d, want %d", len(refs), wantRefs)
	}
	// two day directories, then the files
	if n := store.listed.Load(); n != 2+int64(len(refs)) {
		t.Fatalf("listed %d entries for %d log files", n, len(refs))
	}
}

// unorderedListStore lists like countingListStore but declares its listings
// unordered, as the Elasticsearch store does.
type unorderedListStore struct{ *countingListStore }

func (s *unorderedListStore) ListsUnordered() bool { return true }

// TestLogListingsOnUnorderedStoreListWholeDay: a store whose listings are not
// in name order cannot start at the scan start's minute, so there both passes
// list the whole start day, and still find the same files.
func TestLogListingsOnUnorderedStoreListWholeDay(t *testing.T) {
	wholeDay := int64(1 + (12*60+31)*len(listingTestFilerIds))
	newStore := func(withChunks bool) (*countingListStore, *Filer) {
		counting := &countingListStore{stubFilerStore: newStubFilerStore()}
		f := newReplayTestFiler(&unorderedListStore{countingListStore: counting})
		f.persistedLogCache = newPersistedLogCache(1 << 20)
		fillLogDay(counting.stubFilerStore, "2026-10-25", 12*60+30, withChunks)
		return counting, f
	}

	t.Run("CollectLogFileRefs", func(t *testing.T) {
		store, f := newStore(true)
		refs, _, err := f.CollectLogFileRefs(context.Background(), log_buffer.NewMessagePosition(listingTestCursor.UnixNano(), -2), 0)
		if err != nil {
			t.Fatalf("CollectLogFileRefs: %v", err)
		}
		if len(refs) != 2*len(listingTestFilerIds) {
			t.Fatalf("refs = %d, want %d", len(refs), 2*len(listingTestFilerIds))
		}
		if n := store.listed.Load(); n != wholeDay {
			t.Fatalf("listed %d entries, want the whole day: %d", n, wholeDay)
		}
	})
	t.Run("persisted log scan", func(t *testing.T) {
		store, f := newStore(false)
		v, err := f.collectPersistedLogBuffer(context.Background(), log_buffer.NewMessagePosition(listingTestCursor.UnixNano(), -2), 0)
		if err != nil {
			t.Fatalf("collectPersistedLogBuffer: %v", err)
		}
		if len(v.perFilerIteratorMap) != len(listingTestFilerIds) {
			t.Fatalf("iterators for %d filers, want %d", len(v.perFilerIteratorMap), len(listingTestFilerIds))
		}
		if n := store.listed.Load(); n != wholeDay {
			t.Fatalf("listed %d entries, want the whole day: %d", n, wholeDay)
		}
	})
}

// TestLogListingsOnUnorderedDayStoreListWholeDay: a path-specific store that
// serves the start day's directory decides how that day is listed, even when
// the default store lists in name order.
func TestLogListingsOnUnorderedDayStoreListWholeDay(t *testing.T) {
	ordered := &countingListStore{stubFilerStore: newStubFilerStore()}
	fillLogDay(ordered.stubFilerStore, "2026-10-25", 12*60+30, true)
	dayDir := string(util.NewFullPath(SystemLogDir, "2026-10-25"))
	day := &countingListStore{stubFilerStore: newStubFilerStore()}
	for p, entry := range ordered.entries {
		if strings.HasPrefix(p, dayDir+"/") {
			entry.FullPath = util.FullPath(p[len(dayDir):])
			day.entries[p[len(dayDir):]] = entry
			delete(ordered.entries, p)
		}
	}
	f := newReplayTestFiler(ordered)
	f.Store.AddPathSpecificStore(dayDir+"/", "logday", &unorderedListStore{countingListStore: day})

	refs, _, err := f.CollectLogFileRefs(context.Background(), log_buffer.NewMessagePosition(listingTestCursor.UnixNano(), -2), 0)
	if err != nil {
		t.Fatalf("CollectLogFileRefs: %v", err)
	}
	if len(refs) != 2*len(listingTestFilerIds) {
		t.Fatalf("refs = %d, want %d", len(refs), 2*len(listingTestFilerIds))
	}
	if n, wholeDay := day.listed.Load(), int64((12*60+31)*len(listingTestFilerIds)); n != wholeDay {
		t.Fatalf("day store listed %d entries, want the whole day: %d", n, wholeDay)
	}
}
