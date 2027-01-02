# audiobookshelf-hardcover-sync

[![Trivy Scan](https://github.com/drallgood/audiobookshelf-hardcover-sync/actions/workflows/trivy.yml/badge.svg)](https://github.com/drallgood/audiobookshelf-hardcover-sync/actions/workflows/trivy.yml)
[![Go Report Card](https://goreportcard.com/badge/github.com/drallgood/audiobookshelf-hardcover-sync)](https://goreportcard.com/report/github.com/drallgood/audiobookshelf-hardcover-sync)
[![License](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![GitHub release (latest by date)](https://img.shields.io/github/v/release/drallgood/audiobookshelf-hardcover-sync?label=latest%20release)](https://github.com/drallgood/audiobookshelf-hardcover-sync/releases/latest)

> **Note:** This README reflects the latest development version. For documentation specific to the latest stable release, please check the [latest release](https://github.com/drallgood/audiobookshelf-hardcover-sync/releases/latest) on GitHub.

Automatically syncs your Audiobookshelf library with Hardcover, including reading progress, book status, and ownership information.

## Configuration

The application always runs the multi-user web UI, and the **web UI is the primary
place to configure sync**. Per-profile settings — the Audiobookshelf and Hardcover
tokens, sync options, and collection mirroring — are stored in the database and
managed from the UI or the REST API. A `config.yaml` file and environment
variables are still supported, but only for **deployment-wide settings** and for
**bootstrapping the first profile**:

- **Deployment-wide settings** are read at startup from the environment or
  `config.yaml`: server port, logging, database, authentication, file paths, rate
  limiting, the Audiobookshelf network-trust policy, and the global
  `sync.sync_interval` scheduler.
- **Bootstrap**: on first start, an existing `config.yaml` that contains
  `audiobookshelf`/`hardcover` values seeds a "Default Profile". Environment-only
  setups are not migrated; create a profile in the web UI instead.
- **Per-profile settings are not re-read after migration**: tokens and sync
  options in `config.yaml` are used only while the default profile is created.
  Edit them in the web UI afterward.

At minimum, startup requires `AUDIOBOOKSHELF_URL`, supplied with
`--audiobookshelf-url`, the `AUDIOBOOKSHELF_URL` environment variable, or
`audiobookshelf.url` in the config file. See the
[Configuration Reference](#configuration-reference) for the full list.

## 🎉 Multi-Profile Sync Support (v3.0.0+)

**audiobookshelf-hardcover-sync** now supports multiple sync profiles with a modern web interface and secure token management!

### Key Features

- **🌐 Web Management Interface**: Modern, responsive web UI at `http://localhost:8080`
- **👥 Multiple Sync Profiles**: Each profile can have individual Audiobookshelf and Hardcover tokens
- **🔒 Secure Storage**: All API tokens encrypted at rest with AES-256-GCM
- **🔄 Concurrent Syncing**: Multiple profiles can sync simultaneously
- **📊 Real-Time Monitoring**: Live sync status with quiet auto-refresh and automatic retry after a temporary profile-load failure
- **🔧 REST API**: Complete programmatic control via RESTful endpoints
- **⬆️ Automatic Migration**: Seamless upgrade from single-profile setups
- **🚀 Cache Busting**: Automatic cache invalidation ensures profiles always get the latest UI updates

### Browser support

The web interface supports desktop Chrome 84+, Edge 84+, Firefox 74+, and Safari 15+, plus Safari on iOS 15.5+. These minimums account for optional chaining in the untranspiled JavaScript, flexbox `gap` in the layout, and `focus({ preventScroll: true })` when live status cards update. The loading overlay's background blur is decorative and may differ between supported browsers. Other mobile browsers may scroll when focus is restored during a status update.

### Quick Start (Multi-User)

1. **Start the application**:
   ```bash
   # Web UI plus periodic sync
   ./audiobookshelf-hardcover-sync

   # Web UI only, without the periodic sync scheduler
   ./audiobookshelf-hardcover-sync --server-only
   ```

2. **Access the web interface**: Open `http://localhost:8080` in your browser

3. **Add Sync Profiles**: Use the "Add Profile" tab to create profiles with individual tokens

4. **Monitor syncs**: View real-time sync status and control operations

### Migration from Single-Profile

Existing single-profile setups are **automatically migrated** on first startup:

- Your existing `config.yaml` is detected and backed up
- A "Default Profile" is created with your current configuration
- All functionality continues to work as before
- Access the new web interface at `http://localhost:8080`

### REST API Endpoints

| Method | Endpoint | Description |
|--------|----------|-------------|
| `GET` | `/` | Web management interface |
| `GET` | `/api/profiles` | List all sync profiles |
| `POST` | `/api/profiles` | Create new sync profile |
| `GET` | `/api/profiles/{id}` | Get profile details |
| `PUT` | `/api/profiles/{id}` | Update profile |
| `DELETE` | `/api/profiles/{id}` | Delete profile |
| `PUT` | `/api/profiles/{id}/config` | Update profile configuration |
| `GET` | `/api/profiles/{id}/edition-capability` | Report separate ebook and audiobook edition-write capability evidence |
| `GET` | `/api/profiles/{id}/runs/{runId}/details` | Get book-level details for a retained sync run |
| `GET` | `/api/profiles/{id}/edition-drafts/source/{itemID}` | Prepare a read-only edition draft from an Audiobookshelf item |
| `POST` | `/api/profiles/{id}/edition-drafts/create` | Create an edition from a verified needs-review sync record |
| `POST` | `/api/profiles/{id}/edition-drafts/check-import` | Check an Audible import and save its verified match |
| `DELETE` | `/api/profiles/{id}/edition-associations/{itemID}` | Forget the saved Hardcover match for one Audiobookshelf item |
| `POST` | `/api/profiles/{id}/sync` | Start sync |
| `DELETE` | `/api/profiles/{id}/sync` | Cancel sync |
| `GET` | `/api/status` | All profile statuses |

### Current-run sync status

The Sync Status page shows the current run for each profile, including its
progress and outcome counts. Select **View Details** to see the books in each
category. Each result includes its Audiobookshelf cover, format, and series
position when available, and its title links to the Audiobookshelf library
item. Known Hardcover books link to Hardcover; a needs-review result shows the
Hardcover candidate's series when available and links the candidate title. A
candidate's published year is retained when Hardcover provides a usable release
date, including when the title search omits it. An unmatched audiobook with a
usable Audible ASIN is marked `audible_import_available` and has no Hardcover
candidate. The Audiobookshelf ASIN links to Audible, and its ISBN links to a
Goodreads search. Hardcover candidate identifiers are omitted because no
matching edition has been confirmed.

#### Add an edition, import by Audible ASIN, or forget a match from View Details

After a sync finishes or is canceled, open **View Details**:

- **Add edition** appears on eligible needs-review books. It adds or reuses an
  edition on the Hardcover candidate, or opens **Import by Audible ASIN** when
  the reason is `audible_import_available` and no candidate is selected.
- **Import Audible edition** appears on synced, already-current, or skipped audiobooks
  matched by ISBN or edition ASIN when they have a valid Audiobookshelf ASIN.
  It opens the same **Import by Audible ASIN** workflow.

The Audible import preview compares the Audiobookshelf item with its regional
Audnexus record. When no Hardcover book is selected, the app first checks whether
the confirmed title — and, when the publisher catalog provides it, the exact
author — matches exactly one existing Hardcover book and attaches the import to
that book, so an existing work is not duplicated by an unmapped Audible ASIN.
Only when no unambiguous existing book exists does the import use the reviewed
regional ASIN to resolve its target. Review that the
record identifies the item. The app discovers the region from Audiobookshelf and Audnexus and
shows the `ASIN:region` as read-only text. The identifier cannot be changed in
the modal. If the Audnexus lookup fails, the modal shows an error and a
**Retry preview** button while **Add edition** stays disabled. A successful
lookup hides the retry button.
Selecting **Add edition** confirms the displayed record and starts the import;
there is no separate confirmation checkbox. The action stays unavailable until
Audnexus confirms the region, and waits out any requested retry delay. Creating
editions requires profile edit access and a Hardcover token with
`write:catalog:append` access.

Preview retries, edition-creation retries, and import-status checks wait for
server-provided `Retry-After` delays when the service is busy.

Permission results are retained for the profile and token while the app is
running. Use **Refresh permissions** in View Details after granting token
scopes; changing the token also clears the result. Pending Audible imports
are checked with increasing waits of up to five seconds to conserve API
requests, and the immediate resync reuses freshly verified data.

Review the read-only preview before adding or reusing a Hardcover edition.
Audiobook metadata cannot be edited. With a selected Hardcover book, a valid
Audiobookshelf ASIN (10 ASCII letters or digits) uses regional Audible import
on that book. If the source ASIN is absent or malformed, the selected-book
workflow can insert an audiobook edition from the read-only Audiobookshelf
ISBN preview. Failed Audible discovery or import never falls back to ISBN
edition insertion. Ebooks need an ASIN or ISBN and allow detail corrections. After an
Audible import, the dialog shows the returned Hardcover book and edition.
For ISBN and edition-ASIN fallback matches, the import preview explains that
Audible import may select a different Hardcover book. Future syncs use the
imported match; reading progress and history on the previous Hardcover book
remain there and are not moved or removed.
After success, **Hardcover Edition Added** remains visible when reopening run
details, and the app resyncs that book's reading progress. If resync fails, the
edition remains added; run another sync to retry progress updates.

You can preview in dry run, but cannot add editions or forget matches. Wait for
an active sync to finish before making changes. If the book's Audiobookshelf
metadata has changed since the displayed run, run a new sync first.

Audible imports are confirmed only when Hardcover returns a regional Audible
mapping to the same audiobook edition. A `loaded` or `created` status alone is
not enough: Hardcover may reuse an existing edition without adding its mapping.
The app waits up to 30 seconds for confirmation, then keeps the import available
for read-only recovery. During the first five minutes after
submission, a missing mapping remains unconfirmed; use **Check import status**
again without resubmitting the import. After that grace period, a recovery check
verifies the returned edition and reports a final mapping problem without saving
a match. Use **Report a problem on Hardcover** to open that edition and submit a
**Report** asking Hardcover to link the regional Audible identifier, then run a
new sync after the catalogue is corrected. A new sync can also find a mapping
that appears after the final report.

The create response warns when the exact regional Audnexus title confirmed
before an unanchored import differs from the Audiobookshelf title. The
confirmed Audnexus comparison snapshot is saved with the match and retained for
read-only recovery.

If an import submitted from the dialog cannot be confirmed, follow its recovery
guidance:

- Use **Check import status** when available to confirm a regional Audible import and
  save its match without submitting it again. The recovery link is valid for 48
  hours; after it expires, inspect Hardcover before running a new sync. Retry a
  check if it temporarily fails; run a sync afterward to update reading progress.
- If no status check is available, including for an uncertain ebook or
  ISBN-based audiobook insertion, open Hardcover to inspect the book, then run a
  new sync. Avoid submitting another create while its outcome is unknown,
  including after a page reload.
- Use **Retry add edition** when the dialog confirms nothing was submitted.
  Restore access or wait for the displayed service/quota limit before retrying.

Hardcover can return an existing non-audiobook edition for an Audible identifier
that is also an ISBN-10, or for an ISBN-only audiobook insertion. The app does
not save that edition as the match and reports a format conflict with a link to
the edition. Report the format problem on Hardcover, then run a new sync after
the catalogue is corrected.

Matched books offer **Forget match** to clear this app's saved match. Nothing is
deleted from Hardcover. The next sync searches again and may find the same
edition if the catalogue has not changed.

Each processed book is counted once as `synced`, `already_current`, `skipped`,
`needs_review`, `not_found`, `failed`, or dry-run `would_sync`. A total of zero
means the number of books is not known yet, so the processed count may still
increase. A sync start durably reserves an accepted `queued` run before worker
launch; the HTTP response may race processing. The status card then follows that run through `running`,
`finalizing`, and its terminal phase. Canceled and failed runs retain their
partial counts, including unattempted candidates. The card distinguishes the
last attempted run from the last successful non-dry-run run, and labels active
dry runs without implying that Hardcover was changed.

The service retains the newest 10 terminal run reports per profile by default. Set
`database.sync_run_report_retention` or `DATABASE_SYNC_RUN_REPORT_RETENTION` to change
the retention window. View Details can open
the report for an exact run ID, including a completed, canceled, or failed run,
so the latest report remains available after a restart. While a run is active,
an empty missing-books category means `No missing books reported in this run
so far`; after a terminal run it means `No missing books reported in this run`.

For API clients, `GET /api/status` provides a lightweight snapshot with the run
ID, start time, state, totals, and outcome counts, but no book-level records.
Book-level outcomes and unredacted run errors are available from the authenticated
`GET /api/profiles/{id}/runs/{runId}/details` route; run IDs outside the retained
history return `404`. Clients can filter `book_outcomes` for `needs_review`,
`not_found`, and `failed` records. `last_attempted_at` includes dry-run,
failed, and canceled attempts; `last_successful_at` is updated only by a
successful non-dry-run completion.

### Read-only edition draft

`GET /api/profiles/{id}/edition-drafts/source/{itemID}` previews Audiobookshelf
metadata without calling Hardcover. For audiobooks, it compares source values
with the regional Audnexus record. The Sync Status UI discovers the region
automatically; API clients can use `audible_identifier=ASIN:region` to preview
a corrected identifier. An unavailable record can be retried.
Ebooks may use an ASIN or ISBN. See [OpenAPI](docs/openapi.yaml) for request
validation, fields, warnings, and retry guidance. Use a trusted Audiobookshelf
URL and enable authentication when exposing the API beyond localhost.

### Create an edition

`POST /api/profiles/{id}/edition-drafts/create` adds or reuses an edition for a
needs-review item from a completed or canceled run. It requires profile edit
access and a Hardcover token with `write:catalog:append` access. Sync never
creates catalogue editions automatically.

- **Import by Audible ASIN** applies to `audible_import_available` audiobooks.
  The UI discovers the region automatically and requires confirmation of the
  displayed Audnexus record. API clients submit its `audible_identifier` with
  `audnexus_confirmed: true`. The import resolves the Hardcover book and
  edition without a selected book or title/author candidate.
- **Selected-book audiobooks** keep the existing regional Audible workflow.
  When the source ASIN is absent or malformed, an ISBN can be used to insert
  an audiobook edition. Audiobook metadata is read-only.
- **Ebooks** use the selected Hardcover book and allow edition corrections.

Creation rechecks the source item, saves the verified match for later syncs,
and is unavailable during a sync or in dry run. Set `"resync": true` to update
reading progress immediately; a resync failure does not undo creation.

If an import result is uncertain or its local match could not be saved, use
`POST /api/profiles/{id}/edition-drafts/check-import` with the returned recovery
details. This checks and saves the existing import without submitting creation
again. If recovery is unavailable, inspect Hardcover before retrying.
See [OpenAPI](docs/openapi.yaml) for request and response details.

The standalone `edition create` command also supports **Import by Audible
ASIN**, with interactive confirmation or `--confirm-audnexus`. Supply an ABS
item ID to compare its metadata and save the verified match.

### Edition capability

`GET /api/profiles/{id}/edition-capability` checks whether the profile's Hardcover
token permits adding ebook editions, ISBN-based audiobook editions, or
regional Audible audiobook imports. It requires profile write access and does
not change the Hardcover catalogue. API clients receive
`audiobook_isbn` for ISBN-based audiobook insertion; it uses the same
permission check as `ebook`. The `audiobook` result covers regional Audible
imports.

Results are cached per profile and token without automatic expiry while the
app is running. View Details checks them on demand; sync startup does not
probe them. `POST /api/profiles/{id}/edition-capability/refresh` checks both
permissions again and requires profile write access. **Refresh permissions**
in View Details calls this route. Changing the token clears cached evidence.

Hardcover-side scope changes or token revocation do not clear this local
cache. After changing permissions, refresh them before relying on the displayed
result. A cached allowed result does not override Hardcover's authorization:
a revoked token can still fail an edition write. API clients can call the
refresh route above. The standalone `edition create` CLI uses a fresh client
for each invocation and does not use the server's permission cache; after
correcting a confirmed permission denial, rerun the command with the current
token. For an uncertain write result, inspect Hardcover before retrying.

A confirmed permission denial disables **Add edition**. An inconclusive check
allows an attempt, but does not guarantee success. Dry run skips the permission
check and never creates an edition. See [OpenAPI](docs/openapi.yaml) for response
fields and [capability evidence](docs/implementations/edition-capability-evidence.md)
for implementation details.

### Matching and saved editions

Sync checks a saved local match first. Otherwise, audiobook matching tries:

1. An exact regional Audible `book_mappings` entry.
2. ISBN, including its valid ISBN-10/ISBN-13 counterpart.
3. An exact audiobook `editions.asin` match for legacy Hardcover data.

A lookup error or conflicting result blocks lower-priority matching. If all
identifier searches miss for a valid ASIN (10 ASCII letters or digits), the
book becomes `needs_review` with reason `audible_import_available`. Audiobooks
without a valid ASIN may use title/author review candidates. Ebook matching
continues to try Kindle edition ASIN before ISBN.
Technical lookup failures use a stable reason summary; upstream diagnostic
details remain available in the outcome's error field and application logs.

Sync saves regional Audible matches, ebook identifier matches, and verified
ISBN matches for audiobooks without an ASIN. Audiobook ISBN matches with an
ASIN and audiobook edition-ASIN fallbacks are temporary: each processed sync
resolves them again, while progress checkpoints prevent repeat writes to an
unchanged target. Automatic audiobook ISBN matches are confirmed by repeating
only the ISBN lookup that found the match, including its ISBN-10 or ISBN-13 form.
Confirmation does not repeat Audible mapping or edition-ASIN searches; a later
sync still checks for new mappings for temporary matches. If the audiobook ISBN
match disappears during confirmation, sync reports a lookup failure and retries
on a later run instead of offering Audible import. Ebook matches retain their
existing second lookup before saving.

For unread audiobooks, `process_unread_books` enables matching and attention-list
entries. `sync_want_to_read` separately enables setting matched books to
**Want to Read**. With unread processing disabled, sync skips these books before
matching, regardless of the want-to-read setting.

### Mirror Hardcover lists to Audiobookshelf collections

Collection mirroring is off by default. It reads Hardcover and updates manual
collections in Audiobookshelf. It only adds books you already have in the
configured library. It keeps manually added members and removes only members
that the mirror added and can verify have left the source list.

- Use `sync.collections.targets` for Hardcover Want to Read. Set
  `sync.collections.newest_first` to put the most recent Hardcover additions
  first. Otherwise, sync retains the order of existing members.
- Use `sync.collections.list_sources` for lists you own. Each source needs
  `list_id`, `library_name`, and `collection_name`. Save your order in
  Hardcover. A temporary sort does not change the saved positions.
- Set `sync.collections.enabled` to mirror collections alongside progress.
  Set `sync.collections.only` to mirror collections without updating progress.
  Neither setting changes `sync_want_to_read`, which sends unread books in the
  other direction.
- Matching uses the selected edition's recording identifiers. An identifier the
  library does not hold is ignored, and the row resolves through the identifiers
  that do match; ISBN-10 and ISBN-13 are treated as the same book. When none of
  the selected edition's identifiers resolve locally, or the selected edition
  names a non-audiobook format, the row is left out instead of guessed from its
  title. The run report names each unmatched row and the reason it was left out.

In the web UI, choose a mode under **Hardcover collection sync** in the profile
form. Set the Want to Read targets and add manual lists if needed. If Hardcover
and Audiobookshelf use different ASINs for a verified recording, enter the pair
under **Verified ASIN aliases**. The profile API exposes the same settings as
`sync_collections`, `collection_only`, `collection_newest_first`,
`collection_targets`, `list_sources`, and `collection_aliases`.

Run in dry-run mode first. Open **View Details**, then **Collection Sync**, to
check the proposed changes before allowing writes. Use one writer per collection.

Deleting a profile or clearing all of its targets releases that profile's
reservations. A profile whose saved settings disable collection sync is treated
as inactive, so another profile can replace its claims. If a profile was removed
outside the app, delete its entry from `<data_dir>/collection-ownership.json` and
restart the service.

Synced and already-current books show a plain `Match method:` label:

| Label | Meaning |
| --- | --- |
| **Audible ASIN** | Regional Audible mapping, including Audible imports. |
| **Edition ASIN** | Ebook matched or added using an edition ASIN. |
| **Edition ASIN (temporary)** | Last-choice audiobook edition-ASIN fallback. |
| **ISBN** | ISBN match or edition addition, including saved matches. |
| **ISBN (temporary)** | Audiobook ISBN fallback when the source has an ASIN. |
| **Title and author** | Candidate requiring manual review. |
| **Unknown** | Original matching method is unavailable. |

Saved matches keep the same label. Edition additions use their submitted
identifier category, and Audible imports use **Audible ASIN**.

Eligible audiobook ISBN and edition-ASIN fallback rows offer **Import Audible
edition** as described above. After a verified import, the returned book,
edition, and regional Audible identifier replace the local match and old
progress checkpoints are invalidated. Historical sync outcomes and counts
remain unchanged.

Saved matches live in the CLI or profile sync state and survive restarts when
that file is kept. Use **Forget match** to request a fresh match. Normal sync
only reads the Hardcover catalogue; audiobook edition creation never writes
the ABS Audible ASIN to `editions.asin`. Dry run can reuse an existing match
but does not save or forget one. See [MIGRATION.md](MIGRATION.md) for upgrade
behavior.

A saved match is reused only while the item's source identifiers and reading
format still match. ISBN punctuation and surrounding ASIN whitespace alone do
not invalidate it. Incremental sync may skip an otherwise unchanged item
before checking identifiers, so an identifier-only change is handled the next
time that item is processed. If sync gets an error that could mean the saved
edition is gone, it checks the edition with a fresh Hardcover read and removes
the association only when the edition is confirmed absent.

Use `DELETE /api/profiles/{id}/edition-associations/{itemID}` to remove one
profile's saved match and incremental checkpoint. The next sync follows its
normal matching order and may find the same edition again if the catalogue has
not changed. The action never deletes Hardcover data. During dry run it leaves
the saved match and checkpoint in place. It returns `409` while that profile
is syncing or its state file is busy. See [OpenAPI](docs/openapi.yaml) for the
response and authorization details. Removing a match from a legacy profile
state file migrates it to the current schema; see [MIGRATION.md](MIGRATION.md)
before downgrading.

### Environment Variables (Multi-Profile)

| Variable | Description | Default |
|----------|-------------|:-------:|
| `ENCRYPTION_KEY` | Base64-encoded 32-byte encryption key (auto-generated if not set) | Auto-generated |
| `DATA_DIR` | Directory for database and encryption files | `./data` |
| `DATABASE_SYNC_RUN_REPORT_RETENTION` | Terminal run reports retained per profile | `10` |

### Security Features

- **Token Encryption**: All API tokens encrypted at rest
- **Profile Management**: Full CRUD operations for sync profiles data
- **Secure Key Management**: Auto-generated encryption keys
- **Token Redaction**: Profile API responses never return Audiobookshelf or Hardcover tokens
- **Directory Protection**: Static file serving with traversal protection

---

## Project Structure

The project follows standard Go project layout:

```
.
├── cmd/                          # Main application entry points
│   └── audiobookshelf-hardcover-sync/  # Main application
├── internal/                     # Private application code
│   ├── api/                      # Multi-user API handlers
│   │   ├── audiobookshelf/       # Audiobookshelf API client
│   │   ├── hardcover/            # Hardcover API client
│   │   └── handlers.go           # REST API endpoints
│   ├── auth/                     # Authentication system
│   │   ├── handlers.go           # Auth HTTP handlers (login/logout)
│   │   ├── local.go              # Local username/password provider
│   │   ├── middleware.go         # Auth middleware and RBAC
│   │   ├── models.go             # User, session, provider models
│   │   ├── oidc.go               # Keycloak/OIDC provider
│   │   ├── provider.go           # Auth provider interface
│   │   ├── repository.go         # Database operations
│   │   ├── service.go            # Auth service orchestration
│   │   └── session.go            # Session management
│   ├── config/                   # Configuration loading and validation
│   ├── crypto/                   # Encryption utilities
│   │   └── encryption.go         # AES-256-GCM token encryption
│   ├── database/                 # Database layer
│   │   ├── database.go           # Connection management
│   │   ├── migration.go          # Single-user to multi-user migration
│   │   ├── models.go             # User, config, sync state models
│   │   └── repository.go         # CRUD operations
│   ├── logger/                   # Structured logging
│   ├── models/                   # Data structures
│   ├── multiuser/                # Multi-user service
│   │   └── service.go            # User management and sync orchestration
│   ├── server/                   # HTTP server
│   │   └── server.go             # Routing and middleware setup
│   ├── services/                 # Business logic
│   ├── sync/                     # Sync logic
│   └── utils/                    # Utility functions
├── pkg/                          # Public libraries
│   ├── cache/                    # Caching implementation
│   ├── edition/                  # Edition creation logic
│   └── mismatch/                 # Mismatch detection
├── web/                          # Web UI assets
│   └── static/                   # Static files
│       ├── app.js                # Multi-user management JavaScript
│       ├── index.html            # Web dashboard
│       ├── login.html            # Authentication login page
│       └── styles.css            # Modern responsive styling
├── docs/                         # Documentation
│   ├── AUTHENTICATION.md        # Authentication setup guide
│   └── helm-chart-publishing.md  # Helm deployment guide
├── helm/                         # Kubernetes Helm chart
│   └── audiobookshelf-hardcover-sync/
└── test/                         # Test files
    ├── testdata/                 # Test data
    ├── unit/                     # Unit tests
    ├── integration/              # Integration tests
    └── e2e/                      # End-to-end tests
```

## Development

## Features

### 🎉 Multi-Profile Sync Support (v3.0.0+)
- **👥 Multiple Sync Profiles**: Individual Audiobookshelf and Hardcover tokens per profile
- **🌐 Web Interface**: Modern, responsive management dashboard at `http://localhost:8080`
- **🔒 Secure Storage**: AES-256-GCM encrypted token storage
- **🔄 Concurrent Syncing**: Multiple users can sync simultaneously
- **📊 Real-Time Monitoring**: Live sync status with quiet auto-refresh and automatic retry after a temporary profile-load failure
- **🔧 REST API**: Complete programmatic control via RESTful endpoints
- **⬆️ Automatic Migration**: Seamless upgrade from single-user setups

### 📚 Core Sync Features
- **Full Library Sync**: Syncs your entire Audiobookshelf library with Hardcover
- **Smart Status Management**: Automatically sets "Want to Read", "Currently Reading", and "Read" status based on progress
- **Ownership Tracking**: Marks synced books as "owned" to distinguish from wishlist items. A confirmed result is remembered with the saved match for `sync.ownership_recheck_days` (default: 30 days; `0` checks whenever ownership is reconciled); changing the Hardcover token or loading older state requires a fresh check when ownership is next reconciled
- **Active Progress Only** (optional): When `sync.active_progress_only` is enabled, reading progress is written only from recent listening sessions. Finished, unread, and stale items are reconciled for ownership without creating or changing reads. Set it in the profile, or enable it in the web UI as "Only sync active reading progress". `SYNC_ACTIVE_PROGRESS_ONLY` and the YAML value seed the single-user profile during migration; existing profiles use their stored setting. Ownership marking is independent of this setting.
- **DNF Protection** (optional): When `sync.preserve_dnf` is enabled (default), books marked "Did Not Finish" in Hardcover are skipped during sync so the marking is preserved. Set it per profile in the web UI as "Preserve Hardcover \"Did Not Finish\" status". `SYNC_PRESERVE_DNF` and the YAML value seed the single-user profile during migration; profiles without a saved value fall back to the deployment-wide `sync.preserve_dnf`.
- **Incremental Sync**: Efficient state-based syncing to only process changed books
  - Tracks sync state between runs
  - Configurable minimum change threshold
  - Checkpoints changed state after each processed book (except dry runs); each run still scans the library from the beginning
  - For books that would be newly matched, an item explicitly marked finished or computed at 100% progress without `finished_at` is excluded from Hardcover matching until a finished date is available. This fix applies to new matches and does not repair existing reads created with the old sync-time synthetic date.
  - Full sync and edition resync preserve historical finish dates and reread history. Failed date repairs retry after a restart; dry runs preview pending repairs without making changes. Hardcover's summary date may take time to refresh. Previously incorrect dates are not automatically fixed.
  - Pending repairs may overwrite manual date changes. Deleted books or reading-history entries are skipped during recovery so they do not block future syncs.

- **Smart Caching**: Intelligent caching of author/narrator lookups with cross-role discovery
- **Enhanced Progress Detection**: Uses `/api/me` endpoint for accurate finished book detection, preventing false re-read scenarios

### 🔧 Operations & Management
- **Periodic Sync**: Configurable automatic syncing (e.g., every 10 minutes or 1 hour)
- **Manual Sync**: HTTP endpoints for on-demand synchronization
- **Health Monitoring**: Built-in health check endpoint
- **Configurable Logging**: JSON or console (human-readable) output with configurable log levels

### 🛠️ Developer Tools
- **Edition Creation Tools**: Interactive tools for creating missing audiobook editions
- **ID Lookup**: Search and verify author, narrator, and publisher IDs from Hardcover database
- **Container Ready**: Multi-arch Docker images (amd64, arm64)
- **Production Ready**: Secure, minimal, and battle-tested

## Quick Start

### Prerequisites

- Go 1.26 or later
- Docker (optional, for containerized deployment)
- Audiobookshelf instance with API access
- Hardcover API token with `read:library`, `read:catalog`, `read:lists`,
  `read:me`, `write:library`, and `write:catalog:append`
  ([create a token with these scopes](https://hardcover.app/account/api/keys/new?scope=read%3Alibrary+read%3Acatalog+write%3Alibrary+read%3Alists+read%3Ame+write%3Acatalog%3Aappend)).

### Local Development

1. Clone the repository:
   ```sh
   git clone https://github.com/drallgood/audiobookshelf-hardcover-sync.git
   cd audiobookshelf-hardcover-sync
   ```

2. Install dependencies:
   ```sh
   make deps
   ```

3. Configure startup settings. Only `AUDIOBOOKSHELF_URL` is required to start.
   Pass it with `--audiobookshelf-url` or the `AUDIOBOOKSHELF_URL` environment
   variable, or copy the example config file for deployment-wide settings:

   ```bash
   cp config.example.yaml config.yaml
   ```

   Use `config.yaml` for deployment-wide settings such as the server port,
   logging, database, authentication, file paths, and rate limiting. Configure
   the Audiobookshelf and Hardcover tokens and the sync options per profile in
   the web UI, not in this file. If `config.yaml` already contains
   `audiobookshelf`/`hardcover` values on first start, they seed a "Default
   Profile" once; manage that profile in the web UI afterward. See
   [Configuration Reference](#configuration-reference) for all options.

   > **Deprecation Notice**: The `app` section in the configuration is
   > deprecated and will be removed in a future version. Use the `sync` section
   > instead; the application migrates `app.*` values to `sync.*` and logs a
   > warning when it finds them.

4. Build and run the application:
   ```sh
   make build
   ./bin/audiobookshelf-hardcover-sync
   ```

## Running with Docker

### Prerequisites

- [Docker](https://docs.docker.com/engine/install/) installed on your system
- [Docker Compose](https://docs.docker.com/compose/install/) (recommended for the main sync service)
- [Hardcover API token](#prerequisites) with all required scopes — [create one with this link](https://hardcover.app/account/api/keys/new?scope=read%3Alibrary+read%3Acatalog+write%3Alibrary+read%3Alists+read%3Ame+write%3Acatalog%3Aappend).
- (Optional) [Audiobookshelf](https://www.audiobookshelf.org/) URL and token if using the sync service


### Main Sync Service

#### Using Docker Compose (Recommended)

1. **Create a project directory** and navigate to it:
   ```bash
   mkdir -p ~/abs-hardcover-sync && cd ~/abs-hardcover-sync
   ```

2. **Create a docker-compose.yml** file:
   ```yaml
   version: '3.8'

   services:
     audiobookshelf-hardcover-sync:
       image: ghcr.io/drallgood/audiobookshelf-hardcover-sync:latest
       container_name: abs-hardcover-sync
       restart: unless-stopped
       ports:
         - "8080:8080"
       volumes:
         - ./config:/app/config # Optional: deployment-wide config.yaml
         - ./data:/app/data     # Persistent storage, database, and sync state
         - ./logs:/app/logs     # For log files (optional)
       # Environment variables override the config file. Only the Audiobookshelf
       # URL is required to start; tokens are configured per profile in the web UI.
       environment:
         - AUDIOBOOKSHELF_URL=https://your-abs-server.com
         - LOG_LEVEL=info
       healthcheck:
         test: ["CMD", "wget", "--spider", "http://localhost:8080/healthz"]
         interval: 30s
         timeout: 10s
         retries: 3
         start_period: 10s
   ```

3. **(Optional) Add deployment-wide settings to config/config.yaml**:
   ```bash
   mkdir -p config && touch config/config.yaml
   ```

   ```yaml
   # Deployment-wide settings only. Audiobookshelf/Hardcover tokens and sync
   # options are configured per profile in the web UI.
   server:
     port: "8080"

   logging:
     level: info
     format: console # json or console

   sync:
     sync_interval: 1h
     state_file: /app/data/sync_state.json
   ```

4. **Add your tokens in the web UI**: open `http://localhost:8080` and create a
   profile with the Audiobookshelf and Hardcover tokens. On first start, if
   `config.yaml` exists, a "Default Profile" is created from its effective
   configuration; otherwise create the first profile in the UI.

5. **Create data directories**:
   ```bash
   mkdir -p data logs
   ```

6. **Start the service**:
   ```bash
   docker compose up -d
   ```

7. **View logs**:
   ```bash
   # Follow logs
   docker compose logs -f
   
   # View recent logs (last 100 lines)
   docker compose logs --tail=100
   
   # View logs for a specific time period
   docker compose logs --since 1h
   ```

8. **Common management commands**:
   ```bash
   # Stop the service
   docker compose down
   
   # Restart the service
   docker compose restart
   
   # Update to the latest version
   docker compose pull
   docker compose up -d --force-recreate
   ```

#### Using Helm (Kubernetes)

For Kubernetes deployments, use the official Helm chart:

1. **Add the Helm repository**:
   ```bash
# Stable releases (from main)
helm repo add audiobookshelf-hardcover-sync \
  https://drallgood.github.io/audiobookshelf-hardcover-sync/stable

# Dev channel (from develop)
helm repo add audiobookshelf-hardcover-sync-dev \
  https://drallgood.github.io/audiobookshelf-hardcover-sync/dev
helm repo update
```

2. **Create a values file** with your configuration:
   ```yaml
   # my-values.yaml
   secrets:
     audiobookshelf:
       url: "https://your-audiobookshelf-instance.com"
       token: "your-audiobookshelf-token"
     hardcover:
       token: "your-hardcover-token"
   
   # Optional: Enable persistence
   persistence:
     enabled: true
     size: 2Gi
   
   # Optional: Configure resources
   resources:
     limits:
       cpu: 500m
       memory: 512Mi
     requests:
       cpu: 100m
       memory: 128Mi
   ```

3. **Install the chart (stable)**:
   ```bash
helm install my-sync audiobookshelf-hardcover-sync/audiobookshelf-hardcover-sync -f my-values.yaml
```

3b. **Install the chart (dev)**:

```bash
helm install my-sync-dev audiobookshelf-hardcover-sync-dev/audiobookshelf-hardcover-sync -f my-values.yaml
```

4. **Check the deployment**:
   ```bash
   kubectl get pods -l app.kubernetes.io/name=audiobookshelf-hardcover-sync
   kubectl logs -l app.kubernetes.io/name=audiobookshelf-hardcover-sync -f
   ```

5. **Upgrade the deployment**:
   ```bash
   helm upgrade my-sync audiobookshelf-hardcover-sync/audiobookshelf-hardcover-sync -f my-values.yaml
   ```

For detailed Helm chart configuration options, see the [Helm Chart Documentation](docs/helm-chart-publishing.md).

## Authentication

Version 3.0.0 introduces optional authentication support for securing the web UI and API endpoints.

### Quick Start

To enable authentication with a default admin user:

```bash
# Enable authentication
export AUTH_ENABLED=true

# Set session secret (required)
export AUTH_SESSION_SECRET="your-secure-random-secret-key-here"

# Optional: Configure default admin user
export AUTH_DEFAULT_ADMIN_USERNAME="admin"
export AUTH_DEFAULT_ADMIN_EMAIL="admin@localhost"
export AUTH_DEFAULT_ADMIN_PASSWORD="changeme"
```

After enabling authentication:
1. Access the web UI at `http://localhost:8080`
2. Login with the default admin credentials
3. **Important**: Change the default password immediately (see below)

### Changing the admin password

There is no password editor in the web UI yet. The default admin account is
reconciled from configuration on every startup: set
`AUTH_DEFAULT_ADMIN_PASSWORD` (or `authentication.default_admin.password` in
`config.yaml`) to the new value and restart the service. On startup the app
updates the existing admin user's password hash to match the configured value.

Running the binary directly:

```bash
export AUTH_DEFAULT_ADMIN_PASSWORD="a-strong-new-password"
# then restart the service
```

Docker Compose: the variable must reach the container, and `docker compose
restart` reuses the existing container environment, so add it to the service and
recreate the container:

```yaml
services:
  audiobookshelf-hardcover-sync:
    environment:
      - AUTH_DEFAULT_ADMIN_PASSWORD=a-strong-new-password
```

```bash
docker compose up -d   # recreates the container with the new environment
```

You can also place the value in an `env_file` and run `docker compose up -d`.

If no password is configured, it falls back to `admin`; keep the value set (or
sourced from a secret) so the login stays consistent across restarts. Changing
`AUTH_DEFAULT_ADMIN_USERNAME` updates that username's admin account and leaves
the previous one in place.

### Authentication Providers

#### Local Authentication
- Username/password with bcrypt hashing
- Secure session management
- Role-based access control

#### Keycloak/OIDC Integration
- OpenID Connect support
- Automatic user provisioning
- Role mapping from JWT claims

```bash
# Keycloak configuration
export KEYCLOAK_ISSUER="https://your-keycloak.example.com/realms/your-realm"
export KEYCLOAK_CLIENT_ID="audiobookshelf-hardcover-sync"
export KEYCLOAK_CLIENT_SECRET="your-client-secret"
export KEYCLOAK_REDIRECT_URI="https://your-app.example.com/auth/callback/oidc"
```

### User Roles

- **Admin**: Full access, user management, system configuration
- **User**: Sync functionality and read/write access to owned profiles
- **Viewer**: Read-only access to owned profiles

When authentication is enabled, profiles created before ownership was recorded
remain active and continue to run scheduled syncs. Administrators can still
manage them, but regular users and viewers cannot see or use them. To give a
regular user control of one, create a new profile while signed in as that user,
then have an administrator remove the old profile to prevent duplicate syncs.

### Security Features

- HTTP-only secure cookies
- CSRF protection
- Session expiration and cleanup
- Password strength validation
- Token encryption at rest

For detailed authentication setup and configuration, see the [Authentication Guide](docs/AUTHENTICATION.md).

### Configuration Reference

#### Configuration File

The web UI is the primary place to configure sync. `config.yaml` is optional and
holds **deployment-wide settings** plus, on first start only, values that seed
the default profile.

Deployment-wide settings, applied on every start:

```yaml
# Server configuration
server:
  port: "8080"
  shutdown_timeout: "10s"  # Graceful shutdown timeout

# Rate limiting configuration
rate_limit:
  rate: "2s"            # Minimum time between requests (30 requests per minute)
  max_concurrent: 1     # Maximum number of concurrent requests

# Logging configuration
logging:
  level: "info"     # debug, info, warn, error, fatal, panic
  format: "console" # json or console

# Audiobookshelf configuration (deployment-wide networking)
audiobookshelf:
  url: "https://your-audiobookshelf-instance.com"  # required at startup
  network_trust: "allow_private"  # allow_private or public_only

# Hardcover configuration
hardcover:
  # Base URL for the Hardcover GraphQL API. Defaults to the official endpoint
  # https://api.hardcover.app/v1/graphql. Can also be set via HARDCOVER_BASE_URL.
  base_url: ""

# Global scheduler interval and deployment-wide sync behavior
sync:
  sync_interval: "1h"
  # Deployment-wide fallback for Hardcover "Did Not Finish" preservation. Set it
  # per profile in the web UI; profiles with no saved value fall back to this.
  preserve_dnf: true

# Database configuration
database:
  # Database type: sqlite, postgresql, mysql, mariadb
  type: "sqlite"

  # SQLite configuration (default)
  path: ""  # Uses default path if empty: ./data/database.db

  # Connection pool settings
  connection_pool:
    max_open_conns: 25      # Maximum number of open connections
    max_idle_conns: 5       # Maximum number of idle connections
    conn_max_lifetime: 60   # Connection lifetime in minutes

# Authentication Configuration
authentication:
  enabled: false

  # Session configuration
  session:
    secret: ""  # Auto-generated if empty
    cookie_name: "audiobookshelf-sync-session"
    max_age: 86400  # Session max age in seconds (24 hours)
    secure: false   # Set to true for HTTPS
    http_only: true
    same_site: "Lax"

  # Default admin user (reconciled on startup if auth is enabled)
  default_admin:
    username: "admin"
    email: "admin@localhost"
    password: ""  # Set via AUTH_DEFAULT_ADMIN_PASSWORD

  # Keycloak/OIDC authentication (optional)
  keycloak:
    enabled: false
    issuer: ""
    client_id: ""
    client_secret: ""  # Set via environment variable
    redirect_uri: "http://localhost:8080/auth/callback"
    scopes: "openid profile email"
    role_claim: "realm_access.roles"

# Paths configuration
paths:
  data_dir: "./data"      # Base directory for application data
  cache_dir: "./cache"    # Directory for cache files
  mismatch_output_dir: "./mismatches"  # Directory for mismatch reports
```

Per-profile settings live in the database and are managed in the web UI. In
`config.yaml` they share the same `sync:` section as `sync_interval` above; the
values shown here are read **only while the default profile is created on first
start**. Change them in the web UI afterward. Only include the keys you want to
set: an omitted key keeps its documented default, while an explicit `false`
still disables a setting that defaults to `true`.

```yaml
audiobookshelf:
  token: "your-audiobookshelf-token"  # seeds the default profile once

hardcover:
  token: "your-hardcover-token"       # seeds the default profile once

sync:
  incremental: true
  state_file: "./data/sync_state.json"
  min_change_threshold: 60  # seconds
  minimum_progress: 0.01    # Audiobooks with positive progress below this skip
                            # Hardcover requests; zero-progress books may still
                            # match when process_unread_books is enabled
  sync_want_to_read: true
  process_unread_books: true
  sync_owned: true
  active_progress_only: false  # Sync progress only from recent listening
                               # sessions; ownership is unaffected
  ownership_recheck_days: 30   # Reuse ownership confirmations for this many
                               # days; 0 checks every time ownership is processed
  include_ebooks: false
  dry_run: false
  test_book_filter: ""
  test_book_limit: 0
  libraries:
    include: []  # Only sync these libraries (empty = all)
    exclude: []  # Exclude these libraries (empty = none)
  collections:
    enabled: false
    only: false
    newest_first: false
    targets: []
    list_sources: []
    aliases: {}
```

> **Deprecation Notice**: The `app` section is deprecated and will be removed in
> a future version; use the `sync` section instead. The application migrates
> `app.*` values to `sync.*` and logs a warning when it finds them.

`audiobookshelf.network_trust` is a deployment-wide setting; profile owners
cannot change it. `allow_private` is the default and permits self-hosted
Audiobookshelf addresses, including LAN, loopback, shared overlay, and IPv6
unique-local addresses, over HTTP or HTTPS.
`public_only` permits public addresses over HTTPS and is intended for
deployments where profile owners are less trusted. Set it with
`AUDIOBOOKSHELF_NETWORK_TRUST` or the YAML value above. Unsupported values are
configuration errors. The base URL must be absolute HTTP or HTTPS; connection
and redirect destinations are checked against the selected mode. Hosts with
both allowed and disallowed DNS addresses are rejected entirely. Requests
connect directly and do not use `HTTP_PROXY`, `HTTPS_PROXY`, or
`NO_PROXY`, since proxy-side DNS resolution would bypass these checks.

#### Environment Variables

**Multi-User Mode (v3.0.0+)** - Recommended:

| Variable | Description | Default | Example |
|----------|-------------|:-------:|---------|
| `ENCRYPTION_KEY` | Base64-encoded 32-byte encryption key | Auto-generated | `base64-encoded-key` |
| `DATA_DIR` | Directory for database and encryption files | `./data` | `/app/data` |
| `LOG_LEVEL` | Logging level | `info` | `debug`, `warn`, `error` |
| `LOG_FORMAT` | Log output format | `json` | `json`, `console` |
| `HARDCOVER_BASE_URL` | Hardcover GraphQL API base URL | `https://api.hardcover.app/v1/graphql` | `https://api.hardcover.app/v1/graphql` |
| `AUDIOBOOKSHELF_NETWORK_TRUST` | Audiobookshelf destination policy (`allow_private` or `public_only`) | `allow_private` | `public_only` |
| `RATE_LIMIT_RATE` | Minimum time between Hardcover API requests | unset | `2s` (30 rpm) |
| `RATE_LIMIT_MAX_CONCURRENT` | Max concurrent requests | unset | `1` |

### Configuration

The application always runs the multi-user web UI. At startup it requires only
`AUDIOBOOKSHELF_URL`; Audiobookshelf and Hardcover tokens are configured per
profile in the web UI, or carried into the default profile from an existing
`config.yaml` by the automatic migration.

> Note: The Hardcover client is created with a unified configuration (NewClientWithConfig), honoring `hardcover.base_url` and `rate_limit.*` settings.

#### Automatic Sync Schedule

The global `sync.sync_interval` setting controls how often all profiles sync
(default: `1h`). Set it in `config.yaml`, with the `SYNC_SYNC_INTERVAL`
environment variable, or with the `--sync-interval` flag, then restart the
service. `SYNC_INTERVAL` remains a legacy alias; a valid `SYNC_SYNC_INTERVAL`
value takes precedence. Profiles cannot have separate schedules, and any
previously saved profile interval is ignored.

When automatic syncing is enabled, the service attempts an initial sync for
each profile about five seconds after startup, without waiting for the regular
interval. With `--server-only`, neither startup nor periodic syncs run.

For profiles that sync reading progress, both startup and periodic syncs use
each profile's **Enable Incremental Sync** setting. Turn it off to run a full
progress sync; there is no separate schedule for occasional full syncs
alongside incremental runs.

#### Environment Variables
- `AUDIOBOOKSHELF_URL`: Audiobookshelf server URL (required)
- `AUDIOBOOKSHELF_NETWORK_TRUST`: Deployment-wide ABS destination policy
  (`allow_private` by default or `public_only`)
- `AUDIOBOOKSHELF_AUDNEXUS_REGION`: Legacy Audnexus setting; used as the default region for sync, edition drafts, and edition creation when a profile has no `sync_config.audnexus_region`.
- `AUDIOBOOKSHELF_TOKEN`: Audiobookshelf API token, used to seed the default profile during migration (optional)
- `HARDCOVER_TOKEN`: Hardcover API token, used to seed the default profile during migration (optional)

The `ENABLE_WEB_UI` environment variable and `server.enable_web_ui` config key were removed and are ignored if present.

#### Config File
```yaml
server:
  port: 8080
  shutdown_timeout: 30s

audiobookshelf:
  url: "https://audiobookshelf.example.com"
  token: "your-audiobookshelf-token"   # optional: seeds the default profile on first start

hardcover:
  token: "your-hardcover-token"         # optional: seeds the default profile on first start
```

| Variable | Description | Maps to config | Notes |
|----------|-------------|----------------|-------|
| `CONFIG_PATH` | Path to config file | - | `./config.yaml` |
| `AUDIOBOOKSHELF_URL` | URL of your AudiobookShelf instance | `audiobookshelf.url` | Required |
| `AUDIOBOOKSHELF_TOKEN` | AudiobookShelf API token | `audiobookshelf.token` | Seeds the default profile during migration |
| `AUDIOBOOKSHELF_AUDNEXUS_REGION` | Legacy Audnexus setting | `audiobookshelf.audnexus_region` | Fallback region for sync, edition drafts, and edition creation when a profile has no `sync_config.audnexus_region`; carried into the default profile during migration. |
| `HARDCOVER_TOKEN` | Hardcover API token | `hardcover.token` | Seeds the default profile during migration |
| `HARDCOVER_BASE_URL` | Hardcover API base URL | `hardcover.base_url` | Override default endpoint |
| `RATE_LIMIT_RATE` | Min time between requests | `rate_limit.rate` | e.g. `2s` (30 rpm) |
| `RATE_LIMIT_MAX_CONCURRENT` | Max concurrent requests | `rate_limit.max_concurrent` | e.g. `1` |
| `SYNC_SYNC_INTERVAL` | Time between automatic syncs | `sync.sync_interval` | Global scheduler interval |
| `SYNC_INTERVAL` | Time between automatic syncs | `sync.sync_interval` | Legacy alias |
| `SYNC_OWNERSHIP_RECHECK_DAYS` | Days to reuse ownership confirmations (default: 30; 0 disables reuse) | `sync.ownership_recheck_days` | Seeds the default profile during migration; set per profile in the web UI |
| `SYNC_ACTIVE_PROGRESS_ONLY` | Seed active-progress-only for the default profile during migration | `sync.active_progress_only` | Existing profiles use their saved profile value; set it in the web UI |
| `SYNC_PRESERVE_DNF` | Preserve Hardcover "Did Not Finish" markings (default: true) | `sync.preserve_dnf` | Seeds the default profile during migration; profiles with no saved value fall back to this; set it per profile in the web UI |
| `SYNC_INCLUDE_EBOOKS` | Include ebook-only Audiobookshelf items | `sync.include_ebooks` | Seeds the default profile during migration |
| `SYNC_LIBRARIES_INCLUDE` | Comma-separated list of libraries to include | `sync.libraries.include` | Seeds the default profile during migration |
| `SYNC_LIBRARIES_EXCLUDE` | Comma-separated list of libraries to exclude | `sync.libraries.exclude` | Seeds the default profile during migration |

> **💡 Tip**: Set `sync_config.audnexus_region` on each profile for sync, draft, and create lookups. When a profile has no region preference, these fall back to the legacy `audiobookshelf.audnexus_region` setting, which is also carried into the default profile during migration.

The profile region preference chooses the first marketplace to check, not the ASIN's
assumed origin. Profile configuration updates preserve omitted settings;
explicit `false` updates a boolean, and an empty `audnexus_region` clears the
preference.

#### Volume Mounts

| Container Path | Recommended Host Path | Description |
|----------------|----------------------|-------------|
| `/app/config` | `./config` | Configuration files |
| `/app/data` | `./data` | Persistent data (cache, database, sync state) |
| `/app/logs` | `./logs` | Application logs |
| `/tmp` | - | Temporary file storage |

#### Health Check Endpoints

| Endpoint | Method | Description |
|----------|--------|-------------|
| `/healthz` | GET | Basic health status |
| `/ready` | GET | Service readiness |
| `/metrics` | GET | Prometheus metrics |

## Library Filtering

The sync service supports filtering which AudioBookShelf libraries to sync. This is useful when you have multiple libraries (e.g., Audiobooks, Podcasts, Magazines) but only want to sync specific ones to Hardcover.

### Configuration Examples

#### Include Only Specific Libraries
Sync only "Audiobooks" and "Fiction" libraries:

```yaml
sync:
  libraries:
    include: ["Audiobooks", "Fiction"]
```

#### Exclude Specific Libraries
Sync all libraries except "Magazines" and "Podcasts":

```yaml
sync:
  libraries:
    exclude: ["Magazines", "Podcasts"]
```

#### Using Library IDs
You can also use library IDs instead of names:

```yaml
sync:
  libraries:
    include: ["lib_abc123", "lib_def456"]
```

### Environment Variable Examples

#### Include Only Audiobooks
```bash
SYNC_LIBRARIES_INCLUDE="Audiobooks"
```

#### Exclude Multiple Libraries
```bash
SYNC_LIBRARIES_EXCLUDE="Magazines,Podcasts,Children's Books"
```

### Important Notes

- **Include takes precedence**: If both `include` and `exclude` are specified, only the `include` list is used
- **Case-insensitive matching**: Library names are matched case-insensitively
- **ID matching**: You can use either library names or library IDs
- **Comma-separated**: When using environment variables, separate multiple libraries with commas
- **Default behavior**: If no filtering is configured, all libraries are synced

### Finding Your Library Names

To find your library names, check your AudioBookShelf web interface or look at the sync logs when filtering is disabled. The service will log all discovered libraries at the start of each sync.

## Recent Updates & Migration

The service is multi-profile and web-UI-first. The web UI is always enabled and
is the primary configuration surface: per-profile tokens and sync options live
in the database, while `config.yaml` and environment variables supply
deployment-wide settings and seed the default profile on first start.

### v5.0.0
- **Multi-profile web UI is the only mode**: headless/single-user mode and the
  `--once` flag were removed; startup requires only `AUDIOBOOKSHELF_URL`.
- **`config.yaml` is no longer the primary configuration**: it holds
  deployment-wide settings and, on first start, the values that seed the default
  profile. Per-profile settings come from the web UI.
- **New per-profile features**: Hardcover collection mirroring and
  active-progress-only sync.

See the [CHANGELOG.md](CHANGELOG.md) for complete details and the [MIGRATION.md](MIGRATION.md) guide for upgrading from previous versions.

### Migration Notes
- **To v5.0.0 and later**: `config.yaml` and environment variables no longer
  drive per-profile sync settings. An existing `config.yaml` is migrated into a
  default profile on first start; environment-only setups must create a profile
  in the web UI. See [MIGRATION.md](MIGRATION.md).
- **Reverse Proxy Users**: The web UI is always reachable. Secure it with
  `authentication.enabled` or restrict network access before exposing the port.

## Command Line Tools

The project includes several utility tools to help with specific tasks:

### Edition Tool

The `edition` command supports adding an edition to a selected Hardcover book
and **Import by Audible ASIN**, which imports without selecting a Hardcover
book first. Ebooks are inserted as ebook editions on the selected book. It can
also save the match for an Audiobookshelf item so the next sync uses the new
edition.

```bash
# Build the tool
make build-tools

# Create an edition from a mismatch export or JSON file
./bin/edition --config ./config.yaml create --input edition.json

# Also save the match for this Audiobookshelf item in sync.state_file
./bin/edition --config ./config.yaml create --input edition.json --abs-item-id li_123
```

See [cmd/edition/README.md](cmd/edition/README.md) for input fields, regions,
state files, and results.

### Image Tool

Cover upload is currently unsupported and disabled. `image-tool` reports this
explicitly and does not upload or attach cover images.

### Hardcover Lookup

The `hardcover-lookup` tool helps you search and verify author, narrator, and publisher information in Hardcover.

```bash
# Look up an author
./bin/hardcover-lookup author "Stephen King"

# Look up a narrator with JSON output
./bin/hardcover-lookup narrator "Neil Gaiman" --json

# Look up a publisher with custom results limit
./bin/hardcover-lookup publisher "Penguin Random House" --limit 10

# Get help for a specific command
./bin/hardcover-lookup help author
```

## Troubleshooting

### Common Issues

#### Configuration Issues
If you're experiencing issues with configuration:

1. **Check the startup URL and config path**
   ```sh
   # Audiobookshelf URL is required at startup (env, flag, or config file)
   AUDIOBOOKSHELF_URL=https://your-abs-server.com

   # Optional: point at a deployment-wide config file
   CONFIG_PATH=/app/config/config.yaml
   ```

2. **Remember where settings live**: tokens and sync options are per profile in
   the web UI, not in `config.yaml`. Only deployment-wide settings are read from
   the file or environment on startup.

3. **Enable Debug Mode**
   ```yaml
   logging:
     level: debug
     format: console  # json or console
   ```

4. **API Endpoint Access**
   Ensure your AudiobookShelf token has the necessary permissions.

#### Progress Not Syncing
- Check the profile's `minimum_progress` setting (default: 0.01 = 1%)
- Verify incremental sync is working properly
- Enable debug logging to see detailed progress calculations

### Getting Help
For additional support:
- 📋 Check [existing issues](https://github.com/drallgood/audiobookshelf-hardcover-sync/issues)
- 📖 Review the [MIGRATION.md](MIGRATION.md) documentation
- 🐛 Create a new issue with debug logs if problems persist

### "Manual verification required" / "Edition not matched"

If sync reports:
- `Edition not matched, create or link Hardcover edition`
- `Manual verification required`

it means the app could not confidently match your AudiobookShelf item to a specific Hardcover audiobook edition.

For ebooks, sync checks the ISBN recorded in Audiobookshelf and, when its
checksum permits conversion, the corresponding ISBN-10 or ISBN-13 form. It
matches only ebook editions. For audiobooks, a valid 10-character source ASIN
is authoritative and ISBN is not tried if the ASIN lookup fails. If the source
ASIN is missing or malformed, sync can search by ISBN. When title/author search
finds the book, use **Add edition** in View Details to resolve it; with no valid
source ASIN, an available ISBN can create an audiobook edition.

The web UI does not include a one-click "link edition" action. API clients can
request a read-only draft for an Audiobookshelf item using the profile-scoped
edition-draft endpoint listed above.

Use this workflow:

1. **Find the mismatch details**
  - Open the sync summary in the web UI and inspect the mismatch entries.
  - Optionally review JSON mismatch files in your configured `paths.mismatch_output_dir` (default: `./mismatches`). Multi-profile runs use an encoded profile-specific subdirectory beneath it.

2. **Identify why matching failed**
  - Missing or incorrect identifiers in AudiobookShelf (ASIN/ISBN)
  - Book exists in Hardcover, but the audiobook edition does not
  - Book itself does not exist in Hardcover
  - Invalid/expired Hardcover token (least common)

3. **Resolve based on cause**
  - **Missing ASIN/ISBN in AudiobookShelf**: Add/correct identifiers, then re-run sync.
  - **Book exists, edition missing in Hardcover**:
    - Create the edition manually on Hardcover, or
    - Use the `edition` command with the generated mismatch JSON.
  - **Book missing in Hardcover**: Create the book and audiobook edition in Hardcover, then re-run sync.
  - **Token issue**: Generate a new Hardcover token and update configuration.

4. **Re-run sync and verify**
  - Re-run sync after your metadata or Hardcover updates.
  - The mismatch warning should disappear once the correct edition can be matched.

#### Using `edition` for faster fixes

```bash
# Build tools
make build-tools

# Preview without changing Hardcover
./bin/edition --config ./config.yaml --dry-run create --input path/to/mismatch.json

# Create the edition and save the match for the next sync
./bin/edition --config ./config.yaml create --input path/to/mismatch.json
```

Mismatch exports include `abs_item_id`, so the second command saves the match
in `sync.state_file`. For a web-service profile, pass that profile's state file
with `--state-file`. Without an item ID, no match is saved, and an audiobook
import that reused an existing edition may still need review after the next
sync.
If a submitted ASIN or ISBN differs from the ABS item, the
command requires `--confirm-identifier-correction` before creating and saving
the match. Check the ABS item and Hardcover book before confirming.

Tip: Always review JSON data before creating editions to avoid linking to the wrong book/edition.

## Contributing

We welcome contributions! Please see our [contributing guidelines](CONTRIBUTING.md) for details.

**Areas for contribution:**
- 🧪 Test coverage improvements
- 📖 Documentation enhancements  
- 🐛 Bug fixes and performance improvements
- ✨ New features and integrations

## Support & Community

- 📋 **Issues**: [GitHub Issues](https://github.com/drallgood/audiobookshelf-hardcover-sync/issues)
- 🔒 **Security**: See [SECURITY.md](SECURITY.md) for vulnerability reporting
- 📜 **License**: [Apache 2.0](LICENSE)

---

**⭐ If this project helps you, please consider giving it a star on GitHub!**
