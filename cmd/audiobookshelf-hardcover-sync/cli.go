package main

import (
	"flag"
	"os"
	"strconv"
	"time"

	"github.com/drallgood/audiobookshelf-hardcover-sync/internal/logger"
)

// boolFlag is a custom flag type that tracks if a boolean flag was explicitly set
type boolFlag struct {
	value bool
	set   bool
}

// String implements the flag.Value interface
func (b *boolFlag) String() string {
	return strconv.FormatBool(b.value)
}

// Set implements the flag.Value interface
func (b *boolFlag) Set(s string) error {
	v, err := strconv.ParseBool(s)
	if err != nil {
		return err
	}
	b.value = v
	b.set = true
	return nil
}

// IsBoolFlag makes the flag a boolean flag
func (b *boolFlag) IsBoolFlag() bool {
	return true
}

// configFlags holds the application configuration from command-line flags
type configFlags struct {
	configFile          string        // Path to config file
	audiobookshelfURL   string        // Audiobookshelf server URL
	audiobookshelfToken string        // Audiobookshelf API token
	hardcoverToken      string        // Hardcover API token
	syncInterval        time.Duration // Sync interval duration
	dryRun              *boolFlag     // Enable dry-run mode
	testBookFilter      string        // Filter books by title/author (case-insensitive)
	testBookLimit       int           // Limit number of books to process
	help                *boolFlag     // Show help
	version             *boolFlag     // Show version
	serverOnly          *boolFlag     // Only run the HTTP server, don't start sync service
}

// parseFlags parses command-line flags and returns the configuration
func parseFlags() *configFlags {
	cfg := configFlags{
		dryRun:     &boolFlag{value: false, set: false},
		help:       &boolFlag{value: false, set: false},
		version:    &boolFlag{value: false, set: false},
		serverOnly: &boolFlag{value: false, set: false},
	}

	// Define flags with our custom boolFlag type
	flag.Var(cfg.dryRun, "dry-run", "Run in dry-run mode (no changes will be made)")
	flag.Var(cfg.help, "help", "Show help")
	flag.Var(cfg.version, "version", "Show version")
	flag.Var(cfg.serverOnly, "server-only", "Only run the HTTP server, don't start sync service")

	// String flags need to be pointers to detect if they were set
	configFile := flag.String("config", "", "Path to config file (YAML/JSON)")
	audiobookshelfURL := flag.String("audiobookshelf-url", "", "Audiobookshelf server URL")
	audiobookshelfToken := flag.String("audiobookshelf-token", "", "Audiobookshelf API token")
	hardcoverToken := flag.String("hardcover-token", "", "Hardcover API token")
	syncInterval := flag.Duration("sync-interval", -1, "Sync interval (e.g., 10m, 1h). Defaults to config value if not set")
	testBookFilter := flag.String("test-book-filter", "", "Filter books by title/author (case-insensitive)")
	testBookLimit := flag.Int("test-book-limit", -1, "Limit number of books to process (-1 for no limit)")

	// Parse flags
	flag.Parse()

	// Set environment variables from boolean flags if they were explicitly set
	if cfg.dryRun.set {
		// Use the environment variable name that matches the config struct tag (DRY_RUN)
		os.Setenv("DRY_RUN", strconv.FormatBool(cfg.dryRun.value))
	}
	if cfg.help.set {
		os.Setenv("HELP", strconv.FormatBool(cfg.help.value))
	}
	if cfg.version.set {
		os.Setenv("VERSION", strconv.FormatBool(cfg.version.value))
	}
	if cfg.serverOnly.set {
		os.Setenv("SERVER_ONLY", strconv.FormatBool(cfg.serverOnly.value))
	}

	// Environment variables for non-boolean flags

	// Only set string values if they were explicitly provided
	if *configFile != "" {
		cfg.configFile = *configFile
	} else {
		// Check for CONFIG_PATH environment variable if no config file was specified via flags
		cfg.configFile = os.Getenv("CONFIG_PATH")
	}

	// Only set environment variables from flags if provided
	setEnvFromFlag(*audiobookshelfURL, "AUDIOBOOKSHELF_URL")
	setEnvFromFlag(*audiobookshelfToken, "AUDIOBOOKSHELF_TOKEN")
	setEnvFromFlag(*hardcoverToken, "HARDCOVER_TOKEN")

	// Explicitly set DRY_RUN environment variable if the flag was set
	if cfg.dryRun.set {
		os.Setenv("DRY_RUN", strconv.FormatBool(cfg.dryRun.value))
		logger.Get().Debug("Set DRY_RUN from CLI flag", map[string]interface{}{
			"dry_run": cfg.dryRun.value,
		})
	}

	if *hardcoverToken != "" {
		cfg.hardcoverToken = *hardcoverToken
		os.Setenv("HARDCOVER_TOKEN", *hardcoverToken)
	}

	// Only set sync interval if it was explicitly provided
	if *syncInterval >= 0 {
		cfg.syncInterval = *syncInterval
		os.Setenv("SYNC_INTERVAL", syncInterval.String())
	}

	// Only set test book filter if it was explicitly provided
	if *testBookFilter != "" {
		cfg.testBookFilter = *testBookFilter
		os.Setenv("TEST_BOOK_FILTER", *testBookFilter)
	}

	// Only set test book limit if it was explicitly provided
	if *testBookLimit >= 0 {
		cfg.testBookLimit = *testBookLimit
		os.Setenv("TEST_BOOK_LIMIT", strconv.Itoa(*testBookLimit))
	}

	return &cfg
}

// setEnvFromFlag sets an environment variable if the flag value is not empty
func setEnvFromFlag(value, envVar string) {
	if value != "" {
		if err := os.Setenv(envVar, value); err != nil {
			logger.Get().Warn("Failed to set environment variable", map[string]interface{}{
				"error": err.Error(),
				"var":   envVar,
			})
		}
	}
}
