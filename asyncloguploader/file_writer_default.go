//go:build !linux

package asyncloguploader

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Meesho/go-core/metric"
	logger "github.com/rs/zerolog/log"
)

// SizeFileWriter manages file handles, offset tracking, and size-based rotation for non-Linux systems
type SizeFileWriter struct {
	// Current file
	file        *os.File
	fd          int
	filePath    string
	fileOffset  atomic.Int64
	maxFileSize int64
	maxFileAge  time.Duration // Close a file this long after it was opened (0 = disabled)

	// Next file (for rotation)
	nextFile     *os.File
	nextFd       int
	nextFilePath string

	// When each file was opened (its name carries this timestamp); used for age rotation
	openedAt     time.Time
	nextOpenedAt time.Time

	// Configuration
	baseDir             string
	baseFileName        string
	podName             string
	preallocateFileSize int64

	// Mutex for rotation operations
	rotationMu sync.Mutex

	// Last write duration (for metrics tracking)
	lastPwritevDuration atomic.Int64 // Nanoseconds

	// Metric tags for emissions
	metricTags []string
}

// NewSizeFileWriter creates a new SizeFileWriter (non-Linux fallback).
// Files are written with .log.tmp suffix during active write; renamed to .log on rotation/close.
func NewSizeFileWriter(config Config, metricTags []string) (*SizeFileWriter, error) {
	// Extract base directory and filename
	baseDir, baseFileName, err := extractBasePathSize(config.LogFilePath)
	if err != nil {
		return nil, fmt.Errorf("failed to extract base path: %w", err)
	}

	// Resolve pod/host identity at runtime (in Kubernetes, hostname == pod name)
	podName := getHostname()

	// Generate timestamped filename for initial file
	// Use .log.tmp during active write; rename to .log on rotation/close
	openedAt := time.Now()
	timestamp := openedAt.Format("2006-01-02_15-04-05")
	initialPath := filepath.Join(baseDir, generateFileName(baseFileName, podName, timestamp))

	// Open initial file (always starts at offset 0 for new files)
	file, err := openDirectIOSize(initialPath, config.PreallocateFileSize)
	if err != nil {
		return nil, fmt.Errorf("failed to open initial file: %w", err)
	}

	fw := &SizeFileWriter{
		file:                file,
		fd:                  0, // Not used on non-Linux
		filePath:            initialPath,
		openedAt:            openedAt,
		maxFileSize:         config.MaxFileSize,
		maxFileAge:          config.RotateInterval,
		baseDir:             baseDir,
		baseFileName:        baseFileName,
		podName:             podName,
		preallocateFileSize: config.PreallocateFileSize,
		metricTags:          getBaseTags(metricTags),
	}

	// New files always start at offset 0
	fw.fileOffset.Store(0)

	return fw, nil
}

// WriteVectored writes multiple buffers to the file (non-Linux fallback)
func (fw *SizeFileWriter) WriteVectored(buffers [][]byte) (int, error) {
	if len(buffers) == 0 {
		return 0, nil
	}

	// Check and perform rotation if needed
	if err := fw.rotateIfNeeded(); err != nil {
		logger.Error().Err(err).Msgf("rotation failed before write (file=%s)", fw.filePath)
		return 0, fmt.Errorf("rotation failed: %w", err)
	}

	// Get current offset
	offset := fw.fileOffset.Load()

	writeStart := time.Now()
	totalWritten := 0
	for _, buf := range buffers {
		if len(buf) == 0 {
			continue
		}
		n, err := fw.file.WriteAt(buf, offset+int64(totalWritten))
		if err != nil {
			logger.Error().Err(err).Msgf("write failed (file=%s offset=%d)", fw.filePath, offset+int64(totalWritten))
			writeDuration := time.Since(writeStart)
			fw.lastPwritevDuration.Store(writeDuration.Nanoseconds())
			metric.Timing(MetricFileWriterWriteDuration, writeDuration, fw.metricTags)
			return totalWritten, err
		}
		totalWritten += n
	}
	writeDuration := time.Since(writeStart)

	fw.lastPwritevDuration.Store(writeDuration.Nanoseconds())
	metric.Timing(MetricFileWriterWriteDuration, writeDuration, fw.metricTags)
	fw.fileOffset.Add(int64(totalWritten))

	return totalWritten, nil
}

// GetLastPwritevDuration returns the duration of the last write
func (fw *SizeFileWriter) GetLastPwritevDuration() time.Duration {
	return time.Duration(fw.lastPwritevDuration.Load())
}

// Close syncs and closes the current file
func (fw *SizeFileWriter) Close() error {
	var firstErr error

	// If nextFile exists, it means rotation was in progress
	// We need to complete the rotation: swap files, then close both
	if fw.nextFile != nil && fw.file != nil {
		// Complete the rotation by swapping files
		if err := fw.swapFiles(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("failed to complete rotation during close: %w", err)
		}
		// After swap, nextFile becomes current file, and old current file is uploaded
	}

	// Now close the current file (which might be the swapped file or original current file)
	if fw.file != nil {
		// Check if file has data (offset > 0 means data was written)
		hasData := fw.fileOffset.Load() > 0

		// Store file path before closing (for upload)
		completedFilePath := fw.filePath

		// Get actual written size
		actualSize := fw.fileOffset.Load()

		// Sync file to ensure all data is written before closing
		if hasData {
			if err := fw.file.Sync(); err != nil && firstErr == nil {
				firstErr = fmt.Errorf("failed to sync file: %w", err)
			}
		}

		// Truncate file to actual written size (removes preallocated space)
		// This is fast for sparse files (metadata-only operation)
		if hasData && actualSize > 0 {
			if err := fw.file.Truncate(actualSize); err != nil && firstErr == nil {
				firstErr = fmt.Errorf("failed to truncate file to actual size: %w", err)
			}
		}

		// Close current file
		if err := fw.file.Close(); err != nil && firstErr == nil {
			firstErr = err
		}

		// Rename .tmp to .log (retry 3x, emit metric on failure)
		if hasData {
			renameTmpToLog(completedFilePath, fw.metricTags)
		}

		fw.file = nil
	}

	// Clean up nextFile if it still exists (shouldn't happen after swap, but be safe)
	if fw.nextFile != nil {
		if err := fw.nextFile.Close(); err != nil {
			if firstErr == nil {
				firstErr = err
			}
		}
		fw.nextFile = nil
		fw.nextFilePath = ""
	}

	return firstErr
}

// rotateIfNeeded checks if rotation is needed
func (fw *SizeFileWriter) rotateIfNeeded() error {
	// Rotation is off only when both the size and the age limit are off
	if fw.maxFileSize <= 0 && fw.maxFileAge <= 0 {
		return nil
	}

	// Acquire rotation mutex once (prevents concurrent rotations and ensures atomic checks)
	fw.rotationMu.Lock()
	defer fw.rotationMu.Unlock()

	// Age limit: close the file once it is maxFileAge old (and pre-create the next one shortly before).
	// A failed age rotation must not fail the write: keep writing to this file and retry on the next check.
	if rotated, err := fw.rotateAgedLocked(time.Now(), fw.maxFileAge); err != nil {
		metric.Incr(MetricFileWriterTimeRotationFailed, fw.metricTags)
		logger.Error().Err(err).Msgf("age rotation failed, still writing to %s", fw.filePath)
	} else if rotated {
		return nil
	}
	if fw.maxFileSize <= 0 {
		return nil
	}

	// Get current offset (after acquiring lock to ensure consistency)
	currentOffset := fw.fileOffset.Load()

	if currentOffset >= fw.maxFileSize {
		if fw.nextFile == nil {
			if err := fw.createNextFile(); err != nil {
				return fmt.Errorf("failed to create next file: %w", err)
			}
		}

		if err := fw.swapFiles(); err != nil {
			return fmt.Errorf("failed to swap files: %w", err)
		}
		return nil
	}

	if currentOffset >= int64(float64(fw.maxFileSize)*0.9) {
		if fw.nextFile == nil {
			if err := fw.createNextFile(); err != nil {
				return nil // Non-blocking
			}
		}
	}

	return nil
}

// createNextFile creates a new file for rotation
func (fw *SizeFileWriter) createNextFile() error {
	nextOpenedAt := time.Now()
	timestamp := nextOpenedAt.Format("2006-01-02_15-04-05")
	nextPath := filepath.Join(fw.baseDir, generateFileName(fw.baseFileName, fw.podName, timestamp))

	file, err := openDirectIOSize(nextPath, fw.preallocateFileSize)
	if err != nil {
		return fmt.Errorf("failed to open next file: %w", err)
	}

	fw.nextFile = file
	fw.nextFd = 0
	fw.nextFilePath = nextPath
	fw.nextOpenedAt = nextOpenedAt

	return nil
}

// swapFiles atomically swaps from current file to next file
func (fw *SizeFileWriter) swapFiles() error {
	if fw.nextFile == nil || fw.nextFilePath == "" {
		return fmt.Errorf("next file is not set")
	}

	if fw.file == nil {
		return fmt.Errorf("current file is nil")
	}

	// Sync current file
	if err := fw.file.Sync(); err != nil {
		return fmt.Errorf("failed to sync current file: %w", err)
	}

	// Get actual written size
	actualSize := fw.fileOffset.Load()

	// Truncate file to actual written size (removes preallocated space)
	// This is fast for sparse files (metadata-only operation)
	if actualSize > 0 {
		if err := fw.file.Truncate(actualSize); err != nil {
			return fmt.Errorf("failed to truncate file to actual size: %w", err)
		}
	}

	completedFilePath := fw.filePath

	// Close current file
	if err := fw.file.Close(); err != nil {
		return fmt.Errorf("failed to close current file: %w", err)
	}

	// Rename .tmp to .log (retry 3x, emit metric on failure)
	renameTmpToLog(completedFilePath, fw.metricTags)

	// Swap next file to current
	fw.file = fw.nextFile
	fw.fd = fw.nextFd
	fw.filePath = fw.nextFilePath
	fw.openedAt = fw.nextOpenedAt
	fw.fileOffset.Store(0)

	fw.nextFile = nil
	fw.nextFd = 0
	fw.nextFilePath = ""

	metric.Incr(MetricFileWriterRotationCount, fw.metricTags)

	return nil
}

// openDirectIOSize opens a file (non-Linux fallback)
// Returns the file and error. New files always start at offset 0.
func openDirectIOSize(path string, preallocateSize int64) (*os.File, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create directory: %w", err)
	}

	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return nil, fmt.Errorf("failed to open file: %w", err)
	}

	// New files with O_TRUNC always start at offset 0
	return file, nil
}

// extractBasePathSize extracts directory and base filename
func extractBasePathSize(fullPath string) (dir, baseName string, err error) {
	dir = filepath.Dir(fullPath)
	if dir == "." || dir == "" {
		dir = "."
	}

	baseName = filepath.Base(fullPath)
	baseName = strings.TrimSuffix(baseName, ".log")

	if baseName == "" {
		return "", "", fmt.Errorf("invalid file path: base name is empty after extraction")
	}

	return dir, baseName, nil
}
