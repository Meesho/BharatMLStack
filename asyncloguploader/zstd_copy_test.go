package asyncloguploader

import (
	"bytes"
	"encoding/binary"
	"math/rand"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sampleLogFile mimics an uploaded .log: an 8-byte shard header, length-prefixed timestamped records,
// then zero padding (unused buffer space and preallocation).
func sampleLogFile(t *testing.T, records, padding int) []byte {
	t.Helper()
	r := rand.New(rand.NewSource(7))
	var b bytes.Buffer
	b.Write(make([]byte, 8))
	for i := 0; i < records; i++ {
		payload := make([]byte, 200+r.Intn(800))
		for j := range payload {
			payload[j] = byte('a' + r.Intn(16)) // compressible but not trivial
		}
		var hdr [12]byte
		binary.LittleEndian.PutUint32(hdr[:4], uint32(8+len(payload)))
		binary.LittleEndian.PutUint64(hdr[4:], uint64(1_700_000_000_000_000_000+i))
		b.Write(hdr[:])
		b.Write(payload)
	}
	b.Write(make([]byte, padding))
	return b.Bytes()
}

func TestCompressWhole_OneFrameWithSizeAndChecksum(t *testing.T) {
	for _, level := range []int{1, 3, 7, 19} {
		enc, err := newZstdEncoder(level)
		require.NoError(t, err)
		in := sampleLogFile(t, 2000, 1<<20)
		out := compressWhole(enc, in)
		require.NoError(t, enc.Close())

		var h zstd.Header
		require.NoError(t, h.Decode(out))
		assert.True(t, h.HasFCS, "level %d: frame must declare its content size", level)
		assert.Equal(t, uint64(len(in)), h.FrameContentSize, "level %d", level)
		assert.True(t, h.HasCheckSum, "level %d: frame must carry a checksum", level)

		dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
		require.NoError(t, err)
		back, err := dec.DecodeAll(out, nil)
		dec.Close()
		require.NoError(t, err)
		assert.True(t, bytes.Equal(in, back), "level %d: round trip must give the .log bytes unchanged", level)
		assert.Less(t, len(out), len(in), "level %d: the copy must be smaller than the file", level)
	}
}

func TestCompressWhole_EmptyFileIsAValidFrame(t *testing.T) {
	enc, err := newZstdEncoder(3)
	require.NoError(t, err)
	defer enc.Close()
	out := compressWhole(enc, nil)
	require.NotEmpty(t, out)
	dec, _ := zstd.NewReader(nil)
	defer dec.Close()
	back, err := dec.DecodeAll(out, nil)
	require.NoError(t, err)
	assert.Empty(t, back)
}

func TestZstdObjectName_MirrorsRawLayout(t *testing.T) {
	cases := []struct{ file, raw, zst string }{
		{
			"/logs/model-a--pod-1_2026-11-29_01-37-39.log",
			"raw-root/model-a/2026-11-29/01/model-a--pod-1_2026-11-29_01-37-39.log",
			"zst-root/model-a/2026-11-29/01/model-a--pod-1_2026-11-29_01-37-39.log.zst",
		},
		{
			"/logs/model-a_2026-11-29_23-00-00.log",
			"raw-root/model-a/2026-11-29/23/model-a_2026-11-29_23-00-00.log",
			"zst-root/model-a/2026-11-29/23/model-a_2026-11-29_23-00-00.log.zst",
		},
	}
	u := &Uploader{config: GCSUploadConfig{ObjectPrefix: "raw-root"}}
	for _, c := range cases {
		assert.Equal(t, c.raw, u.generateObjectName(c.file), "raw name must not change")
		assert.Equal(t, c.zst, zstdObjectName("zst-root", c.file))
		assert.Equal(t, c.zst, zstdObjectName("zst-root/", c.file), "a trailing slash on the prefix is optional")
	}

	// Names outside the partition formats keep today's flat fallback (prefix used as given).
	assert.Equal(t, "raw-rootother.log", u.generateObjectName("/logs/other.log"))
	assert.Equal(t, "zst-root/other.log.zst", zstdObjectName("zst-root/", "/logs/other.log"))
}

func TestGCSUploadConfig_ZstdValidation(t *testing.T) {
	base := func() GCSUploadConfig {
		return GCSUploadConfig{Bucket: "b", ObjectPrefix: "raw", ZstdEnabled: true, ZstdObjectPrefix: "raw-zst"}
	}

	c := base()
	require.NoError(t, c.Validate())
	assert.Equal(t, 3, c.ZstdLevel, "level defaults to 3")

	off := GCSUploadConfig{Bucket: "b"}
	require.NoError(t, off.Validate(), "zstd is off by default")
	assert.Equal(t, 0, off.ZstdLevel)

	bad := []struct {
		name   string
		mutate func(*GCSUploadConfig)
		want   string
	}{
		{"no prefix", func(c *GCSUploadConfig) { c.ZstdObjectPrefix = "" }, "ZstdObjectPrefix is required"},
		{"same prefix", func(c *GCSUploadConfig) { c.ZstdObjectPrefix = "/raw/" }, "must differ from ObjectPrefix"},
		{"level too high", func(c *GCSUploadConfig) { c.ZstdLevel = 23 }, "between 1 and 22"},
		{"negative level", func(c *GCSUploadConfig) { c.ZstdLevel = -1 }, "between 1 and 22"},
		{"only without enabled", func(c *GCSUploadConfig) { c.ZstdEnabled = false; c.ZstdOnly = true }, "ZstdOnly requires ZstdEnabled"},
	}
	for _, b := range bad {
		c := base()
		b.mutate(&c)
		err := c.Validate()
		require.Error(t, err, b.name)
		assert.Contains(t, err.Error(), b.want, b.name)
	}
}
