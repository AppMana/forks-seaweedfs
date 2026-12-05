package etcd

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"go.etcd.io/etcd/api/v3/mvccpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/seaweedfs/seaweedfs/weed/filer"
	weed_util "github.com/seaweedfs/seaweedfs/weed/util"
)

var _ filer.EntryScanner = (*EtcdStore)(nil)

var scanPageSize int64 = 1000

// scanSplitCount is how many keys a range may hold before the scan splits it
// instead of paging through it. etcd counts every key of a ranged read's
// [key, end) under its index lock whatever the limit, so each page costs the
// range's remaining size and holds up the filer's other requests for that
// long. Splitting bounds the pages' counts to scanSplitCount and has the scan
// count each key once per level at which its prefix diverges.
var scanSplitCount = 10 * scanPageSize

type scanRevisionKey struct{}

// atScanRevision pins a read made with a ScanEntries context to the scan's
// revision, so hard-link records resolve as of the same instant.
func atScanRevision(ctx context.Context, opts ...clientv3.OpOption) []clientv3.OpOption {
	if rev, ok := ctx.Value(scanRevisionKey{}).(int64); ok {
		opts = append(opts, clientv3.WithRev(rev))
	}
	return opts
}

// ScanEntries implements filer.EntryScanner. Every page is read at the
// revision of the first read, so a rename committed meanwhile shows up under
// exactly one of its names. If etcd compacts that revision before the scan
// ends, the scan fails rather than mixing revisions.
func (store *EtcdStore) ScanEntries(ctx context.Context, dirPath weed_util.FullPath, fn func(ctx context.Context, entry *filer.Entry) error) error {
	return scanEntries(ctx, store.client, store.etcdKeyPrefix, dirPath, fn)
}

func scanEntries(ctx context.Context, kv clientv3.KV, keyPrefix string, dirPath weed_util.FullPath, fn func(ctx context.Context, entry *filer.Entry) error) error {
	resp, err := kv.Get(ctx, keyPrefix+string(genKey(dirPath.DirAndName())))
	if err != nil {
		return fmt.Errorf("scan %s: %v", dirPath, err)
	}
	rev := resp.Header.Revision
	scanCtx := context.WithValue(ctx, scanRevisionKey{}, rev)
	if dirPath != "/" && len(resp.Kvs) > 0 {
		root := &filer.Entry{FullPath: dirPath}
		if err := root.DecodeAttributesAndChunks(weed_util.MaybeDecompressData(resp.Kvs[0].Value)); err != nil {
			return fmt.Errorf("scan decode %s: %v", dirPath, err)
		}
		if err := fn(scanCtx, root); err != nil {
			return err
		}
	}

	// Children of dirPath, then everything deeper; "/" covers both.
	prefixes := []string{string(dirPath)}
	if dirPath != "/" {
		prefixes = []string{string(genDirectoryKeyPrefix(dirPath, "")), string(dirPath) + "/"}
	}
	sanitized := map[weed_util.FullPath]struct{}{}
	for _, prefix := range prefixes {
		if err := scanPrefix(scanCtx, kv, keyPrefix, prefix, dirPath, rev, sanitized, fn); err != nil {
			return err
		}
	}
	return nil
}

func scanPrefix(ctx context.Context, kv clientv3.KV, keyPrefix, prefix string, dirPath weed_util.FullPath, rev int64, sanitized map[weed_util.FullPath]struct{}, fn func(ctx context.Context, entry *filer.Entry) error) error {
	s := &prefixScan{kv: kv, keyPrefix: keyPrefix, dirPath: dirPath, rev: rev, sanitized: sanitized, fn: fn}
	count, err := s.count(ctx, keyPrefix+prefix)
	if err != nil {
		return err
	}
	return s.scan(ctx, keyPrefix+prefix, count, false)
}

type prefixScan struct {
	kv        clientv3.KV
	keyPrefix string
	dirPath   weed_util.FullPath
	rev       int64
	sanitized map[weed_util.FullPath]struct{}
	fn        func(ctx context.Context, entry *filer.Entry) error
}

func (s *prefixScan) readErr(err error) error {
	if errors.Is(err, rpctypes.ErrCompacted) {
		return fmt.Errorf("scan %s: etcd compacted revision %d before the scan finished; rerun it, or keep more revisions (etcd --auto-compaction-retention): %w", s.dirPath, s.rev, err)
	}
	return fmt.Errorf("scan %s: %w", s.dirPath, err)
}

func (s *prefixScan) count(ctx context.Context, prefix string) (int64, error) {
	resp, err := s.kv.Get(ctx, prefix, clientv3.WithRange(clientv3.GetPrefixRangeEnd(prefix)), clientv3.WithCountOnly(), clientv3.WithRev(s.rev))
	if err != nil {
		return 0, s.readErr(err)
	}
	return resp.Count, nil
}

// scan yields, in key order, the count keys under prefix. diverges says the
// keys past prefix are known to share no longer prefix.
func (s *prefixScan) scan(ctx context.Context, prefix string, count int64, diverges bool) error {
	if count == 0 {
		return nil
	}
	if count <= scanSplitCount {
		return s.pages(ctx, prefix)
	}
	// The prefix itself sorts before every longer key under it.
	resp, err := s.kv.Get(ctx, prefix, clientv3.WithRev(s.rev))
	if err != nil {
		return s.readErr(err)
	}
	if err := s.yield(ctx, resp.Kvs); err != nil {
		return err
	}
	rest := count - int64(len(resp.Kvs))
	if rest == 0 {
		return nil
	}
	if !diverges {
		// Paths share long directory prefixes; going down one byte at a time
		// would count the subtree once per byte. The longest prefix of the
		// first key that still holds every key is found by bisection.
		first, err := s.kv.Get(ctx, prefix+"\x00", clientv3.WithRange(clientv3.GetPrefixRangeEnd(prefix)), clientv3.WithLimit(1), clientv3.WithKeysOnly(), clientv3.WithRev(s.rev))
		if err != nil {
			return s.readErr(err)
		}
		if len(first.Kvs) == 0 {
			return fmt.Errorf("scan %s: %d keys under %q at revision %d, none readable", s.dirPath, rest, prefix, s.rev)
		}
		key := string(first.Kvs[0].Key)
		lo, hi := len(prefix), len(key)
		for lo < hi {
			mid := (lo + hi + 1) / 2
			n, err := s.count(ctx, key[:mid])
			if err != nil {
				return err
			}
			if n == rest {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		if lo > len(prefix) {
			return s.scan(ctx, key[:lo], rest, true)
		}
	}
	for b := 0; b < 256; b++ {
		child := prefix + string([]byte{byte(b)})
		n, err := s.count(ctx, child)
		if err != nil {
			return err
		}
		if err := s.scan(ctx, child, n, false); err != nil {
			return err
		}
	}
	return nil
}

func (s *prefixScan) pages(ctx context.Context, prefix string) error {
	end := clientv3.GetPrefixRangeEnd(prefix)
	for start := prefix; ; {
		resp, err := s.kv.Get(ctx, start, clientv3.WithRange(end), clientv3.WithLimit(scanPageSize), clientv3.WithRev(s.rev))
		if err != nil {
			return s.readErr(err)
		}
		if err := s.yield(ctx, resp.Kvs); err != nil {
			return err
		}
		if !resp.More || len(resp.Kvs) == 0 {
			return nil
		}
		start = string(resp.Kvs[len(resp.Kvs)-1].Key) + "\x00"
	}
}

func (s *prefixScan) yield(ctx context.Context, kvs []*mvccpb.KeyValue) error {
	for _, item := range kvs {
		key := item.Key[len(s.keyPrefix):]
		name := getNameFromKey(key)
		if name == "" || len(name) == len(key) {
			continue
		}
		// Names are sanitized when stored, directories are not; the stream
		// needs valid UTF-8, and fsck must still count the chunks.
		rawDir := string(key[:len(key)-len(name)-1])
		dir := weed_util.SanitizeUTF8Name(rawDir)
		entry := &filer.Entry{FullPath: weed_util.NewFullPath(dir, name)}
		if err := entry.DecodeAttributesAndChunks(weed_util.MaybeDecompressData(item.Value)); err != nil {
			return fmt.Errorf("scan decode %s: %v", entry.FullPath, err)
		}
		// A hard-link record is stored under its own id (filer.NewHardLinkId).
		if bytes.Equal(entry.HardLinkId, key) {
			continue
		}
		if dir != rawDir {
			if err := claimSanitizedPath(ctx, s.kv, s.keyPrefix, s.rev, entry.FullPath, weed_util.NewFullPath(rawDir, name), s.sanitized); err != nil {
				return err
			}
		}
		if err := s.fn(ctx, entry); err != nil {
			return err
		}
	}
	return nil
}

// claimSanitizedPath fails the scan when the path an entry is reported under
// names a different entry, so acting on it (fsck deleting it) cannot reach
// another file.
func claimSanitizedPath(ctx context.Context, kv clientv3.KV, keyPrefix string, rev int64, p, rawPath weed_util.FullPath, sanitized map[weed_util.FullPath]struct{}) error {
	_, taken := sanitized[p]
	if !taken {
		resp, err := kv.Get(ctx, keyPrefix+string(genKey(p.DirAndName())), clientv3.WithRev(rev), clientv3.WithKeysOnly())
		if err != nil {
			return fmt.Errorf("scan lookup %s: %w", p, err)
		}
		taken = len(resp.Kvs) > 0
	}
	if taken {
		return fmt.Errorf("scan: entry %q has a directory that is not valid UTF-8 and would be reported as %s, which names another entry; rename or delete one of them", string(rawPath), p)
	}
	sanitized[p] = struct{}{}
	return nil
}
