package asyncloguploader

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/option"
)

// End-to-end upload against a GCS emulator (fake-gcs-server). Skipped unless ASYNCLOG_GCS_EMULATOR
// (host:port) is set, e.g.:
//
//	docker run -d -p 4443:4443 fsouza/fake-gcs-server -scheme http -public-host localhost:4443
//	ASYNCLOG_GCS_EMULATOR=localhost:4443 go test -run Emulator ./...
func emulatorUploader(t *testing.T, cfg GCSUploadConfig) (*Uploader, *storage.Client) {
	t.Helper()
	host := os.Getenv("ASYNCLOG_GCS_EMULATOR")
	if host == "" {
		t.Skip("ASYNCLOG_GCS_EMULATOR not set")
	}
	t.Setenv("STORAGE_EMULATOR_HOST", host)
	ctx := context.Background()
	tr := &http.Transport{}
	client, err := storage.NewClient(ctx, option.WithoutAuthentication(), option.WithHTTPClient(&http.Client{Transport: tr}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close(); tr.CloseIdleConnections() })
	_ = client.Bucket(cfg.Bucket).Create(ctx, "test-project", nil)
	require.NoError(t, cfg.Validate())
	u := &Uploader{config: cfg, client: client, chunkMgr: NewChunkManager(cfg.MaxChunksPerCompose), metricTags: getBaseTags(nil)}
	if cfg.ZstdEnabled {
		u.zstd, err = newZstdEncoder(cfg.ZstdLevel)
		require.NoError(t, err)
		t.Cleanup(func() { _ = u.zstd.Close() })
	}
	return u, client
}

func writeLocal(t *testing.T, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "model-a--pod-1_2026-11-29_01-37-39.log")
	require.NoError(t, os.WriteFile(p, data, 0o644))
	return p
}

func readObject(t *testing.T, c *storage.Client, bucket, name string) ([]byte, *storage.ObjectAttrs) {
	t.Helper()
	ctx := context.Background()
	a, err := c.Bucket(bucket).Object(name).Attrs(ctx)
	require.NoError(t, err, name)
	r, err := c.Bucket(bucket).Object(name).NewReader(ctx)
	require.NoError(t, err)
	defer r.Close()
	b, err := io.ReadAll(r)
	require.NoError(t, err)
	return b, a
}

func TestEmulator_UploadsRawAndZstdCopy(t *testing.T) {
	u, c := emulatorUploader(t, GCSUploadConfig{Bucket: "zst-test-both", ObjectPrefix: "raw-root", ChunkSize: 1 << 20,
		ZstdEnabled: true, ZstdObjectPrefix: "zst-root"})
	data := sampleLogFile(t, 1500, 1<<20) // 3 chunks: exercises compose (the emulator stalls on many parallel chunks)
	path := writeLocal(t, data)

	require.NoError(t, u.uploadFile(context.Background(), path))
	_, err := os.Stat(path)
	assert.True(t, os.IsNotExist(err), "local file deleted after upload")

	raw, rawAttrs := readObject(t, c, "zst-test-both", "raw-root/model-a/2026-11-29/01/model-a--pod-1_2026-11-29_01-37-39.log")
	assert.True(t, bytes.Equal(data, raw))
	zst, zAttrs := readObject(t, c, "zst-test-both", "zst-root/model-a/2026-11-29/01/model-a--pod-1_2026-11-29_01-37-39.log.zst")
	assert.Equal(t, "application/zstd", zAttrs.ContentType)
	assert.Equal(t, strconv.FormatInt(rawAttrs.Generation, 10), zAttrs.Metadata[MetaSrcGeneration], "zst records the .log generation")
	assert.False(t, zAttrs.CustomTime.IsZero(), "zst has CustomTime so daysSinceCustomTime lifecycle rules apply")
	assert.WithinDuration(t, time.Now(), zAttrs.CustomTime, time.Minute)
	dec, _ := zstd.NewReader(nil)
	defer dec.Close()
	back, err := dec.DecodeAll(zst, nil)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(data, back))
	if out := os.Getenv("ASYNCLOG_ZST_OUT"); out != "" { // hand the copy to an external reader check
		require.NoError(t, os.WriteFile(out, zst, 0o644))
		require.NoError(t, os.WriteFile(out+".src", data, 0o644))
	}
}

func TestEmulator_ZstdOnlySkipsRawAndMetadata(t *testing.T) {
	u, c := emulatorUploader(t, GCSUploadConfig{Bucket: "zst-test-only", ObjectPrefix: "raw-root",
		ZstdEnabled: true, ZstdOnly: true, ZstdObjectPrefix: "zst-root"})
	data := sampleLogFile(t, 50, 4096)
	require.NoError(t, u.uploadFile(context.Background(), writeLocal(t, data)))

	_, err := c.Bucket("zst-test-only").Object("raw-root/model-a/2026-11-29/01/model-a--pod-1_2026-11-29_01-37-39.log").Attrs(context.Background())
	assert.ErrorIs(t, err, storage.ErrObjectNotExist, "no raw .log in ZstdOnly mode")
	_, zAttrs := readObject(t, c, "zst-test-only", "zst-root/model-a/2026-11-29/01/model-a--pod-1_2026-11-29_01-37-39.log.zst")
	assert.NotContains(t, zAttrs.Metadata, MetaSrcGeneration)
	assert.False(t, zAttrs.CustomTime.IsZero(), "ZstdOnly copies get CustomTime too")
}

func TestEmulator_ZstdOffUploadsRawOnly(t *testing.T) {
	u, c := emulatorUploader(t, GCSUploadConfig{Bucket: "zst-test-off", ObjectPrefix: "raw-root"})
	data := sampleLogFile(t, 50, 4096)
	require.NoError(t, u.uploadFile(context.Background(), writeLocal(t, data)))
	raw, _ := readObject(t, c, "zst-test-off", "raw-root/model-a/2026-11-29/01/model-a--pod-1_2026-11-29_01-37-39.log")
	assert.True(t, bytes.Equal(data, raw))
	it := c.Bucket("zst-test-off").Objects(context.Background(), &storage.Query{Prefix: "zst-root/"})
	_, err := it.Next()
	assert.Error(t, err, "no zst objects when ZstdEnabled is false")
}
