package asyncloguploader

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func filesWithSuffix(t *testing.T, dir, suffix string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var out []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), suffix) {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

func TestWindowBoundaries_LocalClock(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+1800)
	at := time.Date(2026, 11, 29, 1, 37, 39, 0, ist)
	assert.Equal(t, time.Date(2026, 11, 29, 1, 0, 0, 0, ist), windowStart(at, time.Hour), "hours start on the local hour, not the UTC one")
	assert.Equal(t, time.Date(2026, 11, 29, 2, 0, 0, 0, ist), nextBoundary(at, time.Hour))
	assert.Equal(t, time.Date(2026, 11, 29, 1, 30, 0, 0, ist), windowStart(at, 15*time.Minute))
	end := time.Date(2026, 11, 29, 23, 59, 59, 0, ist)
	assert.Equal(t, time.Date(2026, 11, 30, 0, 0, 0, 0, ist), nextBoundary(end, time.Hour), "last hour rolls into the next day")
	exact := time.Date(2026, 11, 29, 2, 0, 0, 0, ist)
	assert.Equal(t, exact, windowStart(exact, time.Hour))
}

func TestConfig_RotateIntervalValidation(t *testing.T) {
	for _, ok := range []time.Duration{0, time.Minute, 15 * time.Minute, time.Hour, 24 * time.Hour} {
		c := DefaultConfig(filepath.Join(t.TempDir(), "e.log"))
		c.RotateInterval = ok
		assert.NoError(t, c.Validate(), ok.String())
	}
	for _, bad := range []time.Duration{-time.Second, 30 * time.Second, 7 * time.Minute, 25 * time.Hour} {
		c := DefaultConfig(filepath.Join(t.TempDir(), "e.log"))
		c.RotateInterval = bad
		err := c.Validate()
		require.Error(t, err, bad.String())
		assert.Contains(t, err.Error(), "RotateInterval")
	}
}

func TestSizeFileWriter_RotateBefore(t *testing.T) {
	newWriter := func(t *testing.T) (*SizeFileWriter, string) {
		dir := t.TempDir()
		c := DefaultConfig(filepath.Join(dir, "event.log"))
		c.MaxFileSize = 0 // size rotation off: only time rotation acts
		w, err := NewSizeFileWriter(c, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.Close() })
		return w, dir
	}

	t.Run("file with data is closed as .log and a new file opened", func(t *testing.T) {
		w, dir := newWriter(t)
		_, err := w.WriteVectored([][]byte{[]byte("window-one")})
		require.NoError(t, err)
		first := w.filePath
		time.Sleep(1100 * time.Millisecond) // file names have one-second resolution

		require.NoError(t, w.RotateBefore(time.Now()))
		logs := filesWithSuffix(t, dir, ".log")
		require.Len(t, logs, 1)
		assert.Equal(t, strings.TrimSuffix(first, ".tmp"), logs[0])
		got, _ := os.ReadFile(logs[0])
		assert.True(t, bytes.HasPrefix(got, []byte("window-one")))
		assert.NotEqual(t, first, w.filePath)
		assert.Equal(t, int64(0), w.fileOffset.Load())
	})

	t.Run("empty file is deleted, not uploaded", func(t *testing.T) {
		w, dir := newWriter(t)
		first := w.filePath
		time.Sleep(1100 * time.Millisecond)

		require.NoError(t, w.RotateBefore(time.Now()))
		assert.Empty(t, filesWithSuffix(t, dir, ".log"))
		_, err := os.Stat(first)
		assert.True(t, os.IsNotExist(err), "the empty file is removed")
		assert.Len(t, filesWithSuffix(t, dir, ".log.tmp"), 1, "a new file is open")
	})

	t.Run("file opened after the boundary is left alone", func(t *testing.T) {
		w, dir := newWriter(t)
		_, err := w.WriteVectored([][]byte{[]byte("x")})
		require.NoError(t, err)
		require.NoError(t, w.RotateBefore(time.Now().Add(-time.Hour)))
		assert.Empty(t, filesWithSuffix(t, dir, ".log"))
	})

	t.Run("next file pre-created before the boundary is replaced", func(t *testing.T) {
		w, dir := newWriter(t)
		_, err := w.WriteVectored([][]byte{[]byte("y")})
		require.NoError(t, err)
		time.Sleep(1100 * time.Millisecond)    // distinct name from the current file
		require.NoError(t, w.createNextFile()) // as the 90% proactive path does
		staleNext := w.nextFilePath
		time.Sleep(1100 * time.Millisecond)

		require.NoError(t, w.RotateBefore(time.Now()))
		_, err = os.Stat(staleNext)
		assert.True(t, os.IsNotExist(err), "a next file named for the old window is dropped")
		assert.NotEqual(t, staleNext, w.filePath)
		assert.Len(t, filesWithSuffix(t, dir, ".log"), 1)
	})
}

// Records smaller than a shard never trigger a size flush; the window rotation must still write them out.
func TestLogger_FlushAllAndRotate_WritesPartlyFilledBuffers(t *testing.T) {
	dir := t.TempDir()
	c := DefaultConfig(filepath.Join(dir, "event.log"))
	c.BufferSize = 8 * 1024 * 1024
	c.NumShards = 4
	c.RotateInterval = time.Hour
	l, err := NewLogger(c, "event")
	require.NoError(t, err)

	marker := []byte("partly-filled-window-record")
	for i := 0; i < 20; i++ {
		l.LogBytes(marker)
	}
	assert.Empty(t, filesWithSuffix(t, dir, ".log"), "nothing reaches disk before the window ends")
	time.Sleep(1100 * time.Millisecond)

	pending := l.flushAllAndRotate(nil, time.Now())
	assert.Empty(t, pending)
	logs := filesWithSuffix(t, dir, ".log")
	require.Len(t, logs, 1, "the window's file is closed for upload")
	got, err := os.ReadFile(logs[0])
	require.NoError(t, err)
	assert.Equal(t, 20, bytes.Count(got, marker), "every record of the window is in its file")

	// Records after the rotation go to the new file.
	l.LogBytes(marker)
	require.NoError(t, l.Close())
	assert.Len(t, filesWithSuffix(t, dir, ".log"), 2)
}
