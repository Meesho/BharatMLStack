package asyncloguploader

import (
	"fmt"
	"strings"
	"time"
)

// Config holds the configuration for the async logger
type Config struct {
	// Buffer configuration
	BufferSize int // Total buffer size in bytes (default: 64MB)
	NumShards  int // Number of shards (default: 8)

	// File configuration
	LogFilePath         string // Path to log file (required)
	MaxFileSize         int64  // Maximum file size before rotation (0 = disabled)
	PreallocateFileSize int64  // Size to preallocate using fallocate (0 = disabled)

	// RotateInterval is the maximum age of a log file: a file is closed and uploaded once it is this old
	// (time.Hour = one hour after it was opened), even if it has not reached MaxFileSize, whichever comes
	// first. Partly filled buffers are written out first. 0 = disabled (size-based rotation only). Must be
	// at least a minute. The age is checked every RotateCheckInterval, so a file closes up to
	// RotateCheckInterval+2s before this age.
	RotateInterval time.Duration

	// RotateCheckInterval is how often the file's age is checked when RotateInterval is set, so the file
	// of a logger that is not writing is still closed (default: 10s). Unused when RotateInterval is 0.
	RotateCheckInterval time.Duration

	// Flush timing
	FlushInterval time.Duration // Periodic flush trigger (default: 10s)
	FlushTimeout  time.Duration // Wait for write completion before flush (default: 10ms)

	// Upload configuration
	GCSUploadConfig *GCSUploadConfig // Optional: GCS upload configuration (uploader scans log dir)

	// SSD lifecycle management (optional — nil means use LogFilePath directly)
	SSDConfig *SSDConfig

	// MetricTags are application-provided tags propagated to all metric emissions
	// (e.g., from metric.BuildTag(metric.NewTag("service", "x"), ...))
	MetricTags []string
}

// GCSUploadConfig holds configuration for GCS uploader
type GCSUploadConfig struct {
	Bucket              string        // GCS bucket name (required)
	ObjectPrefix        string        // Object prefix (e.g., "logs/event1/")
	ChunkSize           int           // Chunk size for parallel upload (default: 32MB)
	MaxChunksPerCompose int           // Maximum chunks per compose (default: 32)
	MaxRetries          int           // Max retry attempts (default: 3)
	RetryDelay          time.Duration // Delay between retries (default: 5s)
	GRPCPoolSize        int           // gRPC connection pool size (default: 64)
	ScanInterval        time.Duration // How often to scan log dir for .log files (default: 10s)

	// Zstd copy (optional, default off). When ZstdEnabled, each file is also compressed whole into
	// one zstd frame and uploaded as {ZstdObjectPrefix}/{event}/{date}/{hour}/{file}.log.zst: the same
	// path as the raw object with the prefix swapped and ".zst" appended. Decompressing it gives back
	// the .log bytes unchanged, so readers need no format change.
	ZstdEnabled      bool   // Upload a zstd copy of every file
	ZstdLevel        int    // zstd level 1-22 (default: 3); mapped to the nearest klauspost/compress level
	ZstdObjectPrefix string // Object prefix for the .log.zst copies (required when ZstdEnabled; must differ from ObjectPrefix)
	ZstdOnly         bool   // Upload only the .log.zst, not the raw .log (requires ZstdEnabled; default false = upload both)
}

// SSDConfig holds configuration for SSD lifecycle management
type SSDConfig struct {
	// Root directory where SSDs are mounted (default: "/mnt/disks")
	MountRoot string

	// TTL before a claim is considered stale (default: 60s)
	ClaimTTL time.Duration

	// How often to renew the claim by touching mtime (default: 10s)
	RenewalInterval time.Duration

	// How long to wait between retry scans when no SSD is available (default: 30s)
	RetryInterval time.Duration

	// Maximum total wait before failing with ErrNoSSDAvailable (default: 120s)
	MaxWait time.Duration
}

// DefaultSSDConfig returns an SSD configuration with baseline defaults
func DefaultSSDConfig() SSDConfig {
	return SSDConfig{
		MountRoot:       "/mnt/disks",
		ClaimTTL:        60 * time.Second,
		RenewalInterval: 10 * time.Second,
		RetryInterval:   30 * time.Second,
		MaxWait:         120 * time.Second,
	}
}

// DefaultConfig returns a configuration with baseline defaults
func DefaultConfig(logPath string) Config {
	return Config{
		BufferSize:          64 * 1024 * 1024, // 64MB
		NumShards:           8,                // 8 shards
		LogFilePath:         logPath,
		MaxFileSize:         0, // Disabled by default
		PreallocateFileSize: 0, // Disabled by default
		FlushInterval:       10 * time.Second,
		FlushTimeout:        10 * time.Millisecond,
		RotateCheckInterval: 10 * time.Second,
		GCSUploadConfig:     nil, // Optional
	}
}

// DefaultGCSUploadConfig returns a GCS upload configuration with defaults
func DefaultGCSUploadConfig(bucket string) GCSUploadConfig {
	return GCSUploadConfig{
		Bucket:              bucket,
		ObjectPrefix:        "",
		ChunkSize:           32 * 1024 * 1024, // 32MB
		MaxChunksPerCompose: 32,               // GCS limit
		MaxRetries:          3,
		RetryDelay:          5 * time.Second,
		GRPCPoolSize:        64,
		ScanInterval:        10 * time.Second,
	}
}

// Validate checks if the configuration is valid and applies defaults where needed
func (c *Config) Validate() error {
	if c.LogFilePath == "" {
		return fmt.Errorf("LogFilePath is required")
	}

	if c.BufferSize <= 0 {
		c.BufferSize = 64 * 1024 * 1024 // 64MB default
	}

	if c.NumShards <= 0 {
		c.NumShards = 8 // 8 shards default
	}

	// Ensure minimum shard size
	shardSize := c.BufferSize / c.NumShards
	if shardSize < 64*1024 {
		return fmt.Errorf("shard size too small (%d bytes), increase BufferSize or decrease NumShards", shardSize)
	}

	if c.FlushInterval <= 0 {
		c.FlushInterval = 10 * time.Second
	}

	if c.FlushTimeout <= 0 {
		c.FlushTimeout = 10 * time.Millisecond
	}

	if c.RotateInterval < 0 || (c.RotateInterval > 0 && c.RotateInterval < time.Minute) {
		return fmt.Errorf("RotateInterval must be 0 or at least 1m, got %s", c.RotateInterval)
	}
	if c.RotateCheckInterval <= 0 {
		c.RotateCheckInterval = 10 * time.Second
	}
	// The age is checked every RotateCheckInterval, and files close up to one RotateCheckInterval early.
	if c.RotateInterval > 0 && 2*rotateAgeLead(c.RotateCheckInterval) > c.RotateInterval {
		return fmt.Errorf("RotateCheckInterval (%s) must be well below RotateInterval (%s): at most %s",
			c.RotateCheckInterval, c.RotateInterval, c.RotateInterval/2-rotateAgeMargin)
	}

	// Validate GCS config if provided
	if c.GCSUploadConfig != nil {
		if err := c.GCSUploadConfig.Validate(); err != nil {
			return fmt.Errorf("GCSUploadConfig validation failed: %w", err)
		}
	}

	// Validate SSD config if provided
	if c.SSDConfig != nil {
		if err := c.SSDConfig.Validate(); err != nil {
			return fmt.Errorf("SSDConfig validation failed: %w", err)
		}
	}

	return nil
}

// Validate checks if the SSD configuration is valid and applies defaults where needed
func (s *SSDConfig) Validate() error {
	if s.MountRoot == "" {
		s.MountRoot = "/mnt/disks"
	}
	if s.ClaimTTL <= 0 {
		s.ClaimTTL = 60 * time.Second
	}
	if s.RenewalInterval <= 0 {
		s.RenewalInterval = 10 * time.Second
	}
	if s.RetryInterval <= 0 {
		s.RetryInterval = 30 * time.Second
	}
	if s.MaxWait <= 0 {
		s.MaxWait = 120 * time.Second
	}
	if s.RenewalInterval >= s.ClaimTTL {
		return fmt.Errorf("RenewalInterval (%s) must be less than ClaimTTL (%s)", s.RenewalInterval, s.ClaimTTL)
	}
	return nil
}

// Validate checks if the GCS upload configuration is valid
func (g *GCSUploadConfig) Validate() error {
	if g.Bucket == "" {
		return fmt.Errorf("bucket name is required")
	}

	if g.ChunkSize <= 0 {
		g.ChunkSize = 32 * 1024 * 1024 // 32MB default
	}

	if g.MaxChunksPerCompose <= 0 {
		g.MaxChunksPerCompose = 32 // GCS limit
	}

	if g.MaxRetries <= 0 {
		g.MaxRetries = 3
	}

	if g.RetryDelay <= 0 {
		g.RetryDelay = 5 * time.Second
	}

	if g.GRPCPoolSize <= 0 {
		g.GRPCPoolSize = 64
	}

	if g.ScanInterval <= 0 {
		g.ScanInterval = 10 * time.Second
	}

	if g.ZstdOnly && !g.ZstdEnabled {
		return fmt.Errorf("ZstdOnly requires ZstdEnabled")
	}
	if g.ZstdEnabled {
		if g.ZstdLevel == 0 {
			g.ZstdLevel = 3
		}
		if g.ZstdLevel < 1 || g.ZstdLevel > 22 {
			return fmt.Errorf("ZstdLevel must be between 1 and 22, got %d", g.ZstdLevel)
		}
		zp := strings.Trim(g.ZstdObjectPrefix, "/")
		if zp == "" {
			return fmt.Errorf("ZstdObjectPrefix is required when ZstdEnabled")
		}
		if zp == strings.Trim(g.ObjectPrefix, "/") {
			return fmt.Errorf("ZstdObjectPrefix must differ from ObjectPrefix")
		}
	}

	return nil
}
