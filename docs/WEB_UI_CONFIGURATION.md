# Web UI Configuration Guide

This guide explains how to configure the audiobookshelf-hardcover-sync web UI. The
web UI is always enabled and is the only supported operating mode. The previous
headless mode (`enable_web_ui: false`) has been removed.

## Overview

The application always runs the multi-user web UI. At startup it requires only
`AUDIOBOOKSHELF_URL`; Audiobookshelf and Hardcover tokens are configured per
profile in the web UI, or carried in from an existing `config.yaml` by the
automatic migration described below.

## Configuration

### Environment Variables

| Variable | Description | Default | Required |
|----------|-------------|---------|----------|
| `AUDIOBOOKSHELF_URL` | Audiobookshelf server URL | - | Yes |
| `AUDIOBOOKSHELF_TOKEN` | Audiobookshelf API token, used to seed the default profile during migration | - | No |
| `HARDCOVER_TOKEN` | Hardcover API token, used to seed the default profile during migration | - | No |
| `PORT` | HTTP server port | `8080` | No |

The `ENABLE_WEB_UI` environment variable and the `server.enable_web_ui` config
key have been removed. They are ignored if present.

### Configuration File

Add the following to your `config.yaml`:

```yaml
server:
  port: 8080                   # HTTP server port
  shutdown_timeout: 30s        # Graceful shutdown timeout

audiobookshelf:
  url: "https://audiobookshelf.example.com"
  # Optional: seeds the default profile on first start (migration)
  token: "your-audiobookshelf-token"

hardcover:
  # Optional: seeds the default profile on first start (migration)
  token: "your-hardcover-token"
```

## Operating Model

The web UI is always available at `http://localhost:8080`:

- Multi-user support with individual token management
- REST API endpoints
- Real-time monitoring
- Encrypted token storage
- Tokens configured per profile in the web UI

### Periodic sync

Periodic sync is driven by `sync.sync_interval` (default `1h`) and runs for every
profile. Pass `--server-only` to run the web UI without starting the periodic
sync scheduler; you can then trigger syncs from the UI or API.

## Migration from headless mode

On first start, if a `config.yaml` containing `audiobookshelf`/`hardcover`
configuration exists and no sync profiles exist yet, the app automatically
creates a default profile from it and writes a timestamped backup of the config
file next to it. Open the web UI to review the default profile or add more.

After migration, tokens are managed through the web UI; the token values in
`config.yaml` are only read the first time a profile is created.

## Examples

### Docker

```yaml
version: '3.8'
services:
  audiobookshelf-sync:
    image: audiobookshelf-hardcover-sync:latest
    environment:
      - AUDIOBOOKSHELF_URL=https://audiobookshelf.example.com
    ports:
      - "8080:8080"
    volumes:
      - ./data:/app/data
```

### Command Line

```bash
# Web UI plus periodic sync
./audiobookshelf-hardcover-sync --audiobookshelf-url https://audiobookshelf.example.com

# Web UI only, no periodic sync scheduler
./audiobookshelf-hardcover-sync --config config.yaml --server-only
```

## Troubleshooting

### Common Issues

1. **"Required configuration fields are missing: AUDIOBOOKSHELF_URL"**
   - Set `AUDIOBOOKSHELF_URL` (or `audiobookshelf.url`). Tokens are not required
     at startup; configure them per profile in the web UI.

2. **Port conflicts**
   - Change the port with `PORT=8081` or `server.port: 8081`

### Configuration Validation

The application requires `AUDIOBOOKSHELF_URL` at startup. Audiobookshelf and
Hardcover tokens are configured through the web UI, so they are not required to
start the service.

### Debug Mode

Enable debug logging to see detailed configuration information:

```bash
LOG_LEVEL=debug ./audiobookshelf-hardcover-sync --config config.yaml
```

## Security Considerations

- Tokens are encrypted at rest using AES-256-GCM
- **HTTPS:** Use HTTPS in production (configure a reverse proxy)
- **Authentication:** Enable authentication for the web UI to restrict access
