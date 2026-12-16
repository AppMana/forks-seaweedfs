package fuse_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A publishes a prefix. B replaces the same staging path and renames it.
// A's pending flush must not recreate the staging path with a reference to
// the prefix that B retired. A writer seeing ESTALE or ENOENT can retry.
// Read via the filer: A's mount can still have every deleted byte cached.
func TestCrossMountReplacedStagingFile(t *testing.T) {
	config := DefaultTestConfig()
	config.ChunkSizeMB = 2
	fw := NewFuseTestFramework(t, config)
	defer fw.Cleanup()
	require.NoError(t, fw.Setup(config))
	a, unmount := fw.mountSecond(t, 250*time.Millisecond)
	defer unmount()
	b := fw.GetMountPoint()
	makePayload := func(seed int64) []byte {
		payload := make([]byte, 5<<20)
		_, err := rand.New(rand.NewSource(seed)).Read(payload)
		require.NoError(t, err)
		return payload
	}
	first, second := makePayload(1), makePayload(2)
	const name = "object.bin"
	temp := func(dir string) string { return filepath.Join(dir, name+".tmp") }
	file, err := os.Create(temp(a))
	require.NoError(t, err)
	t.Cleanup(func() { file.Close() })
	const prefix = 512 << 10
	_, err = file.Write(first[:prefix])
	require.NoError(t, err)
	require.NoError(t, file.Sync())
	_, err = file.Write(first[prefix:])
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(temp(b), second, 0600))
	require.NoError(t, os.Rename(temp(b), filepath.Join(b, name)))
	closeErr := file.Close()
	var renameErr error
	if closeErr == nil {
		renameErr = os.Rename(temp(a), filepath.Join(a, name))
	}
	t.Logf("late writer close=%v rename=%v", closeErr, renameErr)
	for _, err := range []error{closeErr, renameErr} {
		if err != nil {
			require.True(t, errors.Is(err, syscall.EIO) || errors.Is(err, syscall.ESTALE) || errors.Is(err, syscall.ENOENT), "unexpected stale-writer error: %v", err)
		}
	}
	// Wait for the asynchronous chunk deletion queue. A metadata-only
	// success, or an immediate read from the writer, misses this failure.
	time.Sleep(2 * time.Second)
	client := http.Client{Timeout: 10 * time.Second}
	metaResp, err := client.Get("http://" + fw.GetFilerAddr() + "/" + name + "?metadata=true")
	require.NoError(t, err)
	defer metaResp.Body.Close()
	require.Equal(t, http.StatusOK, metaResp.StatusCode)
	var meta struct {
		Chunks []struct {
			FileID string `json:"file_id"`
		} `json:"chunks"`
	}
	require.NoError(t, json.NewDecoder(metaResp.Body).Decode(&meta))
	require.NotEmpty(t, meta.Chunks)
	for _, chunk := range meta.Chunks {
		volumeID := strings.SplitN(chunk.FileID, ",", 2)[0]
		lookupResp, lookupErr := client.Get("http://" + fw.GetMasterAddr() + "/dir/lookup?volumeId=" + volumeID)
		require.NoError(t, lookupErr)
		require.Equal(t, http.StatusOK, lookupResp.StatusCode)
		var lookup struct {
			Locations []struct {
				URL string `json:"url"`
			} `json:"locations"`
		}
		require.NoError(t, json.NewDecoder(lookupResp.Body).Decode(&lookup))
		lookupResp.Body.Close()
		require.NotEmpty(t, lookup.Locations)
		for _, location := range lookup.Locations {
			chunkResp, chunkErr := client.Get("http://" + location.URL + "/" + chunk.FileID)
			require.NoError(t, chunkErr)
			chunkResp.Body.Close()
			require.Equalf(t, http.StatusOK, chunkResp.StatusCode, "published metadata references deleted chunk %s", chunk.FileID)
		}
	}
	resp, err := client.Get("http://" + fw.GetFilerAddr() + "/" + name)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.True(t, bytes.Equal(got, second) || bytes.Equal(got, first), "published object (%d bytes) is neither writer's complete stream", len(got))
}
