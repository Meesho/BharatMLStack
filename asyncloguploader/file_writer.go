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

	// RotateIfOlderThan closes the current file if it was opened at least age ago, so it is renamed to
	// .log and uploaded; an empty one is deleted instead. Callers must not write concurrently.
	RotateIfOlderThan(age time.Duration) error

	// OpenedAt returns when the current file was opened (its name carries this time).
	OpenedAt() time.Time

	// PrepareNext makes sure the next file exists, creating it if needed, so a rotation can complete.
	PrepareNext() error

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

// nextFileLead is how long before a file is due for age rotation the next file is pre-created, so the
// swap does not wait on file creation and fallocate (the time counterpart of the 90% size rule).
const nextFileLead = 10 * time.Second

// OpenedAt implements FileWriter.
func (fw *SizeFileWriter) OpenedAt() time.Time {
	fw.rotationMu.Lock()
	defer fw.rotationMu.Unlock()
	return fw.openedAt
}

// PrepareNext implements FileWriter.
func (fw *SizeFileWriter) PrepareNext() error {
	fw.rotationMu.Lock()
	defer fw.rotationMu.Unlock()
	if fw.file == nil || fw.nextFile != nil {
		return nil
	}
	return fw.createNextFile()
}

// RotateIfOlderThan implements FileWriter for both the Linux (Direct I/O) and the fallback writer.
func (fw *SizeFileWriter) RotateIfOlderThan(age time.Duration) error {
	fw.rotationMu.Lock()
	defer fw.rotationMu.Unlock()
	_, err := fw.rotateAgedLocked(time.Now(), age)
	return err
}

// rotateAgedLocked closes the current file if it was opened at least age before now, and in the last
// nextFileLead before that pre-creates the next file. It reports whether it rotated. The caller holds
// rotationMu.
func (fw *SizeFileWriter) rotateAgedLocked(now time.Time, age time.Duration) (bool, error) {
	if fw.file == nil || age <= 0 {
		return false, nil
	}
	due := fw.openedAt.Add(age)
	if now.Before(due) {
		if fw.nextFile == nil && !now.Before(due.Add(-nextFileLead)) {
			_ = fw.createNextFile() // best effort, like the 90% size path: retried on the next check
		}
		return false, nil
	}

	// A next file pre-created long before (by the 90% size path) carries an old time in its name: drop it.
	if fw.nextFile != nil && fw.nextOpenedAt.Before(due.Add(-nextFileLead)) {
		_ = fw.nextFile.Close()
		if fw.nextFilePath != fw.filePath { // same-second names collide; never delete the live file
			_ = os.Remove(fw.nextFilePath)
		}
		fw.nextFile, fw.nextFd, fw.nextFilePath = nil, 0, ""
	}

	if fw.nextFile == nil {
		if err := fw.createNextFile(); err != nil {
			return false, fmt.Errorf("failed to create next file: %w", err)
		}
	}

	if fw.fileOffset.Load() > 0 {
		if err := fw.swapFiles(); err != nil {
			return false, fmt.Errorf("failed to swap files: %w", err)
		}
		metric.Incr(MetricFileWriterTimeRotation, fw.metricTags)
		return true, nil
	}

	// Nothing was written to the file: delete it rather than upload it.
	emptyPath := fw.filePath
	_ = fw.file.Close()
	_ = os.Remove(emptyPath)
	fw.file, fw.fd, fw.filePath, fw.openedAt = fw.nextFile, fw.nextFd, fw.nextFilePath, fw.nextOpenedAt
	fw.fileOffset.Store(0)
	fw.nextFile, fw.nextFd, fw.nextFilePath = nil, 0, ""
	return true, nil
}
