package config

import (
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMergeValuesMapReplacement(t *testing.T) {
	type nested struct {
		Aliases map[string][]string
	}
	type sample struct {
		Aliases map[string][]string
		Nested  nested
	}
	dst := sample{
		Aliases: map[string][]string{"1": {"old"}},
		Nested:  nested{Aliases: map[string][]string{"1": {"old"}}},
	}
	mergeValues(reflect.ValueOf(&dst).Elem(), reflect.ValueOf(&sample{}).Elem())
	assert.Equal(t, map[string][]string{"1": {"old"}}, dst.Aliases)
	assert.Equal(t, map[string][]string{"1": {"old"}}, dst.Nested.Aliases)

	src := sample{Aliases: map[string][]string{"2": {"new"}}}
	mergeValues(reflect.ValueOf(&dst).Elem(), reflect.ValueOf(&src).Elem())
	assert.Equal(t, src.Aliases, dst.Aliases)
	assert.Equal(t, map[string][]string{"1": {"old"}}, dst.Nested.Aliases, "empty source keeps the nested map")
}

func TestLoadConfigFromFile(t *testing.T) {
	t.Setenv("AUDIOBOOKSHELF_URL", "")
	t.Setenv("AUDIOBOOKSHELF_TOKEN", "")
	t.Setenv("HARDCOVER_TOKEN", "")
	t.Setenv("PORT", "")
	t.Setenv("SYNC_INTERVAL", "")
	t.Setenv("CACHE_DIR", "")
	require.NoError(t, os.Unsetenv("CACHE_DIR"))

	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`server:
  port: "8081"
sync:
  sync_interval: "2h"
paths:
  cache_dir: "./test-cache"
audiobookshelf:
  url: https://example.com/audiobookshelf
  token: file-audiobookshelf-token
hardcover:
  token: file-hardcover-token
`), 0600))

	for _, tc := range []struct {
		name, intervalEnv string
		wantInterval      time.Duration
	}{
		{name: "YAML interval", wantInterval: 2 * time.Hour},
		{name: "canonical environment override", intervalEnv: "37m", wantInterval: 37 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SYNC_SYNC_INTERVAL", tc.intervalEnv)

			cfg, err := Load(path)
			require.NoError(t, err)
			assert.Equal(t, "8081", cfg.Server.Port)
			assert.Equal(t, tc.wantInterval, cfg.Sync.SyncInterval)
			assert.Equal(t, "./test-cache", cfg.Paths.CacheDir)
			assert.Equal(t, "https://example.com/audiobookshelf", cfg.Audiobookshelf.URL)
			assert.Equal(t, "file-audiobookshelf-token", cfg.Audiobookshelf.Token)
			assert.Equal(t, "file-hardcover-token", cfg.Hardcover.Token)
		})
	}
}

func TestValidateRequiresOnlyAudiobookshelfURL(t *testing.T) {
	for _, key := range []string{"AUDIOBOOKSHELF_URL", "AUDIOBOOKSHELF_TOKEN", "HARDCOVER_TOKEN"} {
		t.Setenv(key, "")
	}

	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(
		"audiobookshelf:\n  url: https://abs.example\n  network_trust: allow_private\n",
	), 0o600))

	cfg, err := Load(path)
	require.NoError(t, err, "a URL alone satisfies startup validation; tokens come from the web UI")
	assert.Equal(t, "https://abs.example", cfg.Audiobookshelf.URL)
	assert.Empty(t, cfg.Audiobookshelf.Token)
	assert.Empty(t, cfg.Hardcover.Token)
}

func TestValidateRequiresAudiobookshelfURL(t *testing.T) {
	for _, key := range []string{"AUDIOBOOKSHELF_URL", "AUDIOBOOKSHELF_TOKEN", "HARDCOVER_TOKEN"} {
		t.Setenv(key, "")
	}

	_, err := Load("")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "AUDIOBOOKSHELF_URL")
}

func TestLoadIgnoresRemovedSingleUserConfigKeys(t *testing.T) {
	t.Setenv("AUDIOBOOKSHELF_URL", "https://abs.example")

	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(
		"server:\n  enable_web_ui: false\nsync:\n  single_user_mode: true\n  single_user_username: legacy\n",
	), 0o600))

	cfg, err := Load(path)
	require.NoError(t, err, "removed keys are ignored rather than rejecting the file")
	assert.Equal(t, "https://abs.example", cfg.Audiobookshelf.URL)
}

func TestLoadConfigSyncLibrariesFromFile(t *testing.T) {
	t.Setenv("AUDIOBOOKSHELF_URL", "https://example.com/audiobookshelf")
	t.Setenv("AUDIOBOOKSHELF_TOKEN", "test-audiobookshelf-token")
	t.Setenv("HARDCOVER_TOKEN", "test-hardcover-token")
	t.Setenv("SYNC_LIBRARIES_INCLUDE", "")
	t.Setenv("SYNC_LIBRARIES_EXCLUDE", "")

	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("sync:\n  libraries:\n    include:\n      - Audiobooks\n    exclude:\n      - Podcasts\n"), 0644))

	cfg, err := Load(path)
	require.NoError(t, err)
	assert.Equal(t, []string{"Audiobooks"}, cfg.Sync.Libraries.Include)
	assert.Equal(t, []string{"Podcasts"}, cfg.Sync.Libraries.Exclude)
}

func TestDatabaseSyncRunReportRetentionUsesYAMLAndEnvironment(t *testing.T) {
	t.Setenv("AUDIOBOOKSHELF_URL", "https://example.com/audiobookshelf")
	t.Setenv("AUDIOBOOKSHELF_TOKEN", "test-audiobookshelf-token")
	t.Setenv("HARDCOVER_TOKEN", "test-hardcover-token")
	t.Setenv("DATABASE_SYNC_RUN_REPORT_RETENTION", "7")

	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("database:\n  sync_run_report_retention: 3\n"), 0644))
	cfg, err := Load(path)
	require.NoError(t, err)
	assert.Equal(t, 7, cfg.Database.SyncRunReportRetention)

	t.Setenv("DATABASE_SYNC_RUN_REPORT_RETENTION", "")
	cfg, err = Load(path)
	require.NoError(t, err)
	assert.Equal(t, 3, cfg.Database.SyncRunReportRetention)
}

func TestAudiobookshelfNetworkTrustDefaultYAMLAndEnvironment(t *testing.T) {
	t.Setenv("AUDIOBOOKSHELF_URL", "")
	t.Setenv("AUDIOBOOKSHELF_TOKEN", "abs-token")
	t.Setenv("AUDIOBOOKSHELF_NETWORK_TRUST", "")
	t.Setenv("HARDCOVER_TOKEN", "hc-token")
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("audiobookshelf:\n  url: https://abs.example\n  network_trust: public_only\n"), 0644))

	cfg, err := Load(path)
	require.NoError(t, err)
	assert.Equal(t, "public_only", cfg.Audiobookshelf.NetworkTrust)

	t.Setenv("AUDIOBOOKSHELF_NETWORK_TRUST", "allow_private")
	cfg, err = Load(path)
	require.NoError(t, err)
	assert.Equal(t, "allow_private", cfg.Audiobookshelf.NetworkTrust)

	t.Setenv("AUDIOBOOKSHELF_NETWORK_TRUST", "")
	defaultCfg := DefaultConfig()
	assert.Equal(t, "allow_private", defaultCfg.Audiobookshelf.NetworkTrust)
}

func TestAudiobookshelfNetworkTrustRejectsUnsupportedValues(t *testing.T) {
	t.Setenv("AUDIOBOOKSHELF_URL", "https://abs.example")
	t.Setenv("AUDIOBOOKSHELF_TOKEN", "abs-token")
	t.Setenv("AUDIOBOOKSHELF_NETWORK_TRUST", "trust_everything")
	t.Setenv("HARDCOVER_TOKEN", "hc-token")
	_, err := Load("")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "audiobookshelf.network_trust")
	assert.Contains(t, err.Error(), "trust_everything")
}

func TestAudiobookshelfConfigValidatesAndNormalizesURL(t *testing.T) {
	t.Setenv("AUDIOBOOKSHELF_URL", "")
	t.Setenv("AUDIOBOOKSHELF_TOKEN", "abs-token")
	t.Setenv("AUDIOBOOKSHELF_NETWORK_TRUST", "")
	t.Setenv("HARDCOVER_TOKEN", "hc-token")
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("audiobookshelf:\n  url: http://abs.example/\n"), 0644))
	cfg, err := Load(path)
	require.NoError(t, err)
	assert.Equal(t, "http://abs.example", cfg.Audiobookshelf.URL)

	t.Setenv("AUDIOBOOKSHELF_NETWORK_TRUST", "public_only")
	_, err = Load(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must use https")
}

func TestLoadForToolLayersQuietlyWithoutServiceRequirements(t *testing.T) {
	for _, key := range []string{
		"AUDIOBOOKSHELF_URL", "AUDIOBOOKSHELF_TOKEN", "AUDIOBOOKSHELF_NETWORK_TRUST",
		"AUDIOBOOKSHELF_AUDNEXUS_REGION", "HARDCOVER_TOKEN",
	} {
		t.Setenv(key, "")
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(
		"audiobookshelf:\n  url: http://abs.lan:13378/\n  network_trust: allow_private\n  audnexus_region: xx\nhardcover:\n  token: file-token\n",
	), 0o600))

	var cfg *Config
	stdout := captureStdout(t, func() {
		var err error
		cfg, err = LoadForTool(path)
		require.NoError(t, err)
	})
	assert.Empty(t, stdout, "standalone commands keep stdout for their own output")
	assert.Equal(t, "http://abs.lan:13378", cfg.Audiobookshelf.URL)
	assert.Equal(t, "us", cfg.Audiobookshelf.AudnexusRegion, "an unsupported region warns and uses US")
	assert.Equal(t, "file-token", cfg.Hardcover.Token)

	t.Setenv("HARDCOVER_TOKEN", "env-token")
	t.Setenv("AUDIOBOOKSHELF_URL", "https://abs.example/")
	t.Setenv("AUDIOBOOKSHELF_NETWORK_TRUST", "public_only")
	cfg, err := LoadForTool(path)
	require.NoError(t, err)
	assert.Equal(t, "env-token", cfg.Hardcover.Token)
	assert.Equal(t, "public_only", cfg.Audiobookshelf.NetworkTrust)
	assert.Equal(t, "https://abs.example", cfg.Audiobookshelf.URL)

	t.Setenv("AUDIOBOOKSHELF_URL", "http://abs.example")
	_, err = LoadForTool(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must use https")

	t.Setenv("AUDIOBOOKSHELF_NETWORK_TRUST", "trust_everything")
	_, err = LoadForTool(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "audiobookshelf.network_trust")

	t.Setenv("AUDIOBOOKSHELF_URL", "")
	t.Setenv("AUDIOBOOKSHELF_NETWORK_TRUST", "")
	cfg, err = LoadForTool("")
	require.NoError(t, err, "Hardcover-only environment configuration needs no Audiobookshelf settings")
	assert.Equal(t, "env-token", cfg.Hardcover.Token)
	assert.Empty(t, cfg.Audiobookshelf.URL)
	assert.Equal(t, "allow_private", cfg.Audiobookshelf.NetworkTrust)

	_, err = LoadForTool(filepath.Join(t.TempDir(), "missing.yaml"))
	require.Error(t, err, "a named configuration file must exist")
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	original := os.Stdout
	os.Stdout = writer
	defer func() { os.Stdout = original }()
	fn()
	require.NoError(t, writer.Close())
	output, err := io.ReadAll(reader)
	require.NoError(t, err)
	return string(output)
}

func TestLoadConfigNormalizesAudnexusRegionAfterLayering(t *testing.T) {
	for _, test := range []struct {
		name string
		env  string
		yaml string
		want string
	}{
		{"environment overrides YAML", " JP ", "audiobookshelf:\n  audnexus_region: de\n", "jp"},
		{"YAML is normalized", "", "audiobookshelf:\n  audnexus_region: UK\n", "uk"},
		{"unsupported environment falls back", "mx", "", "us"},
		{"omitted region defaults to empty", "", "audiobookshelf: {}\n", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("AUDIOBOOKSHELF_URL", "https://example.com/audiobookshelf")
			t.Setenv("AUDIOBOOKSHELF_TOKEN", "test-audiobookshelf-token")
			t.Setenv("HARDCOVER_TOKEN", "test-hardcover-token")
			t.Setenv("AUDIOBOOKSHELF_AUDNEXUS_REGION", test.env)

			path := ""
			if test.yaml != "" {
				path = filepath.Join(t.TempDir(), "config.yaml")
				require.NoError(t, os.WriteFile(path, []byte(test.yaml), 0600))
			}
			cfg, err := Load(path)
			require.NoError(t, err)
			assert.Equal(t, test.want, cfg.Audiobookshelf.AudnexusRegion)
		})
	}
}

func TestNormalizeAudnexusRegionSupportsConfiguredRegions(t *testing.T) {
	for _, region := range []string{"us", "ca", "uk", "au", "de", "fr", "es", "in", "it", "jp"} {
		t.Run(region, func(t *testing.T) {
			normalized, valid := NormalizeAudnexusRegion(strings.ToUpper(region))
			assert.True(t, valid)
			assert.Equal(t, region, normalized)
		})
	}
}

func TestOwnershipRecheckDaysDefaultsAndLoadsOverrides(t *testing.T) {
	t.Setenv("SYNC_OWNERSHIP_RECHECK_DAYS", "")
	cfg, err := LoadForTool("")
	require.NoError(t, err)
	assert.Equal(t, DefaultOwnershipRecheckDays, cfg.Sync.OwnershipRecheckDays)

	for _, test := range []struct {
		name string
		yaml string
		env  string
		want int
	}{
		{name: "yaml value", yaml: "sync:\n  ownership_recheck_days: 12\n", want: 12},
		{name: "yaml explicit zero", yaml: "sync:\n  ownership_recheck_days: 0\n", want: 0},
		{name: "environment overrides yaml", yaml: "sync:\n  ownership_recheck_days: 12\n", env: "0", want: 0},
		{name: "negative falls back", yaml: "sync:\n  ownership_recheck_days: -1\n", want: DefaultOwnershipRecheckDays},
		{name: "duration overflow falls back", yaml: "sync:\n  ownership_recheck_days: 106752\n", want: DefaultOwnershipRecheckDays},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("SYNC_OWNERSHIP_RECHECK_DAYS", test.env)
			path := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(path, []byte(test.yaml), 0o600))
			cfg, err := LoadForTool(path)
			require.NoError(t, err)
			assert.Equal(t, test.want, cfg.Sync.OwnershipRecheckDays)
		})
	}
}

func TestActiveProgressOnlyDefaultsAndLoadsOverrides(t *testing.T) {
	t.Setenv("SYNC_ACTIVE_PROGRESS_ONLY", "")
	cfg, err := LoadForTool("")
	require.NoError(t, err)
	assert.False(t, cfg.Sync.ActiveProgressOnly, "the default must keep existing behavior")

	for _, test := range []struct {
		name string
		yaml string
		env  string
		want bool
	}{
		{name: "yaml value", yaml: "sync:\n  active_progress_only: true\n", want: true},
		{name: "yaml explicit false", yaml: "sync:\n  active_progress_only: false\n", want: false},
		{name: "environment enables", yaml: "sync:\n  active_progress_only: false\n", env: "true", want: true},
		{name: "environment disables", yaml: "sync:\n  active_progress_only: true\n", env: "false", want: false},
		{name: "missing keeps default", yaml: "sync:\n  incremental: true\n", want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("SYNC_ACTIVE_PROGRESS_ONLY", test.env)
			path := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(path, []byte(test.yaml), 0o600))
			cfg, err := LoadForTool(path)
			require.NoError(t, err)
			assert.Equal(t, test.want, cfg.Sync.ActiveProgressOnly)
		})
	}
}

func TestPreserveDNFDefaultsAndLoadsOverrides(t *testing.T) {
	t.Setenv("SYNC_PRESERVE_DNF", "")
	cfg, err := LoadForTool("")
	require.NoError(t, err)
	assert.True(t, cfg.Sync.PreserveDNF, "DNF preservation defaults to enabled")

	for _, test := range []struct {
		name string
		yaml string
		env  string
		want bool
	}{
		{name: "yaml explicit false", yaml: "sync:\n  preserve_dnf: false\n", want: false},
		{name: "yaml explicit true", yaml: "sync:\n  preserve_dnf: true\n", want: true},
		{name: "environment enables", yaml: "sync:\n  preserve_dnf: false\n", env: "true", want: true},
		{name: "environment disables", yaml: "sync:\n  preserve_dnf: true\n", env: "false", want: false},
		{name: "environment without config file", env: "false", want: false},
		{name: "missing keeps default", yaml: "sync:\n  incremental: true\n", want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("SYNC_PRESERVE_DNF", test.env)
			path := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(path, []byte(test.yaml), 0o600))
			cfg, err := LoadForTool(path)
			require.NoError(t, err)
			assert.Equal(t, test.want, cfg.Sync.PreserveDNF)
		})
	}
}

func TestConfigFileOmittedBooleansKeepDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("audiobookshelf:\n  url: https://abs.example\n"), 0o600))

	cfg, err := LoadForTool(path)
	require.NoError(t, err)
	assert.True(t, cfg.Sync.Incremental, "an omitted boolean must keep its default")
	assert.True(t, cfg.Sync.SyncWantToRead)
	assert.True(t, cfg.Sync.ProcessUnreadBooks)
	assert.True(t, cfg.Sync.PreserveDNF)
	assert.True(t, cfg.Authentication.Session.HttpOnly)

	require.NoError(t, os.WriteFile(path, []byte(
		"audiobookshelf:\n  url: https://abs.example\nsync:\n  preserve_dnf: false\n  incremental: false\n",
	), 0o600))
	cfg, err = LoadForTool(path)
	require.NoError(t, err)
	assert.False(t, cfg.Sync.PreserveDNF, "an explicit false must still win")
	assert.False(t, cfg.Sync.Incremental)
	assert.True(t, cfg.Sync.SyncWantToRead, "other omitted booleans keep their defaults")
}
