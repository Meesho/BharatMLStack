package asyncloguploader

import (
	"fmt"
	"os"
	"time"

	"github.com/Meesho/go-core/metric"
)

// FileWriter defines the interface for file writing operations
type FileWriter interface {
	// WriteVectored writes multiple buffers to the file using vectored I/O
	// Returns the number of bytes written and any error
	WriteVectored(buffers [][]byte) (int, error)

	// GetLastPwritevDuration returns the duration of the last Pwritev syscall in nanoseconds
	GetLastPwritevDuration() time.Duration

	// RotateBefore closes the current file if it was opened before boundary, so it is renamed to .log
	// and uploaded; an empty one is deleted instead. Callers must not write concurrently.
	RotateBefore(boundary time.Time) error

	// Close closes the file writer and releases resources
	Close() error
}

// getHostname returns the system hostname, or empty string on error.
// In Kubernetes, the hostname equals the pod name.
func getHostname() string {
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	return h
}

// generateFileName builds the log filename from base name, optional pod name, and timestamp.
// With podName:    {baseName}--{podName}_{timestamp}.log.tmp
// Without podName: {baseName}_{timestamp}.log.tmp
func generateFileName(baseName, podName, timestamp string) string {
	if podName != "" {
		return fmt.Sprintf("%s--%s_%s.log.tmp", baseName, podName, timestamp)
	}
	return fmt.Sprintf("%s_%s.log.tmp", baseName, timestamp)
}

// windowStart is the start of the wall-clock window of length d containing t, counted from local
// midnight in t's location (so time.Hour windows start on the hour in that zone, e.g. IST).
func windowStart(t time.Time, d time.Duration) time.Time {
	midnight := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
	return midnight.Add(t.Sub(midnight) / d * d)
}

// nextBoundary is the end of the window containing t.
func nextBoundary(t time.Time, d time.Duration) time.Time {
	return windowStart(t, d).Add(d)
}

// RotateBefore implements FileWriter for both the Linux (Direct I/O) and the fallback writer.
func (fw *SizeFileWriter) RotateBefore(boundary time.Time) error {
	fw.rotationMu.Lock()
	defer fw.rotationMu.Unlock()

	if fw.file == nil {
		return nil
	}

	// A next file pre-created before the boundary carries the old window's timestamp: drop it.
	if fw.nextFile != nil && fw.nextOpenedAt.Before(boundary) {
		_ = fw.nextFile.Close()
		if fw.nextFilePath != fw.filePath { // same-second names collide; never delete the live file
			_ = os.Remove(fw.nextFilePath)
		}
		fw.nextFile, fw.nextFd, fw.nextFilePath = nil, 0, ""
	}

	if !fw.openedAt.Before(boundary) {
		return nil
	}

	if fw.nextFile == nil {
		if err := fw.createNextFile(); err != nil {
			return fmt.Errorf("failed to create next file: %w", err)
		}
	}

	if fw.fileOffset.Load() > 0 {
		if err := fw.swapFiles(); err != nil {
			return fmt.Errorf("failed to swap files: %w", err)
		}
		metric.Incr(MetricFileWriterTimeRotation, fw.metricTags)
		return nil
	}

	// Nothing was written in the window: delete the empty file rather than upload it.
	emptyPath := fw.filePath
	_ = fw.file.Close()
	_ = os.Remove(emptyPath)
	fw.file, fw.fd, fw.filePath, fw.openedAt = fw.nextFile, fw.nextFd, fw.nextFilePath, fw.nextOpenedAt
	fw.fileOffset.Store(0)
	fw.nextFile, fw.nextFd, fw.nextFilePath = nil, 0, ""
	return nil
}
