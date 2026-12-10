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

func TestConfig_RotateIntervalValidation(t *testing.T) {
	for _, ok := range []time.Duration{0, time.Minute, 7 * time.Minute, time.Hour, 25 * time.Hour} {
		c := DefaultConfig(filepath.Join(t.TempDir(), "e.log"))
		c.RotateInterval = ok
		assert.NoError(t, c.Validate(), ok.String())
	}
	for _, bad := range []time.Duration{-time.Second, 30 * time.Second} {
		c := DefaultConfig(filepath.Join(t.TempDir(), "e.log"))
		c.RotateInterval = bad
		err := c.Validate()
		require.Error(t, err, bad.String())
		assert.Contains(t, err.Error(), "RotateInterval")
	}
}

func newAgeWriter(t *testing.T, maxFileSize int64) (*SizeFileWriter, string) {
	t.Helper()
	dir := t.TempDir()
	c := DefaultConfig(filepath.Join(dir, "event.log"))
	c.MaxFileSize = maxFileSize
	c.RotateInterval = time.Hour
	w, err := NewSizeFileWriter(c, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	return w, dir
}

// File names have one-second resolution: wait so a new file never shares the current file's name.
func nextSecond() { time.Sleep(1100 * time.Millisecond) }

func TestSizeFileWriter_RotateIfOlderThan(t *testing.T) {
	t.Run("old file with data is closed as .log and a new file opened", func(t *testing.T) {
		w, dir := newAgeWriter(t, 0)
		_, err := w.WriteVectored([][]byte{[]byte("hour-one")})
		require.NoError(t, err)
		first := w.filePath
		nextSecond()
		w.openedAt = time.Now().Add(-time.Hour)

		require.NoError(t, w.RotateIfOlderThan(time.Hour))
		logs := filesWithSuffix(t, dir, ".log")
		require.Len(t, logs, 1)
		assert.Equal(t, strings.TrimSuffix(first, ".tmp"), logs[0])
		got, _ := os.ReadFile(logs[0])
		assert.True(t, bytes.HasPrefix(got, []byte("hour-one")))
		assert.NotEqual(t, first, w.filePath)
		assert.Equal(t, int64(0), w.fileOffset.Load())
		assert.WithinDuration(t, time.Now(), w.OpenedAt(), 2*time.Second, "the new file's age starts now")
	})

	t.Run("old empty file is deleted, not uploaded", func(t *testing.T) {
		w, dir := newAgeWriter(t, 0)
		first := w.filePath
		nextSecond()
		w.openedAt = time.Now().Add(-2 * time.Hour)

		require.NoError(t, w.RotateIfOlderThan(time.Hour))
		assert.Empty(t, filesWithSuffix(t, dir, ".log"))
		_, err := os.Stat(first)
		assert.True(t, os.IsNotExist(err), "the empty file is removed")
		assert.Len(t, filesWithSuffix(t, dir, ".log.tmp"), 1, "a new file is open")
	})

	t.Run("younger file is left alone", func(t *testing.T) {
		w, dir := newAgeWriter(t, 0)
		_, err := w.WriteVectored([][]byte{[]byte("x")})
		require.NoError(t, err)
		w.openedAt = time.Now().Add(-59 * time.Minute)
		require.NoError(t, w.RotateIfOlderThan(time.Hour))
		assert.Empty(t, filesWithSuffix(t, dir, ".log"))
	})

	t.Run("next file pre-created long before is replaced", func(t *testing.T) {
		w, dir := newAgeWriter(t, 0)
		_, err := w.WriteVectored([][]byte{[]byte("y")})
		require.NoError(t, err)
		nextSecond()
		require.NoError(t, w.createNextFile()) // as the 90% size path does
		staleNext := w.nextFilePath
		nextSecond()
		w.openedAt = time.Now().Add(-time.Hour)
		w.nextOpenedAt = time.Now().Add(-50 * time.Minute) // made by the 90% rule 50 minutes ago

		require.NoError(t, w.RotateIfOlderThan(time.Hour))
		_, err = os.Stat(staleNext)
		assert.True(t, os.IsNotExist(err), "a next file carrying an old time is dropped")
		assert.NotEqual(t, staleNext, w.filePath)
		assert.Len(t, filesWithSuffix(t, dir, ".log"), 1)
	})

	t.Run("next file pre-created just before is used", func(t *testing.T) {
		w, _ := newAgeWriter(t, 0)
		_, err := w.WriteVectored([][]byte{[]byte("z")})
		require.NoError(t, err)
		nextSecond()
		require.NoError(t, w.createNextFile())
		freshNext := w.nextFilePath
		w.openedAt = time.Now().Add(-time.Hour)

		require.NoError(t, w.RotateIfOlderThan(time.Hour))
		assert.Equal(t, freshNext, w.filePath, "the swap reuses the pre-created file")
	})
}

// The size check before every write also enforces the age limit: 128 MB or one hour, whichever first.
func TestSizeFileWriter_WriteRotatesOldFile(t *testing.T) {
	w, dir := newAgeWriter(t, 128<<20)
	_, err := w.WriteVectored([][]byte{[]byte("old-hour")})
	require.NoError(t, err)
	nextSecond()
	w.openedAt = time.Now().Add(-61 * time.Minute)

	_, err = w.WriteVectored([][]byte{[]byte("new-hour")})
	require.NoError(t, err)
	logs := filesWithSuffix(t, dir, ".log")
	require.Len(t, logs, 1, "the hour-old file is closed before the write, though far below 128 MB")
	got, _ := os.ReadFile(logs[0])
	assert.True(t, bytes.HasPrefix(got, []byte("old-hour")))
	assert.False(t, bytes.Contains(got, []byte("new-hour")), "the new write goes to the new file")
	tmp := filesWithSuffix(t, dir, ".log.tmp")
	require.Len(t, tmp, 1)
	got, _ = os.ReadFile(tmp[0])
	assert.True(t, bytes.HasPrefix(got, []byte("new-hour")))
}

// The age rule does not pre-create a next file before the limit (prod: a spare exists only after the 90%
// size rule), so a shutdown just before the hour leaves no extra empty .log.tmp behind.
func TestSizeFileWriter_NoNextFileBeforeAgeLimit(t *testing.T) {
	w, _ := newAgeWriter(t, 128<<20)
	w.openedAt = time.Now().Add(-30 * time.Minute)
	_, err := w.WriteVectored([][]byte{[]byte("a")})
	require.NoError(t, err)
	assert.Nil(t, w.nextFile, "nothing pre-created half way through the hour")

	nextSecond()
	w.openedAt = time.Now().Add(-time.Hour + 5*time.Second)
	_, err = w.WriteVectored([][]byte{[]byte("b")})
	require.NoError(t, err)
	assert.Nil(t, w.nextFile, "no next file 5s before the hour is up")
	assert.Empty(t, filesWithSuffix(t, w.baseDir, ".log"), "the file itself is not closed yet")
}

// A failed age rotation fails the write, exactly like a failed 128 MB rotation (prod behaviour).
func TestSizeFileWriter_AgeRotationFailureFailsWriteLikeSizeRotation(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	for _, tc := range []struct {
		name    string
		maxSize int64
		prepare func(w *SizeFileWriter)
	}{
		{"age limit", 128 << 20, func(w *SizeFileWriter) { w.openedAt = time.Now().Add(-2 * time.Hour) }},
		{"size limit (existing behaviour)", 4, func(w *SizeFileWriter) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, dir := newAgeWriter(t, tc.maxSize)
			_, err := w.WriteVectored([][]byte{[]byte("first")})
			require.NoError(t, err)
			nextSecond()
			tc.prepare(w)
			require.NoError(t, os.Chmod(dir, 0o500)) // no new files can be created
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

			_, err = w.WriteVectored([][]byte{[]byte("second")})
			require.Error(t, err, "the write fails when the next file cannot be created")
			require.NoError(t, os.Chmod(dir, 0o700))
			got, _ := os.ReadFile(w.filePath)
			assert.False(t, bytes.Contains(got, []byte("second")))
		})
	}
}

func TestSizeFileWriter_PrepareNext(t *testing.T) {
	w, dir := newAgeWriter(t, 0)
	nextSecond()
	require.NoError(t, w.PrepareNext())
	require.NotNil(t, w.nextFile)
	first := w.nextFilePath
	require.NoError(t, w.PrepareNext())
	assert.Equal(t, first, w.nextFilePath, "an existing next file is kept")

	if os.Geteuid() == 0 {
		return
	}
	w2, dir2 := newAgeWriter(t, 0)
	_ = dir
	nextSecond()
	require.NoError(t, os.Chmod(dir2, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dir2, 0o700) })
	assert.Error(t, w2.PrepareNext(), "reports when the next file cannot be created")
	assert.Nil(t, w2.nextFile)
}

func TestRotateRetryBackoff(t *testing.T) {
	assert.Equal(t, 30*time.Second, rotateRetryBackoff(0))
	assert.Equal(t, time.Minute, rotateRetryBackoff(1))
	assert.Equal(t, 5*time.Minute, rotateRetryBackoff(2))
	assert.Equal(t, 5*time.Minute, rotateRetryBackoff(10))
}

// Records smaller than a shard never trigger a size flush; the age rotation must still write them out.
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
	assert.Empty(t, filesWithSuffix(t, dir, ".log"), "nothing reaches disk before the file is due")
	nextSecond()

	pending := l.flushAllAndRotate(nil, time.Second)
	assert.Empty(t, pending)
	logs := filesWithSuffix(t, dir, ".log")
	require.Len(t, logs, 1, "the due file is closed for upload")
	got, err := os.ReadFile(logs[0])
	require.NoError(t, err)
	assert.Equal(t, 20, bytes.Count(got, marker), "every buffered record is in the closed file")

	// Records after the rotation go to the new file.
	l.LogBytes(marker)
	require.NoError(t, l.Close())
	assert.Len(t, filesWithSuffix(t, dir, ".log"), 2)
}
