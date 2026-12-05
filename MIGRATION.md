# Migration Guide for Audiobookshelf-Hardcover-Sync

This guide will help you migrate from previous versions to the latest version, which represents a complete rewrite of the application with many architectural improvements and breaking changes.

## Major Changes: Environment Variables to Configuration Files

The most significant change is the shift from a purely environment variable-based configuration to a YAML configuration file system. Previous versions of the application relied entirely on environment variables, while this version introduces a comprehensive configuration file system.

### New Configuration File System

A new `config.yaml` file is now used for configuration, with an example provided in `config.example.yaml`. This file contains sections for:

- Server settings
- Logging configuration
- Audiobookshelf connection details
- Hardcover connection details
- Rate limiting parameters
- Sync options and preferences
- Path configurations

### Migration from Environment Variables

If you previously used environment variables for configuration, you will need to migrate to the new configuration file system. Below is a mapping of key environment variables to their configuration file equivalents:

| Previous Environment Variable | New Configuration | Default |
|-------------------------------|-------------------|---------||
| `AUDIOBOOKSHELF_URL` | `audiobookshelf.url` | N/A |
| `AUDIOBOOKSHELF_TOKEN` | `audiobookshelf.token` | N/A |
| `HARDCOVER_TOKEN` | `hardcover.token` | N/A |
| `HARDCOVER_SYNC_DELAY_MS` | Removed (see Rate Limiting) | N/A |
| `LOG_LEVEL` | `logging.level` | "info" |
| `LOG_FORMAT` | `logging.format` | "json" |
| `SYNC_INTERVAL` | `app.sync_interval` | "1h" |
| `MINIMUM_PROGRESS` | `app.minimum_progress` | 0.01 |
| `PROGRESS_CHANGE_THRESHOLD` | `sync.min_change_threshold` | 60 (seconds) |
| `SYNC_WANT_TO_READ` | `app.sync_want_to_read` | true |

## Breaking Changes

### Headless mode removed; the web UI is mandatory

The web UI is now always enabled and is the only operating mode. There is no
headless or single-user mode:

- The `server.enable_web_ui` config key and `ENABLE_WEB_UI` environment variable
  were removed and are ignored if present. The server always binds
  `server.port` (default `8080`) on all interfaces.
- Startup requires only `audiobookshelf.url` (`AUDIOBOOKSHELF_URL`).
  `audiobookshelf.token` and `hardcover.token` are optional and are only used to
  seed the default profile on first start; configure tokens per profile in the
  web UI afterwards.
- The `--once` flag was removed. Invoking it fails with
  `flag provided but not defined: -once`. Anyone who ran `--once` from cron or a
  systemd timer must instead run the service and let the periodic scheduler (or
  a web UI/API-triggered sync) do the work. A profile is required: an existing
  `config.yaml` is migrated into a default profile on first start, while
  environment-only setups must create a profile in the web UI.
- The removed `sync.single_user_mode` and `sync.single_user_username` settings
  had no behavioral effect and can be deleted from `config.yaml`.

Because the web UI is now reachable on deployments that previously ran headless,
and authentication is disabled by default, enable `authentication.enabled` or
restrict network access (for example, keep the port on a private network or put
the service behind a reverse proxy) before exposing it. A startup warning is
logged while authentication is disabled.

### Audiobookshelf URL trust

Configure Audiobookshelf URLs as absolute `http://` or `https://` URLs. In
particular, an `edition` CLI configuration that used a bare host or host:port
must add a scheme. Audiobookshelf requests now connect directly and ignore
`HTTP_PROXY`, `HTTPS_PROXY`, and `NO_PROXY`; deployments that previously used a
proxy need a direct route to the configured Audiobookshelf server. These
requirements apply to both network trust modes.

### Audiobook identifier fallback and saved matches

Audiobooks now try regional Audible mappings, ISBN, and exact audiobook edition
ASIN, in that order. A completed mapping miss permits ISBN matching even when
Audiobookshelf has a valid ASIN; lookup errors and conflicting results block
lower-priority matching. Previously unmatched books may therefore sync
automatically on their next run, including reading progress and enabled
ownership updates.
Ebook matching is unchanged.

Verified audiobook ISBN matches without an ASIN are now saved for reuse.
Audiobook ISBN matches with an ASIN and audiobook edition-ASIN fallbacks remain
temporary. Incremental sync resolves these temporary matches again and uses
progress checkpoints to avoid repeating writes for an unchanged target.

Synced and already-current fallback matches with a valid ASIN offer **Import
Audible edition**. A verified import replaces the local match with its returned
book, edition, and regional Audible identifier, then invalidates old progress
checkpoints. The returned book may differ from the fallback target. Existing
reading progress and history on the previous Hardcover book stay there; the
preview explains this before submission. If ownership syncing marked the old
book as Owned, importing a different target does not remove its Owned-list entry.

No configuration or manual state migration is required. Sync Status displays
the underlying identifier method, with **(temporary)** on temporary audiobook
fallbacks. See the [match-method table in README.md](README.md#matching-and-saved-editions).
Audiobook edition creation never writes the ABS Audible ASIN to `editions.asin`,
and a failed Audible import never falls back to inserting that ASIN.

### Sync Status API

The legacy global sync, per-profile status, and summary endpoints were removed.
Use `GET /api/status` for lightweight profile lifecycle/count snapshots and
`GET /api/profiles/{id}/runs/{runId}/details` for authenticated full run details.
The canonical schema uses `queued_at`, `processed_so_far`, and `book_outcomes`;
the `run_started_at`, `processed_count`, and `attention_records` aliases were
removed. Filter `book_outcomes` for `needs_review`, `not_found`, and `failed`
records. The legacy top-level `status`, `dry_run`, `books_total`, `error`,
`progress`, and `last_sync` fields were also removed in favor of the nested
snapshot and `last_attempted_at`/`last_successful_at`.

### Profile API Credentials

Profile API responses no longer echo `audiobookshelf_token` or
`hardcover_token`, regardless of authentication or role. API clients that read
credentials back from profile responses must retain their own values instead.
Omitted or empty token fields in a configuration update preserve the stored
tokens.

### Authentication and Existing Profiles

When authentication is enabled, pre-existing profiles without an owner remain
active and continue to run scheduled syncs. Administrators can still manage
them, but regular users and viewers cannot see or use them. To give a regular
user control of one, create a new profile while signed in as that user, then
have an administrator remove the old profile to prevent duplicate syncs.

### Removed Environment Variables

- **`HARDCOVER_SYNC_DELAY_MS`**: Replaced with request pacing and concurrency limiting
  - **Migration**: Use the rate limiting configuration in `config.yaml` instead
- **`RATE_LIMIT_BURST` / `rate_limit.burst`**: This setting has been removed and no longer has any effect
  - **Migration**: Delete it from your environment or YAML configuration. To adjust rate limiting, use `RATE_LIMIT_RATE` / `rate_limit.rate` to control how often requests are sent and `RATE_LIMIT_MAX_CONCURRENT` / `rate_limit.max_concurrent` to limit simultaneous requests.
- **`AUDIOBOOK_MATCH_MODE`**: This legacy option has been removed
  - **Migration**: No action needed, improved matching is now the default

### New Environment Variables (Optional)

- **`HARDCOVER_BASE_URL`**: Override the Hardcover GraphQL API base URL (default: https://api.hardcover.app/v1/graphql)
- **`RATE_LIMIT_RATE`**: Minimum time between Hardcover API requests (e.g., `2s` for 30 requests/minute)
- **`RATE_LIMIT_MAX_CONCURRENT`**: Maximum number of concurrent requests (e.g., `3`)
- **`CONFIG_FILE`**: Path to the configuration file (default: "./config.yaml")

### New Configuration Options

- **`sync.incremental`**: Controls incremental sync (default: true)
- **`sync.state_file`**: Path to store sync state (default: "./data/sync_state.json")
- **`sync.min_change_threshold`**: Minimum progress change threshold in seconds (default: 60)
- **`app.sync_owned`**: Enable ownership syncing between platforms (default: true)
- **`paths.cache_dir`**: Directory for cache files (default: "./cache")
- **`paths.mismatch_output_dir`**: Directory to store mismatch files (default: "./mismatches")
- **`rate_limit`**: Configuration section for rate limiting

Note: The Hardcover client now uses a unified configuration builder. It honors `hardcover.base_url` (defaulting to the official endpoint) and all `rate_limit.*` settings.

### Audnex Region Preferences

Service-mode sync, edition drafts, and edition creation use the legacy
`AUDIOBOOKSHELF_AUDNEXUS_REGION` setting as a fallback when a profile has no
saved `sync_config.audnexus_region`, and US when neither is set. When a
single-user config is migrated to profile storage, its legacy region is copied
to the `default` profile. To prefer a different region for one profile, set
`audnexus_region` for it through `PUT /api/profiles/{id}/config`.

### Data Storage Changes
- **State File**: The application now maintains state between runs in a JSON file
  - **Migration**: Ensure the directory for state files exists (default: "./data")
  - **Configuration**: Set via `sync.state_file` in config.yaml
  - **Compatibility**: A legacy v1 timestamp-only file at the configured `sync.state_file` path is accepted with empty checkpoints so the first run rebuilds them. Unversioned legacy `books` files and v2 checkpoint files at that path are retained and normalized to the current explicit state version on their next save; no book-field conversion is required.
  - **Previous cache location**: `./cache/sync_state.json` is no longer read or relocated. Those v1-only files contained timestamp metadata now superseded by database timestamps; the first sync after upgrading writes per-book checkpoints to `sync.state_file` (default: `./data/sync_state.json`).
  - **Edition associations and downgrade limit**: This release stores confirmed audiobook matches from exact regional Audible mappings alongside sync checkpoints. It reads existing sync state schema `3.0` checkpoints without losing their book records and writes sync state schema `4.0`. The previous application release `v4.0.0` reads sync state schemas only through `3.0`, so it cannot use a `4.0` state file; the application does not convert it back. Before upgrading, copy each state file you may need for rollback. Restore a schema `3.0` copy to roll back with the previous checkpoints. If no such copy is available, point the older application at a new or empty state-file path so it can rebuild checkpoints. For CLI configuration use `sync.state_file` or `SYNC_STATE_FILE`; for a web profile use its `sync_config.state_file`. The rejected schema `4.0` file remains untouched, but its saved edition associations cannot be used by the older application.
- **Mismatch Files**: Mismatches are now stored as individual files in a dedicated directory
  - **Migration**: Ensure the mismatch directory exists (default: "./mismatches")
  - **Configuration**: Set via `paths.mismatch_output_dir` in config.yaml

## Docker Changes

If you're using Docker, there are several important changes:

- **Config File**: You now need to provide a configuration file instead of just environment variables
- **Volume Mounting**: You should now mount these volumes:
  - `/app/config` - for configuration files (e.g., config.yaml)
  - `/app/data` - for state and other persistent data
  - `/app/mismatches` - for mismatch output files (if needed)

Example docker-compose.yml:

```yaml
version: '3'
services:
  audiobookshelf-hardcover-sync:
    image: drallgood/audiobookshelf-hardcover-sync:latest
    volumes:
      - ./config:/app/config
      - ./data:/app/data
      - ./mismatches:/app/mismatches
    environment:
      # You can still override some config values with environment variables
      # but a config.yaml file is now required in the config directory
      - LOG_LEVEL=info
    restart: unless-stopped
```

Example minimal config.yaml to place in your ./config directory:

```yaml
# Audiobookshelf configuration
audiobookshelf:
  url: "https://your-audiobookshelf-instance.com"
  token: "your-audiobookshelf-token"

# Hardcover configuration
hardcover:
  token: "your-hardcover-token"

# Sync configuration
sync:
  incremental: true
  state_file: "/app/data/sync_state.json"
```

## API Changes

### GraphQL Client
- The application now uses GraphQL exclusively for Hardcover API interactions
  - **Migration**: No action needed, but any custom scripts interacting with the application may need updates

### Progress Tracking
- Progress is now tracked using `progress_seconds` instead of percentage-based progress
  - **Migration**: No action needed, conversion happens automatically

## Upgrade Steps

1. **Create a Configuration File**
   ```bash
   # Create config directory if not exists
   mkdir -p config
   
   # Copy the example configuration
   cp config.example.yaml config/config.yaml
   
   # Edit the configuration file
   nano config/config.yaml
   ```

2. **Transfer Environment Variables to Configuration**
   - Move values from your environment variables to the appropriate sections in config.yaml
   - See the mapping table above for guidance on where each setting belongs
   - Example:
     ```yaml
     audiobookshelf:
       url: "https://your-audiobookshelf-instance.com"  # was AUDIOBOOKSHELF_URL
       token: "your-token-here"  # was AUDIOBOOKSHELF_TOKEN
     ```

3. **Prepare Directories**
   ```bash
   # Create directories for state and mismatches
   mkdir -p data mismatches
   ```

4. **Remove Deprecated Environment Variables**
   - Remove any deprecated variables from your startup scripts or environment
   - Specifically, remove `HARDCOVER_SYNC_DELAY_MS` and `AUDIOBOOK_MATCH_MODE`

5. **Run Initial Sync**
   - The first sync after upgrading will be a full sync
   - Subsequent syncs will use the new incremental sync system
   - Command: `./audiobookshelf-hardcover-sync`

6. **Check Logs**
   - Review logs to ensure everything is working as expected
   - Adjust log level in config.yaml if needed (`logging.level: "debug"`)

## Troubleshooting Common Issues

### Rate Limiting Errors
- If you see rate limiting errors, adjust the rate limit settings in your config.yaml:
  ```yaml
  rate_limit:
    rate: "3000ms"  # Increase this value to slow down requests
  ```

### Progress Not Syncing
- Ensure your Hardcover instance is properly configured
- Check that progress tracking is correctly configured in your config.yaml
- Make sure `app.minimum_progress` is set appropriately (default: 0.01)

### Missing Mismatches
- Verify that the mismatch output directory is correctly set in config.yaml:
  ```yaml
  paths:
    mismatch_output_dir: "./mismatches"
  ```
- Check that the directory exists and has proper write permissions

### State File Issues
- If you encounter problems with incremental sync, try removing the state file to force a full sync:
  ```bash
  rm data/sync_state.json
  ```
- Ensure the path in config.yaml is correct:
  ```yaml
  sync:
    state_file: "./data/sync_state.json"
  ```

### Configuration File Not Found
- Make sure config.yaml is in the expected location (default: ./config.yaml)
- You can specify a different location with the CONFIG_FILE environment variable

## Getting Help

If you encounter issues not covered by this guide:
- Check the [project README](README.md) for updated documentation
- Open an issue on the GitHub repository with details about your problem
- Include logs and configuration (with sensitive information redacted)
