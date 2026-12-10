package asyncloguploader

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/Meesho/go-core/metric"
)

// MetaSrcGeneration is the custom-metadata key on a .log.zst object holding the generation of the raw
// .log it was made from. Readers can compare it with the live .log generation and skip a stale copy.
// It is set only when the raw .log is uploaded too (not in ZstdOnly mode).
const MetaSrcGeneration = "ilc-src-generation"

// newZstdEncoder builds the encoder for whole-file copies. Single-threaded: it runs on the upload
// worker, off the logging hot path, and must not compete with request goroutines for cores.
func newZstdEncoder(level int) (*zstd.Encoder, error) {
	return zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(level)),
		zstd.WithEncoderConcurrency(1),
		zstd.WithZeroFrames(true), // an empty file still gives a valid frame
	)
}

// compressWhole encodes buf as exactly one zstd frame that declares its decompressed size and carries a
// checksum, so a reader can check the size before allocating and detect a corrupt copy.
func compressWhole(enc *zstd.Encoder, buf []byte) []byte {
	return enc.EncodeAll(buf, make([]byte, 0, len(buf)/4+64))
}

// zstdObjectName is the raw object name under ZstdObjectPrefix with ".zst" appended.
func zstdObjectName(zstdObjectPrefix, filePath string) string {
	return objectNameFor(zstdObjectPrefix, filePath) + ".zst"
}

// uploadZstdCopy compresses buf and uploads it as one object. srcGeneration > 0 is recorded under
// MetaSrcGeneration. The copy is small (whole-file zstd), so a single resumable write is used instead of
// the chunked compose path.
func (u *Uploader) uploadZstdCopy(ctx context.Context, filePath string, buf []byte, srcGeneration int64) error {
	start := time.Now()
	out := compressWhole(u.zstd, buf)
	metric.TimingWithStart(MetricZstdCompressDuration, start, u.metricTags)

	object := zstdObjectName(u.config.ZstdObjectPrefix, filePath)
	w := u.client.Bucket(u.config.Bucket).Object(object).NewWriter(ctx)
	w.ChunkSize = u.config.ChunkSize
	w.ContentType = "application/zstd" // no Content-Encoding: GCS transcodes gzip only; readers decompress
	// CustomTime is set so bucket lifecycle rules keyed on daysSinceCustomTime (e.g. a retention TTL on
	// the zstd prefix) apply to these copies; an object without it never matches such a rule.
	w.CustomTime = start.UTC()
	if srcGeneration > 0 {
		w.Metadata = map[string]string{MetaSrcGeneration: strconv.FormatInt(srcGeneration, 10)}
	}
	if _, err := w.Write(out); err != nil {
		_ = w.Close()
		return fmt.Errorf("write %s: %w", object, err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("close %s: %w", object, err)
	}
	if a := w.Attrs(); a != nil && a.Size != int64(len(out)) {
		return fmt.Errorf("size mismatch for %s: expected %d bytes, got %d", object, len(out), a.Size)
	}
	metric.Count(MetricUploadZstdBytes, int64(len(out)), u.metricTags)
	return nil
}
