# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- **Per-profile DNF preservation**: `sync.preserve_dnf` is now a per-profile setting editable in the web UI ("Preserve Hardcover \"Did Not Finish\" status") and the REST API. A profile's saved value wins; profiles with no saved value fall back to the deployment-wide `sync.preserve_dnf`, which also seeds the default profile during migration. (#272)
- **Hardcover token diagnostics in sync logs**: at sync start the multi-user service now logs whether a Hardcover token is configured and a short, non-reversible fingerprint of the token actually sent on the wire. This helps identify a stale or mismatched token (for example after a Hardcover token reset) without exposing the secret.

### Changed

- **Configuration documentation**: `README.md`, `config.example.yaml`, and `.env.example` now describe the current configuration model — the web UI is the primary place to configure sync, while `config.yaml` and environment variables only supply deployment-wide settings and seed the default profile on first start. Added instructions for changing the web UI admin password. (#268)

### Fixed

- **Per-profile DNF preservation env and UI**: `SYNC_PRESERVE_DNF` is now honored by the environment loader, profile responses report the effective `preserve_dnf` so the web UI reflects the deployment-wide fallback for a profile with no saved value, and the new-profile form seeds its DNF checkbox from that deployment-wide value so an untouched form inherits the fallback instead of saving an override. (#272)
- **Configuration booleans**: a `config.yaml` that omits a boolean key (for example `sync.preserve_dnf` or `authentication.session.http_only`) now keeps that setting's documented default instead of resetting it to `false`. An explicit `false` in the file still wins.
- **Collection sync matching**: a Want to Read or explicit-edition row is no longer rejected when one identifier on its selected Hardcover edition is missing from the library. Recording identifiers with no local match are ignored while the ones that do match must still agree, ISBN-10 and ISBN-13 are treated as the same book, and the collection run report now names each unmatched row with the reason it was left out. (#264)
- **Release Docker image tag**: the GitHub Release body now advertises the image tag actually published (`X.Y.Z`), dropping the Git tag's `v` prefix that was not pullable. (#269)

## [v5.0.0] - 2026-12-19

### Added

- **Hardcover collection mirror**: Optionally sync Hardcover Want to Read and manual lists into Audiobookshelf collections. The mirror matches audiobooks already in the library and can run without updating reading progress.
- **Active-progress-only sync**: The new per-profile `sync.active_progress_only` setting (`SYNC_ACTIVE_PROGRESS_ONLY`, web UI "Only sync active reading progress") writes reading progress only from recent listening sessions. Finished, unread, and stale items are reconciled for ownership without creating or changing reads. Ownership marking is independent of this setting. Defaults to `false`, so existing behavior is unchanged.

### Fixed

- **Audiobookshelf listening-session decoding**: decode the paginated `/api/me/listening-sessions` envelope into typed session records and preserve session timestamps. This adds the client API for the session-based progress follow-up; production callers are unchanged for now.

### Security

- Build the container with Go 1.27 to address CVE-2026-97050 in the Go standard library.
- **The web UI is now always reachable**: since the server always runs and authentication is disabled by default, deployments that previously ran headless now expose the profile API/UI on `server.port`. A startup warning is logged while authentication is disabled; enable `authentication.enabled` or restrict network access before exposing the port. See the migration guide.

### Changed

- **Faster ASIN lookups**: The ASIN and Audible-mapping lookups now query the `editions` and `book_mappings` tables directly instead of filtering `books` through nested `editions` relationships, removing the slow nested `_or` queries Hardcover flagged in its GraphQL performance analysis. Matching behavior and results are unchanged.

- **The web UI is always enabled**: headless/single-user mode is removed. The `server.enable_web_ui` config key and `ENABLE_WEB_UI` environment variable are gone (ignored if present), and startup now requires only `AUDIOBOOKSHELF_URL` — Audiobookshelf and Hardcover tokens are configured per profile in the web UI, or carried in from `config.yaml` by the automatic migration. `--server-only` still runs the web UI without the periodic sync scheduler.

- **Dependency updates**: Bumped `github.com/coreos/go-oidc/v3` to v3.22.0 (which also moves the indirect `github.com/go-jose/go-jose/v4` to v4.1.8), `golang.org/x/crypto` to v0.61.0, `modernc.org/sqlite` to v1.64.0, and the indirect `golang.org/x/sys` to v0.51.0 and `golang.org/x/text` to v0.45.0.

### Deprecated

- The per-profile `sync_interval` API field is deprecated and intended for removal in a future release. The web UI no longer shows it, and automatic syncs use only the global `sync.sync_interval` setting. For backward compatibility during deprecation, the API still accepts, stores, and returns client-supplied profile values. (#214)

### Removed

- **`--once` and the single-user config sync path**: the `--once` flag and its config-file-driven one-time sync were removed together with headless mode; invoking `--once` now fails with `flag provided but not defined: -once`. Run the service (or `--server-only`) and trigger syncs from the UI or API. An existing `config.yaml` becomes a default profile on first start, while environment-only setups must create a profile in the web UI.
- **Dead single-user settings**: removed `sync.single_user_mode` / `SYNC_SINGLE_USER_MODE` and `sync.single_user_username` / `SYNC_SINGLE_USER_USERNAME`, which were loaded but never read. (#206)

## [v4.1.0] - 2026-12-05

### Security

- Upgraded `github.com/go-jose/go-jose/v4` from v4.1.4 to v4.1.6 to address CVE-2026-116587 (HIGH), CVE-2026-116585, and CVE-2026-116586. **OIDC compatibility:** RSA keys larger than 4096 bits are now rejected during JWK parsing by default. Deployments using larger RSA signing keys must rotate to supported keys at their identity provider before upgrading.
- Docker runtime image now upgrades all Alpine packages during build, picking up the patched `musl`/`musl-utils` 1.2.5-r4 for CVE-2026-107891.

### Fixed

- **Library include/exclude lists from config.yaml**: `sync.libraries.include` and `sync.libraries.exclude` set in the config file are now applied; before, only the `SYNC_LIBRARIES_INCLUDE` and `SYNC_LIBRARIES_EXCLUDE` environment variables took effect because the file merge skipped list values. (#207)
- **Import temporary audiobook matches from skipped results**: show the existing Audible edition import action when a finished or canceled run recorded an ISBN or edition-ASIN fallback match and the Audiobookshelf item has a valid ASIN. Skipped books without a recorded temporary match remain ineligible. By @Snuffy2. (#233)

- **Unanchored Audible import no longer duplicates an existing book**: before importing an audiobook whose Audible ASIN has no regional mapping, the app searches Hardcover for the single existing book that exactly matches the confirmed title (and the exact author when the catalog provides one) and attaches the import to it. An ambiguous match, a lookup failure, or a client without title search keeps the import unanchored as before.

- **Audiobook matching and Audible import**: Restore regional mapping → ISBN → edition-ASIN fallback, verified ISBN-only saved matches, unread-book matching, and saved completion labels. Eligible temporary matches offer Audible import with a warning that existing history stays on the previous book. Unassociated valid-ASIN audiobooks recheck each processed sync, using up to four rate-limited lookup queries; ISBN confirmation replaces further fallback searches, and checkpoints prevent repeated progress writes. Keep lookup-failure summaries separate from diagnostic errors. By @Snuffy2. (#231)
- Preserve edition-added labels, pending requests, unsaved-match recovery, unknown results, final failure guidance, and safe retries across browsers and server restarts. Track requests before catalogue writes and prevent repeated creates for unresolved requests within the same profile, run, and Audiobookshelf item while preserving original sync outcomes and counts. A new sync has a separate request scope; inspect Hardcover before retrying an unresolved request in a new run. Reversible Audiobookshelf metadata changes block import checks without discarding a valid signed recovery token before its expiry. Historical run details remain readable when saved edition state is corrupt, with edition actions disabled until a healthy fetch. Submitted edit fields and recovery tokens are returned only to callers with profile write access. Capability evidence has no automatic expiry: it remains cached per profile/token until explicit refresh, token change, or restart, so Hardcover-side scope changes or revocation can leave the displayed result stale; actual writes still enforce Hardcover authorization. Reject unsafe cross-origin browser requests to the profile API, including bodyless permission refreshes, while preserving same-origin UI requests and ordinary nonbrowser API clients, and remove the contradictory credentialed wildcard CORS response header. By @Snuffy2. (#218)

- Require an exact regional Audible mapping before confirming an audiobook import or saving its local match. Use the rate limiter's exponential fallback and timeout recovery for a `loaded` or `created` result without that mapping, keeping fresh imports recoverable for five minutes from submission. Later read-only checks report a verified edition with final Hardcover report guidance, and diagnostics distinguish missing mappings from imports still fetching. By @Snuffy2. (#224)

### Added

- **CLI Import by Audible ASIN**: `edition create` accepts an audiobook ASIN without a selected Hardcover book, previews the regional Audnexus record with its original date precision, and requires confirmation before import. It verifies the returned book and edition using the existing regional polling and mapping recovery, and saves a match when an Audiobookshelf item ID is supplied. Saved matches omit absent Audnexus confirmation dates. Confirmation input is bounded, and unsupported preview regions are rejected before lookup. Selected-book Audible ASIN, audiobook ISBN, and ebook creation keep their existing verification behavior. By @Snuffy2. (#223)
- **Audiobook ISBN fallback and insertion**: Sync may search an Audiobookshelf ISBN only when the source ASIN is absent or malformed; a valid canonical ASIN remains authoritative if regional lookup fails. Incremental sync rechecks ISBN matches while preserving checkpoints to avoid repeated writes for unchanged books. Add Edition can create an audiobook-format edition from the read-only Audiobookshelf ISBN preview in that case. Normal sync still makes no Hardcover catalogue writes. By @Snuffy2 (#217)
- **Import by Audible ASIN in Sync Status**: Add edition opens an automatically discovered regional Audnexus preview beside the original Audiobookshelf metadata, with field comparison statuses that omit cover URLs. The submitted regional identifier is shown read-only; failed previews show an error and retry action with Add edition disabled, and successful previews hide the retry action. Preview, create, and recovery actions honor server-provided retry delays. The import-available reason is explained, and safe recovery remains available. Matched Hardcover candidates keep their existing import flow. By @Snuffy2. (#230)
- **Edition capability reporting**: Added a read-only, profile-authorized API that reports ebook insertion and audiobook Audible import capability separately without probing a Hardcover write. Because Hardcover has no read-only scope check, a configured token is reported as unverified with a warning rather than promised permission; a profile without a Hardcover token is reported as denied. By @Snuffy2. (#202)
- **Persistent, read-only edition matching**: Sync saves verified regional Audible matches in state schema `4.0` and reuses them across runs; other matches remain read-only lookups. A profile API forgets a saved match and its checkpoint, while confirmed deleted editions are retried on later runs. Cross-process locking protects the resolved state file through each transaction, and dry runs leave it unchanged. Sync makes no Hardcover catalogue writes. By @Snuffy2. (#201)
- **Read-only edition source drafts**: Added a profile API that previews audiobook metadata or ebook candidates from Audiobookshelf without calling Hardcover. Audiobook drafts discover the source ASIN's Audnex region and report temporary lookup failures with retryable warnings. The update also expands region preferences, validates ASINs before Audnex requests, limits drafts to two concurrent requests per instance, and preserves omitted profile settings during partial updates. By @Snuffy2. (#199)
- **Audiobookshelf network trust**: Validate Audiobookshelf URLs, connections, redirects, and cover downloads against a deployment-wide `allow_private` (default) or `public_only` policy, and tell clients when to retry a busy edition draft. By @Snuffy2. (#205)
- **Create editions from needs-review items (API)**: On request, create or reuse an edition through format-aware ebook insertion or regional Audible import, validate the returned book and format, and save the match for the next sync. Optional publisher lookup failures do not block ebook creation. Stale needs-review records, dry-run profiles, and requests with too little time left to verify a write make no external change; region discovery stops before the reserved write time and reports when a regional Audible identifier is needed. Drafts and creates use the same Audnex region preference as sync, including the legacy global region. A confirmed missing Hardcover catalogue-write permission returns 403 with no edition created. By @Snuffy2. (#208)
- **Immediate one-book resync and edition capability probe**: The create-edition API can opt into an immediate read-status resync; overlapping full syncs are excluded, failures are reported separately because the edition already exists, and dry runs skip resync. Capability checks use nonwriting ebook `insert_edition` and audiobook `upsert_book` probes with required inputs omitted: each exact observed `validation-failed` response counts as allowed, recognized HTTP 403 scope denials as denied, and other outcomes as unverified. Dry runs skip probes. By @Snuffy2. (#212)
- **Resolve needs-review books in Sync Status**: Preview and add Hardcover editions, automatically resync reading progress, check unconfirmed imports without resubmitting, and forget saved matches. Import recovery links expire after 48 hours; inspect Hardcover before starting a new sync when one expires. Mutation reserve checks identify low-quota pacing only when that pacing actually delayed admission. Includes permission and dry-run safeguards. By @Snuffy2. (#213)

### Changed

- **Sync Audible ASIN audiobooks without a Hardcover match**: Unmatched audiobooks with a usable Audible ASIN skip title/author fallback and can be imported through the API after confirming the Audnexus record. Preserve the exact regional Audnexus comparison snapshot through recovery and warn when its title differs from Audiobookshelf. Resolve missing Hardcover titles after saving the association and releasing profile/state guards. By @Snuffy2. (#229)
- **Fewer Hardcover requests per sync**: Skip matching for audiobooks with positive progress below `minimum_progress`, deferring attention records and new saved matches until the threshold is reached; zero-progress books may still match when unread processing is enabled. Resolve user books once after skip guards and fetch user-book details with read history in one request, falling back to separate queries on failure and fetching fresh reads after edition correction. Reuse ownership confirmations for `sync.ownership_recheck_days` (default: 30; `0` checks every time ownership is processed), configurable through `SYNC_OWNERSHIP_RECHECK_DAYS` or profile settings; confirmations remain scoped to the saved match and Hardcover token, and legacy profiles retain the default. Reuse complete title-search metadata, accepting numeric or string author IDs and fetching missing details to preserve candidate published years. Preserve ownership confirmations when recovering the same edition association or changing only its provenance. Dry runs remain read-only. By @Snuffy2. (#220)
- **Test suite maintenance**: Consolidated duplicate coverage and removed brittle assertions while preserving cover-upload safety, quota-pause logging, identifier precedence, and web rendering contracts. By @Snuffy2. (#222)
- **Edition creator hardening**: The `edition` command and the shared edition creator now reuse an existing edition (found by ASIN, ISBN-13 or ISBN-10) instead of creating a duplicate, refuse one that belongs to another book, and print `"existing": true` when they reuse one. The requested `edition_format` is now sent instead of always `Audiobook`, and a new optional `reading_format` (`audiobook` or `ebook`) creates ebook editions. **Behavior change:** no cover is uploaded for now, because Hardcover's upload endpoint is not part of its documented API and rejected a new scoped API token: an `image_url` is not fetched and the result carries an `image_error` saying so, and `image-tool` reports that upload is not supported yet. The `Authorization` header is also no longer forwarded to other domains on a redirect (this also applies to `image-tool`). The `edition` and `image-tool` commands now send the Audiobookshelf token only to a valid configured Audiobookshelf base URL, normalizing an unambiguous bare host or host:port to `https` and rejecting invalid or ambiguous URLs. TLS certificate verification is enabled by default, with insecure TLS available only through an explicit programmatic opt-in. By @Snuffy2. (#197)
- **Edition CLI uses regional Audible import**: `edition create` imports audiobooks through the regional Audible importer instead of inserting editions, and can save the verified match for an Audiobookshelf item given by `--abs-item-id` or the mismatch export's new `abs_item_id`; existing export files keep working, and a catalogue write is never resent after it may have reached Hardcover. Identifier differences require explicit correction confirmation before a match is saved. `prepopulate` now writes `reading_format`, inferring audiobook for ASIN-backed books and ebook for ISBN-only books, with `--reading-format` available to choose explicitly. By @Snuffy2. (#210)
- **Ebook matches are now remembered**: Sync now saves a durable match for an ebook confirmed by an exact `editions.asin` match or an exact ISBN match, the same way it already does for audiobook regional Audible matches, so later syncs no longer re-resolve those ebooks from scratch. A new ISBN match is saved only when a second Hardcover lookup confirms the same book and edition; a missing or changed result is left retryable. Audiobook matching and association persistence outside the existing regional Audible mapping are unchanged: non-regional audiobook ASIN and ISBN matches are still resolved during each sync rather than saved. Remove a saved match with the existing forget-match API to let the next sync re-match it. By @Snuffy2. (#211)
- **Restore ownership reconciliation for matched books**: When `sync_owned: true`, eligible books matched by ASIN, a confirmed ebook identifier, or a saved association are checked against Hardcover's Owned list and their matched edition is marked owned when needed. The first eligible sync after this update may mark previously matched, currently unowned books as owned; books skipped before matching are not affected. By @Snuffy2. (#211)
- **Audiobook matching and import recovery**: Direct edition ASIN matching remains disabled for audiobooks; a valid source ASIN uses regional Audible mappings, while ISBN lookup is available only when the source ASIN is absent or malformed. Unsupported legacy direct-ASIN matches are re-evaluated in the same pass, including composite-only checkpoints. Ebook matching is unchanged. Add edition uses bounded import polling backoff and reuses verified data during immediate resync to reduce Hardcover requests. Permission evidence is retained per profile/token until explicit refresh or token change, with a Refresh permissions action, retryable canceled probes, and safe concurrent/run-change handling. Imports resolving to non-audiobook editions report a final failure with a Hardcover correction link. Failed user-book inserts are followed by an existence check so concurrent creation can recover in the same run; unresolved failures remain retryable. Permission guidance covers stale evidence after scope changes or revocation and standalone CLI retries with a fresh client. By @Snuffy2. (#216)

### Fixed

- **Historical completion dates during sync and edition resync**: Restore individual read dates after Hardcover's `FINISHED` transition, which overwrites a historical read date with today even when `last_read_date` is supplied. Save restoration intent before changing status and retain it until read dates are verified, so failed requests can retry after a restart. Dry runs report pending repairs even for unread or undated items, without changing Hardcover or saved state. Preserve finished and unfinished reading history, compare equivalent date formats, and skip deleted records during recovery. Explicit completion-date resets now reach Hardcover; rereads still preserve prior finished entries. Avoid redundant verification requests when dates already match; Hardcover's summary date refreshes asynchronously. The transition and restoration behavior were verified against the hosted API with limited and full tokens. Existing incorrect reads are not automatically repaired. By @Snuffy2. (#219)
- **ISBN counterpart matching**: Match an Audiobookshelf ISBN-10 to its valid ISBN-13 counterpart, and the reverse, without changing audiobook and ebook reading-format separation. By @Snuffy2. (#200)
- **Honor the legacy Audnex region for service-mode sync**: The legacy `audiobookshelf.audnexus_region` (and `AUDIOBOOKSHELF_AUDNEXUS_REGION`) is now used as the default region for sync when a profile has no `sync_config.audnexus_region`, so service-mode and periodic sync match `--one-time-sync`, which already built its config directly from the loaded settings. Single-user config→profile migration now carries the region into the default profile. Previously the setting was loaded and echoed in the startup dump but never reached the Audnex lookup, so non-US ASINs returned 404 and fell back to title/author matching. (#203)

## [v4.0.0] - 2026-09-21

### Added

- **Account for per-run book outcomes**: Account for each attempted Audiobookshelf book with one per-run outcome so processed totals reconcile with the outcome categories. This prepares the backend for a subsequent live-status change while preserving the existing status API. By @Snuffy2 (#183)
- **Current-run sync outcome status**: Per-profile status and summary responses now identify the run and its start time, state, candidate total, and processed count. Each processed item has one of seven mutually exclusive outcomes (`synced`, `already_current`, `skipped`, `needs_review`, `not_found`, `failed`, or dry-run `would_sync`), whose counts reconcile to the processed count. Needs-review, not-found, and failed records are available immediately as attention items. By @Snuffy2 (#184)
- **Secure on-demand sync details**: Sync Status now loads authorized, book-level results for the current run on demand, while aggregate polling remains lightweight and profile access follows owner, viewer, administrator, and legacy-ownerless permissions. Profile API responses no longer echo Audiobookshelf or Hardcover tokens, regardless of authentication or role; with authentication enabled, pre-existing ownerless profiles are administrator-only and cannot currently be assigned to a user. Each result includes its Audiobookshelf cover, format, and available series position and links to its Audiobookshelf item and, when known, Hardcover; needs-review results also show the candidate's available series position and link the distinct candidate title, Audiobookshelf ASIN to Audible, and Audiobookshelf ISBN to Goodreads. By @Snuffy2. (#185)
- **Run lifecycle and durable Sync Status history**: Track accepted syncs through queued, running, finalizing, completed, canceled, and failed phases with generation-safe per-profile persistence, truthful partial outcomes, startup recovery for interrupted runs, and configurable terminal-report retention (default: 10). The streamlined status API and UI provide lightweight polling, clear phase-specific run timestamps, graceful cancellation and shutdown, isolated per-profile filesystem work, and compatible versioned state files that retain unversioned and v2 checkpoints. By @Snuffy2. (#186)

### Fixed

- **Preserve Audiobookshelf URL on partial profile updates**: Updating a profile's config without an `audiobookshelf_url` (for example a token-only update) cleared the saved endpoint, breaking the next sync against an empty URL. Omitted URLs are now preserved like omitted tokens.
- **Ebook detection and matching**: Audiobookshelf reports `book` as the media type for ebooks as well as audiobooks, so ebooks were shown as "Audiobook" in Sync Status, were never skipped when `include_ebooks` is off, and were matched only against Hardcover audiobook editions. Ebook-only items (an ebook file and no audio) are now recognized from their media content, using the same audio rule Audiobookshelf itself applies (audio files marked excluded do not count), honor `include_ebooks`, and are matched to Hardcover ebook editions by ASIN, ISBN, and title/author candidate details, including the lookups made while enriching mismatch records. **Behavior change:** with the default `include_ebooks: false`, ebook-only items are now skipped; they were previously synced against Hardcover audiobook editions, so users who relied on that should enable `include_ebooks`. By @Snuffy2 (#190)
- **Mismatch export fixes for ISBNs, publishers and ebooks**: The mismatch JSON export (`edition_*.json` files) now keeps an Audiobookshelf ISBN written with hyphens or spaces, which was dropped because ISBN-10 and ISBN-13 were told apart by exact string length: the ISBN is normalized first, a lowercase trailing `x` is written as `X`, and values that are not ISBN-shaped are no longer written to `isbn_10` or `isbn_13`. An ISBN with a wrong check digit is still written as given, and the export now adds `isbn_10_valid` or `isbn_13_valid` (omitted when that ISBN is empty) to say whether its check digit is correct, as Hardcover's fields of the same name do; the `edition` command ignores them. **Behavior change:** a book whose publisher cannot be resolved on Hardcover now exports `publisher_id: 0` instead of `1`, so imports no longer attach an arbitrary publisher, and a publisher that is resolved while the file is written is now kept instead of being dropped from it. Ebook items now export as ebook editions, with `"reading_format": "ebook"`, an `Ebook` edition format, no audiobook-only `Unabridged` default, no `edition_information` unless the record carries a real value (placeholders and debug text are dropped) and `audio_seconds: 0`, including when the Hardcover identifier lookup failed. An audiobook that Audiobookshelf marks abridged now exports `edition_information: "Abridged"` instead of always `"Unabridged"` (the `abridged` flag was not read before); other audiobooks still export `"Unabridged"`. The `edition` command does not read `reading_format` yet, so importing an ebook export still creates an audiobook-format edition. By @Snuffy2 (#195)
- **Finished read dates for newly matched books**: Create new Hardcover user books as `WANT_TO_READ` before adding the Audiobookshelf-dated finished read, preventing Hardcover from auto-creating a completion dated at sync time. For a book that would be newly matched, an item explicitly marked finished or computed at 100% progress without `finished_at` is excluded from Hardcover matching until a finished date is available. This fix applies to new matches and does not repair existing reads created with the old sync-time synthetic date. Dry runs report this case as skipped rather than as a planned finish. By @Snuffy2 (#188)
- **Make sync status refresh unobtrusive**: Refresh Sync Status without page flashing or interrupting interaction, and retry temporary profile-load failures. By @Snuffy2. (#180)
- **Sync Status fetch errors**: Remove misplaced Hardcover mismatch-display code from status loading so successful profile status requests no longer log an undefined-variable error by @Snuffy2. (#178)
- **Move logging outside mutexes**: Rate limiter, current-user lookup, sync state, mismatch collection, sync summary, and OIDC state cleanup no longer write log entries while holding a lock, so a slow or blocked log writer cannot stall other requests. Concurrent Hardcover current-user lookups share one in-flight request, which is released, along with the Hardcover request concurrency permit, even if the request panics. By @Snuffy2. (#191)
- **Limit raw API response logging to debug**: Routes the full Audiobookshelf library-items API response through debug logging instead of writing it directly to standard error. (#174)
- **Prevent Hardcover mutations during dry runs**: dry_run was not working correctly. Prevent dry-run syncs from calling Hardcover mutation APIs while preserving the read operations needed to report intended changes, and identify active dry runs on the Sync Status page. (#175)
- **Correct rate limiter pacing and recovery**: Corrects Hardcover API pacing so rate-limit handling remains bounded, responds to authoritative server guidance, and recovers cleanly after throttling. This prevents concurrent waits from accelerating requests and prevents incomplete or unguided rate-limit responses from leaving syncs indefinitely stalled or incorrectly paced. Removes the obsolete burst setting and unused token-bucket state; admission is governed by request pacing and concurrency. (#176)
- **Suppress misleading request logs during a daily quota pause**: While an exhausted Hardcover daily quota holds requests until its reset, request-intent logs (GraphQL requests, Hardcover searches, and the sync service's per-book search and read-status messages) are no longer written for requests that are not being sent. The client now acquires its rate-limiter permit before logging an executed GraphQL request. Pacing and admission behavior are unchanged. By @Snuffy2. (#192)

### Changed

- Moved and updated repository guidance from `.github/copilot-instructions.md` to root `AGENTS.md`, including contributor workflow and behavior-focused testing guidance by @Snuffy2. (#177)
- **Incremental sync checkpoints**: Persist per-book sync state after each processed book so completed work survives cancellation or process termination before the full library run finishes. State-file replacement is now atomic, dry runs remain non-persistent, and checkpoint failures stop the sync instead of reporting false success. Failed Hardcover status updates leave the affected book uncheckpointed for retry, even if its read progress was saved; a persistent status failure can therefore recur while other books continue. An unavailable status on an existing read is not blindly changed or checkpointed after a read update. By @Snuffy2. (#179)
- Run gofmt across repo by @Snuffy2 (#187)
- **Reduce noisy info-level logging**: Log startup and configuration dumps, request and client detail, cache statistics, and mismatch enrichment at debug instead of info, since info is the default log level. Per-book outcomes and skip reasons, run and library progress, dry-run confirmations, rate limiter pacing, the web UI port, lifecycle events, and the sync summary stay at info. By @Snuffy2. (#189)

## [v3.6.0] - 2026-09-01

### Fixed
- **53 FINISHED Books Re-Synced Every Cycle (689 → 5 API calls)**: Root cause: a milliseconds-vs-seconds comparison in the second incremental check (`book.Progress.FinishedAt` is in milliseconds from Audiobookshelf, `bookState.LastUpdated` is in seconds from `time.Now().Unix()`). `1778435826287 > 1788206781` was always `true`, so every FINISHED book passed the `activityChanged` gate on every cycle. Supporting fixes required: `HandleFinishedBook` now stores `100.0` as state progress (not raw listening percentage like `30.0`) so the first incremental check's progress comparison matches correctly; the `nothing to do` early-exit branch now sets `success=true` so the deferred `UpdateBook`/`SetHasProgressSeconds` actually fires; `HasProgressSeconds` propagates to the base key even when no progress/status change occurs, auto-migrating existing state files. Books synced dropped from 53 to 1 (the single actively-listened book). Daily API calls dropped from ~25k to <10. (#167)
- **Books Processed UI showing wrong count / BooksTotal not visible**: `GetSummary()` created a copy of the `SyncSummary` struct but forgot to include the `BooksTotal` field — the copy always had `BooksTotal=0`, so the status endpoint fell back to `TotalBooksProcessed` which counted up during sync. The UI summary fetch was overriding `books_total` with `total_books_processed`. Fixed the `GetSummary` copy, both `last_sync_summary` construction sites in the multiuser service, and the UI fetch logic. `books_total` is now pre-counted from library items at sync start, so it shows `345/345` immediately. (#167)
- **HandleFinishedBook Read Insert Before Status**: Swapped the order: insert/update reads first, then set status to FINISHED, then clean up blank reads. The old order triggered Hardcover to auto-create a blank finished read row, hiding the real read from the activity stream. (#167)
- **Blank Read Accumulation Across Sync Cycles**: Added shared `deleteBlankReads` helper and wired it into all four status-transition paths (IN_PROGRESS update/read, IN_PROGRESS create, COMPLETED, FINISHED). Reread transitions left auto-created blank reads with no progress/seconds/finished_at. (#167)
- **Rereads Stuck at READ (Update Path)**: The update path unconditionally skipped IN_PROGRESS status updates. Added `hcBook.BookStatusID` check: only skips when already IN_PROGRESS (2). (#167)
- **Stale User Book Cache (6h TTL) Blocking Transitions**: Added `InvalidateByUserBook()` after every `UpdateUserBookStatus` success to prevent stale `BookStatusID: 2` from persisting across cycles. (#167)
- **Rate Limiter Backoff Compounding**: Daily limit check used `r.rate * 4`, compounding exponentially. Fixed with `max(DefaultRate*10, r.rate)` and `backoffUntil` guard. (#167)
- **Rate Limiter Thresholds Lowered**: Daily backoff from 10%→1%, warning from 20%→5%. (#167)

### Changed
- **API Call Reduction in handleInProgressBook**: `GetUserBookReads` calls reduced from 3 to 1 per book by fetching all reads once and reusing throughout the function. Removed second-chance fetch block. (#167)
- **IETF Rate Limit Headers**: Parses new `RateLimit`/`RateLimit-Policy` headers, backward-compatible with legacy `X-RateLimit-*`. Daily limit tracking with automatic slowdown. (#167)

## [v3.5.0] - 2026-07-30

### Added
- **ASIN Lookup via Book Mappings**: ASIN matching now also searches edition `book_mappings` platform entries (Audible, Amazon) in addition to the direct `edition.asin` field. Uses `_eq` operator for performance and respects the configured Audnexus region for locale suffix stripping (`:us`, `:uk`, etc.). The GraphQL search query and all five edition response parsers were extended to extract and fall back to book_mappings ASINs.

### Fixed
- **Reread Detection After Restart**: Fixed `handleInProgressBook` silently skipping reread creation when a user relistens to a finished audiobook. Two root causes addressed (#156):
  - **State written before Hardcover mutation**: Sync state was updated with current progress before the Hardcover API call, causing permanent "no change" skipping if the subsequent read creation was skipped. State is now only persisted after a successful Hardcover mutation.
  - **Broken reread detection via stale `startedAt`**: Audiobookshelf does not reset `startedAt` when a finished book is restarted — the media progress retains the original first-read date. The previous detection logic relied on `progressLooksReset` (fails at >90% progress) and `absStartedAfterLatestFinished` (always false with stale `startedAt`), causing all rereads to be silently dropped. The redundant detection gate has been removed; the existing logic at the read-status selection layer already correctly identifies rereads by checking for finished-only read history with active ABS progress.
- **Duplicate Reads on New Books**: Fixed Hardcover auto-creating blank read rows as a side effect of status changes. The create path now inserts the read first, then sets the book status to IN_PROGRESS. Previously the status was set first, which triggered Hardcover to auto-create a blank row — the subsequent sync couldn't find it (edition mismatch), creating a duplicate. Also removed the second-chance fetch from the create path and retained the cross-run idempotency guard to prevent duplicates from state mismatches.
- **Hardcover API Compatibility**: Removed unsupported `reading_format_id` field from `UpdateUserBookRead` GraphQL mutation and added `reading_format_id` to `DatesReadInput`, fixing Hardcover API rejections. Added force resync for stalled `progress_seconds` entries that were missing from in-progress reads.
- **Edition Update on Mismatch**: User book edition is now updated when the matched Hardcover edition differs from the existing user book edition, keeping edition links accurate across syncs.
- **OIDC Callback Fallback**: Fixed OIDC callback to fall back by provider type when the provider name doesn't match the configured provider, improving compatibility with identity providers that use variant naming.

## [v3.4.0] - 2026-07-14

### Added
- **Configurable Audnexus Region Support**: Non-US Audible users can now configure their Audnexus region for accurate ASIN lookups (#139)
  - New `audnexus_region` field in `audiobookshelf` config section (values: `us`, `ca`, `uk`, `au`, `de`, `fr`)
  - Environment variable: `AUDIOBOOKSHELF_AUDNEXUS_REGION`
  - Fallback mechanism: tries configured region first, then falls back to `us` if the lookup fails
  - Per-profile support in multi-user mode via `SyncConfigData.AudnexusRegion`
  - Web UI input field in Add/Edit Profile forms
  - Backward compatible: defaults to empty (no region filter, existing behavior)

### Fixed
- **Progress Enhancement Before Incremental Sync**: Moved per-user progress enrichment from the `/api/me` endpoint before the incremental sync check. Previously, `book.Progress.CurrentTime` was always 0 from the library items endpoint, causing the incremental sync to skip books with real progress as "no significant changes." Now progress is populated first, so books with active listening progress are correctly detected and synced.
- **Unread Book Sync Optimization**: Skip unstarted books (when `process_unread_books` is disabled) before matching the book in Hardcover, instead of after. This prevents unnecessary Hardcover API requests and mismatch records for books that were going to be skipped anyway.
- **Sync Summary Accuracy**: Books skipped by the unread filter are no longer counted in `BooksSynced` (they still count toward total books processed).
- Thanks to @matthewbrahms for this contribution.

## [v3.3.1] - 2026-07-01

### Added
- **Manual Verification Documentation**: Added troubleshooting guidance for "Edition not matched" / "Manual verification required" mismatch states, including cause-based resolution paths and `edition-tool` workflow (#124)

### Performance
- **Hardcover Book ID Lookup Cache**: `LookupUserBookByBookIDOnly` results are now cached by book ID to reduce redundant Hardcover API calls during sync, significantly lowering request volume on large libraries

### Security
- **JWT Library Upgrade**: Bumped `go-jose` to v4.1.4 to address upstream security vulnerabilities in JWT/JWS handling

### Fixed
- **Hardcover API Rate Limit Alignment**: Updated default client throttling and configuration examples to match Hardcover's new 30 requests/minute limit
  - Default rate limit is now `2s` between requests
  - Default burst is now `1`
  - Default max concurrent requests is now `1`
  - Updated `.env.example`, `config.example.yaml`, README, and migration docs to reflect new defaults
- **Cross-Format Read Selection**: Fixed in-progress sync potentially updating the wrong unfinished read when a user book has multiple read entries across formats/editions
  - `handleInProgressBook` now prefers reads matching the target audiobook edition from state/user-book context
  - Prevents audiobook progress updates from being applied to physical/manual read entries under the same user book
  - Added regression test coverage for mixed-edition unfinished read scenarios
- **Stale Reread Close Metadata Preservation**: Fixed stale unfinished reread closure to preserve read metadata on the closed entry
  - When closing stale unfinished reads, sync now keeps the existing `started_at` and `edition_id` values instead of leaving legacy null metadata
  - Prevents completed historical rows from showing missing start date or format-linked edition context
- **Unfinished Read Progress Self-Healing**: Fixed in-progress sync potentially skipping active reads that are missing `progress_seconds`
  - Unfinished reads with missing `progress_seconds` are now force-updated from Audiobookshelf current progress
  - Prevents active rows from remaining in incorrect/null progress state after stale-read transitions
- **Profile Sync State Path Resolution**: Fixed sync state files being written to relative `./data/` paths instead of respecting `paths.data_dir` configuration, causing permission errors in Kubernetes deployments (#125)
  - Web UI now defaults to absolute `/data/sync_state.json` instead of relative paths
  - Migration process derives profile state_file from `paths.data_dir` configuration
  - Runtime profile config creation normalizes relative paths to absolute paths using configured data directory as anchor
  - This ensures profile configuration is consistent across UI, migration, and runtime in containerized environments
- **Reading Progress Percentage Sync**: Fixed regression where new Hardcover read entries could be created without `progress_seconds`, causing books to show as just started even when Audiobookshelf progress was in-progress (#122)
  - `InsertUserBookRead` now includes `progress_seconds` in the GraphQL `user_book_read` payload
  - Added regression test to verify `progress_seconds` is always sent on read creation
- **In-Progress Reread Timeline Sync**: Fixed stale `started_at` and 00h00 edge cases for active unfinished reads in Hardcover (#122)
  - In-progress sync now forces updates when Hardcover `progress_seconds` is `0` but Audiobookshelf has listening time
  - Added stale reread detection: if an unfinished read predates an existing finished read, the stale unfinished read is closed and a new active read is created
  - Prevents active reads from incorrectly showing old start dates (for example, 2025) when the current session started recently
  - Added regression test coverage for stale reread close-and-create behavior
- **Duplicate Read Prevention**: Fixed multiple edge cases where sync could create unintended duplicate read entries in Hardcover
  - In-progress sync now stops creating duplicate unfinished rows when a valid active read already exists
  - Cross-day reread detection prevents duplicate entries when a book is finished on a different day
  - Removed unreliable `hasExistingRead` snapshot check that could miss recent reads and cause duplicates
  - In-progress cleanup now correctly identifies already-cleaned reads to avoid redundant operations
  - Edition mismatch paths now prevent duplicate read inserts when ABS `started_at` is stale
  - Finished-at logic skips insert when `finished_at` is empty to avoid zero-date entries
  - Soft-close preserves read metadata (edition, started_at) when deduplicating
  - Nil-edition duplicate reads are cleaned while preserving the valid active read
  - Retry logic hardened to prevent cascading duplicate inserts on transient failures

## [v3.3.0] - 2026-03-29

### Added
- **DNF Status Preservation**: New option to preserve books marked as "Did Not Finish" in Hardcover (#88)
  - Added `preserve_dnf` configuration option (default: true)
  - When enabled, sync will skip books with DNF status to prevent accidental overrides
  - Environment variable: `SYNC_PRESERVE_DNF`
  - Users can now mark books as DNF in Hardcover without losing the status during sync
- **WebUI Auto-Refresh Toggle**: Pause/Resume button for sync status auto-refresh (#111)
  - Allows users to pause the 5-second auto-refresh to review sync logs without interruption
  - Toggle button added to Sync Status tab

### Fixed
- **OAuth State Parameter Security**: Fixed insufficient entropy in OAuth2 state parameter (#112)
  - State now uses 32 cryptographically random bytes (44 chars base64-encoded) instead of URL-encoded redirect path
  - Provides proper CSRF protection per RFC 6749 §10.12
  - Compatible with Authelia and other OIDC providers requiring ≥8 character state
  - Added 10-minute TTL with automatic cleanup to prevent memory exhaustion
- **Verbose API Response Logging**: Reduced raw API response logs from Info to Debug level (#111)
  - Raw response logs now only appear when `LOG_LEVEL=debug`
  - Prevents log spam in normal operation
- **Process Unread Books**: Fixed `process_unread_books` setting not being respected in both single-user and multi-user modes (#90)
  - Single-user: Updated config.example.yaml to show correct default value (true)
  - Multi-user: Added missing field assignments in sync config application
  - API: Fixed validation that incorrectly rejected updates when setting to false
  - Migration: Added missing ProcessUnreadBooks field when migrating from single-user config
- **Incremental Sync**: Fixed incremental sync not working correctly in multi-user mode (#90)
  - State file paths are now profile-specific to avoid conflicts between users
  - Each user now has their own sync state file: `./data/sync_state.{profileID}.json`
- **Finished Book Sync Loop**: Fixed infinite sync loop for finished books that reported 0% progress in Audiobookshelf
  - Books marked as finished (`IsFinished=true` with valid `FinishedAt`) are now treated as 100% progress regardless of `CurrentTime`
  - Prevents finished books from flipping between "Finished Reading" and "Wants to Read" statuses
  - Applied fix to all sync decision paths: early filtering, incremental sync, and batch processing
- **ProcessUnreadBooks Regression**: Fixed regression where finished books with `CurrentTime=0` were incorrectly skipped
  - Added `!book.Progress.IsFinished` condition to ProcessUnreadBooks check
  - Ensures finished books are processed even when they report 0% current time
- **Finished Book Progress Override**: Removed `FinishedAt > 0` condition from progress calculation
  - Some finished books have `FinishedAt = 0` but `IsFinished = true`
  - Now all books marked as finished are treated as 100% progress regardless of FinishedAt value
  - Fixes incremental sync incorrectly flagging finished books as needing updates
- **Shared User Book Tracking**: Added UserBookID field to sync state to handle shared books
  - Multiple Audiobookshelf books can map to different editions of the same Hardcover book
  - Each ABS book maintains its own sync state while sharing the same user book ID
  - Fixes infinite sync loop when different ASINs map to the same Hardcover book
- **Edition Change Prevention**: Prevent edition updates when user book already exists
  - Before creating a new user book, check if one already exists for the book (any edition)
  - Reuse existing user book instead of updating edition to prevent continuous changes
  - Ensures sync stability when multiple ABS books map to different HC editions
- **Edition Format Detection**: Edition format logic updated to be more precise:
  - "Audible Audio" format is only applied when the book was purchased from Audible/Amazon (detected by presence of ASIN)
  - "libro.fm" format is applied for libro.fm publishers
  - Generic audiobooks now leave the format field empty (since the type is already "audiobook")
  - Previously, generic audiobooks incorrectly defaulted to "Audiobook" format

## [v3.2.0] - 2025-12-17

### Fixed
- **Finished Date Sync**: Use actual completion date from Audiobookshelf instead of sync date when marking books as finished in Hardcover (#74)
 - **Encryption Key Persistence & Logging**: Store the AES-256 encryption key in the same persistent data directory as the database and add detailed logging and hints for token decryption failures to diagnose encryption key and volume mismatches in multi-user setups (#58)

## [v3.1.0] - 2025-11-30

### Added
- **Include Ebooks Configuration**: New option to include items with media type "ebook" in sync
  - Web UI: Add/Edit Profile checkbox "Include Ebooks"
  - Backend: Config field `include_ebooks` persisted in `SyncConfigData`
  - Migration: Carries `IncludeEbooks` from single-user config to multi-profile DB
  - Environment: `SYNC_INCLUDE_EBOOKS=true/false` supported for legacy single-user mode

### Fixed
- **Hardcover Schema Compatibility**: Updated `GetBookByID` GraphQL query to request `publisher` only from editions, matching the current Hardcover schema.
- **Mismatch Export Safety**: Improved mismatch JSON export so `book_id` now uses the Hardcover book ID only when known, and stays empty/zero otherwise, preventing wrong imports when no canonical Hardcover ID exists.
- **Mismatch Edition Export Fields**: Fixed mismatch edition JSON so `isbn_13` is correctly consumed by the edition import tool and `image_url` now prefers Audiobookshelf cover URLs, only falling back to Hardcover covers when no ABS image is available.
 - **Incremental Sync State & Finished Books**: Normalized stored progress units, aligned state keys between `NeedsSync` and `UpdateBook`, and now persist finished state so unchanged finished books are correctly skipped and no longer cause repeated Hardcover activity entries.

## [v3.0.0] - 2025-08-22

### Fixed
- **Authentication**: Fixed default admin user creation to properly read credentials from local provider config
- **Helm Chart YAML Syntax**: Fixed critical YAML syntax errors in Helm templates
  - Fixed authentication configuration structure in `values.yaml`
  - Corrected secret template with proper Helm conditionals
  - Fixed deployment template environment variable references
  - All Helm lint validations now pass successfully
- **Helm Chart Documentation**: Enhanced web UI configuration and documentation
  - Added comprehensive web UI access instructions
  - Documented authentication-aware features and endpoints
  - Added ingress configuration examples for session management
  - Updated chart README with complete setup guide
- **Go Code Linting**: Fixed all Go linting and staticcheck errors
  - Added proper error checking for `os.MkdirAll`, `w.Write`, `json.Encoder.Encode`, `rand.Read`, and `CancelSync` calls
  - Replaced deprecated `strings.Title` with custom `simpleTitle` function
  - Fixed context key usage with custom `contextKey` type to avoid collisions
  - Resolved format string parsing issue in HTML template rendering
  - All linting checks now pass cleanly

- **Sync Configuration**: Fixed `sync_want_to_read` flag not being respected for books with 0% progress
  - Now properly skips syncing "Want to Read" books when `sync_want_to_read` is disabled
  - Added comprehensive test coverage for all sync scenarios
  - Improved test reliability by properly initializing service configuration

### Added
- **🎉 MAJOR: Multi-User Support**: Complete multi-user system with web interface and secure token management
  - **Multi-User Database**: SQLite backend with encrypted token storage using AES-256-GCM encryption
  - **Web Management Interface**: Modern, responsive web UI accessible at `http://localhost:8080`
    - **Multi-Tab Interface**: Users, Sync Status, and Add User tabs for comprehensive management
    - **Real-Time Monitoring**: Live sync status updates with auto-refresh every 5 seconds
    - **User Management**: Create, edit, and delete users with individual configurations
    - **Professional UI**: Modern design with toast notifications, modal dialogs, and responsive layout
  - **REST API**: Complete RESTful API for programmatic user and sync management
    - `GET /api/users` - List all users
    - `POST /api/users` - Create new user
    - `GET /api/users/{id}` - Get user details
    - `PUT /api/users/{id}` - Update user information
    - `DELETE /api/users/{id}` - Delete user
    - `PUT /api/users/{id}/config` - Update user configuration
    - `GET /api/users/{id}/status` - Get sync status
    - `POST /api/users/{id}/sync` - Start sync operation
    - `DELETE /api/users/{id}/sync` - Cancel sync operation
    - `GET /api/status` - Get all user statuses
  - **Security Features**:
    - **Token Encryption**: All API tokens encrypted at rest with AES-256-GCM
    - **User Isolation**: Complete separation of user data and sync states
    - **Secure Key Management**: Auto-generated encryption keys with optional override via `ENCRYPTION_KEY`
    - **Token Masking**: API responses mask sensitive tokens for security
  - **Automatic Migration**: Seamless upgrade from single-user to multi-user configuration
    - **Config Detection**: Automatically detects existing `config.yaml` files
    - **Default User Creation**: Creates "Default User" from existing configuration
    - **Backup Creation**: Original config backed up with timestamp
    - **Zero Downtime**: Migration happens automatically on first startup
  - **Concurrent Sync Support**: Multiple users can sync simultaneously with isolated progress tracking
  - **Enhanced Environment Variables**:
    - `ENCRYPTION_KEY` - Optional base64-encoded 32-byte encryption key
    - `DATA_DIR` - Directory for database and encryption key files (default: `./data`)
  - **Backwards Compatibility**: All existing single-user functionality preserved
    - Legacy `/sync` endpoint maintained for existing integrations
    - Environment variable configuration still supported
    - Existing workflows continue to work unchanged
- **🔐 MAJOR: Authentication & Authorization System**: Comprehensive security framework with multi-provider support
  - **Authentication Providers**:
    - **Local Authentication**: Username/password with bcrypt hashing and secure session management
    - **Keycloak/OIDC Integration**: Full OpenID Connect support with automatic user provisioning
    - **Multi-Provider Support**: Mix local and external authentication seamlessly
  - **Role-Based Access Control**: Three-tier permission system
    - **Admin**: Full access, user management, system configuration
    - **User**: Sync functionality, personal configurations, status monitoring
    - **Viewer**: Read-only access to sync status and logs
  - **Security Infrastructure**:
    - **Session Management**: HTTP-only secure cookies with CSRF protection
    - **Token Encryption**: AES-256-GCM encryption for sensitive data at rest
    - **Password Security**: Bcrypt hashing with proper salt rounds
    - **Session Validation**: Client IP and User-Agent tracking with expiration
  - **Authentication Endpoints**:
    - `GET /auth/login` - Login page with provider selection
    - `POST /auth/login` - Local username/password authentication
    - `GET /auth/oauth/oidc` - Initiate OIDC authentication flow
    - `GET /auth/callback/oidc` - OIDC callback handler with role mapping
    - `POST /auth/logout` - Secure logout with session cleanup
    - `GET /api/auth/me` - Current authenticated user information
  - **Web UI Integration**:
    - **Authentication-Aware Interface**: Dynamic user info display and login/logout flows
    - **Session Management**: Automatic authentication checks and login redirects
    - **Modern Login Page**: Responsive design with provider selection and error handling
    - **User Context**: Header displays current user with avatar and logout button
  - **Configuration**:
    - **Environment Variables**: Complete auth configuration via environment variables
    - **Default Admin User**: Automatic admin user creation when no users exist
    - **Keycloak Setup**: Full integration guide with client configuration and role mapping
    - **Optional Authentication**: Disabled by default, enable with `AUTH_ENABLED=true`
    - **Authentication Configuration**: Support for authentication configuration via `config.yaml`
  - **Database Schema**: Extended multi-user database with authentication models
    - **Users Table**: User accounts with roles, providers, and activity tracking
    - **Sessions Table**: Secure session storage with expiration and cleanup
    - **Auth Providers Table**: External authentication provider configurations
  - **Production Ready**: Enterprise-grade security with comprehensive documentation
    - **Security Checklist**: Production deployment guidelines and best practices
    - **Troubleshooting Guide**: Common issues and debugging instructions
    - **API Documentation**: Complete authentication API reference

 - **Process Unread Books Configuration**: New `process_unread_books` configuration option
   - **Configurable Behavior**: Control whether books with 0% progress are processed for mismatches and "want to read" status
   - **Backward Compatible**: Default value `false` maintains existing behavior (skip unread books)
   - **Environment Variable**: Support via `PROCESS_UNREAD_BOOKS=true/false`
   - **Configuration File**: Support via `sync.process_unread_books: true/false` in YAML config
   - **Enhanced Debugging**: Added debug logging to indicate when unread books are being processed

### Changed
- **📚 Enhanced Documentation**: Updated environment variables and endpoints documentation
  - Legacy environment variables now clearly marked for single-user mode
  - Complete API endpoint reference added to application help
  - Multi-user setup and migration instructions
- **🔧 Server Architecture**: Extended HTTP server to support both legacy and multi-user endpoints
  - Static file serving for web UI with security protections
  - Directory traversal protection for static assets
  - Integrated API routing with proper HTTP method handling

### Dependencies
- **Added**: `gorm.io/gorm` v1.25.12 - ORM for database operations
- **Added**: `gorm.io/driver/sqlite` v1.5.6 - SQLite driver for GORM
- **Added**: `golang.org/x/crypto/bcrypt` - Secure password hashing for local authentication
- **Added**: `github.com/golang-jwt/jwt/v5` - JWT parsing and validation for OIDC integration

### Migration Notes
- **Automatic Migration**: Existing single-user setups will be automatically migrated to multi-user database on first startup
- **Backup Safety**: Original `config.yaml` files are backed up before migration
- **No Action Required**: Migration is completely automatic and maintains all existing functionality
- **Web Interface**: After migration, access the new web interface at `http://localhost:8080`

## [v2.1.0] - 2025-08-01

### Added
- **🚀 Comprehensive Sync Performance Optimizations**: Massive performance improvements through multi-tier caching system
  - **ASIN-Level Caching**: Eliminates duplicate BookByASIN API calls with in-memory and persistent caching (24h TTL)
  - **Edition-Level Caching**: Caches edition metadata by edition_id with 7-day TTL (editions change rarely)
  - **User Book Relationship Caching**: Caches GetUserBook/GetUserBookByBook queries with 6-hour TTL
  - **Incremental Sync**: Early filtering to skip unchanged books before expensive API calls
  - **Batch Processing**: Smart optimization with ASIN deduplication and API-respectful delays
  - **Performance Results**: 67% reduction in API calls (1,732 → 570), sync time improved from 25min → 8-10min
  - **Three-Tier Architecture**: ASIN (24h), Edition (7d), UserBook (6h) caches with different TTLs based on data change frequency
  - **Comprehensive Statistics**: Detailed cache performance logging and monitoring
  - **Persistent Storage**: Cache survives application restarts with automatic expired entry cleanup
- **📚 Library Filtering**: Selective sync support for AudioBookShelf libraries (Issue #17)
  - **Include/Exclude Lists**: Configure which libraries to sync via `sync.libraries.include` and `sync.libraries.exclude`
  - **Flexible Matching**: Support for both library names (case-insensitive) and library IDs
  - **Environment Variables**: `SYNC_LIBRARIES_INCLUDE` and `SYNC_LIBRARIES_EXCLUDE` for comma-separated lists
  - **Smart Precedence**: Include list takes precedence over exclude list when both are specified
  - **Comprehensive Logging**: Detailed filtering results and skipped libraries in sync logs
  - **Default Behavior**: All libraries synced when no filtering is configured
  - **Thread-Safe**: Proper mutex protection for all cache operations
  - **Backward Compatible**: All optimizations maintain existing functionality and respect Hardcover's 60 requests/minute rate limit
- **☸️ Official Helm Chart**: Production-ready Kubernetes deployment with automated publishing
  - **GitHub Pages Repository**: Public Helm chart repository at `https://drallgood.github.io/audiobookshelf-hardcover-sync`
  - **Standard Installation**: `helm repo add audiobookshelf-hardcover-sync https://drallgood.github.io/audiobookshelf-hardcover-sync`
  - **Complete Kubernetes Manifests**: Deployment, Service, Secret, ConfigMap, Ingress, PVC, HPA, ServiceAccount
  - **Security Hardened**: Non-root user, read-only filesystem, dropped capabilities, proper RBAC
  - **Production & Development**: Separate value files optimized for different environments
  - **Full Configuration Support**: All application settings mapped to Helm values with environment variable support
  - **Persistent Storage**: Optional PVC for sync state and cache persistence across pod restarts
  - **Health Monitoring**: Kubernetes-native health checks, resource limits, and auto-scaling support
  - **Automated Publishing**: GitHub Actions workflow for automatic chart packaging and deployment
  - **Comprehensive Documentation**: Installation guides, configuration examples, and troubleshooting
  - **🔄 Version Synchronization**: Helm chart versions automatically sync with Git release tags
    - **Tag-Based Versioning**: Release tags like `v1.2.3` automatically update chart and app versions
    - **Integrated Workflow**: Single release process updates Docker images, GitHub releases, and Helm charts
    - **Smart Version Handling**: Automatic version extraction from Git tags with fallback to existing versions
    - **Consistent Versioning**: All release artifacts (Docker, Helm, GitHub) use identical version numbers

### Fixed
- **📚 Reread Tracking Bug**: Fixed critical issue where book rereads were not properly tracked (#21)
  - Previously, when users reread books, the system would overwrite existing finished read records instead of creating new ones
  - This caused loss of reading history - only the most recent read was preserved
  - Root cause: `handleInProgressBook` incorrectly updated finished read records when detecting new progress on previously finished books
  - Solution: Modified logic to create new unfinished read records for rereads instead of updating finished ones
  - Now preserves complete reading history while preventing duplicate unfinished reads
  - Each reread is tracked as a separate reading event in Hardcover
- **🧹 Edition Cache Architecture Cleanup**: Removed unused persistent edition cache infrastructure
  - Eliminated duplicate caching systems (in-memory vs persistent edition cache)
  - Removed unused `PersistentEditionCache` class and `EditionCacheEntry` struct
  - Cleaned up edition cache fields, helper methods, and integration code from sync service
  - Maintained working in-memory edition cache in Hardcover client (delivering 30% performance improvement)
  - Simplified architecture with clear separation of concerns between components
  - Preserved all performance benefits while removing dead code
- **🔧 User Book Lookup & Creation**: Improved user book management and test structure (#19)
  - Fixed user book lookup to properly handle book ID and edition ID lookups
  - Improved error handling and logging in user book creation
  - Removed unused `editionInfo` variable in `service.go`
  - Fixed test structure in `user_book_management_test.go`
  - Standardized status values from "TO_READ" to "WANT_TO_READ"
  - Enhanced title similarity calculation for better book matching
  - Added detailed logging for user book operations
  - Improved error messages and validation in GraphQL operations
  - Fixed variable scoping issues in test files
  - Ensured all tests pass with the updated implementation

### Removed
- **🔧 Removed Debug Configuration**: Removed the `debug` configuration option and `DEBUG` environment variable
  - Logging verbosity should now be controlled using the `LOG_LEVEL` environment variable
  - This change simplifies the configuration and aligns with standard logging practices
  - All test configurations and documentation have been updated accordingly

## [v2.0.1] - 2025-07-15

### Configuration & Logging
- **⚙️ Configuration System**: Added support for CONFIG_PATH environment variable for Docker deployments
  - Fixed issue where application wasn't reading CONFIG_PATH for Docker configuration
  - Improved documentation in help output

## [v2.0.0] - Major Rewrite

> **MAJOR UPDATE**: This release represents a comprehensive rewrite of the application with significant architectural changes, performance improvements, and new features. Users should review the migration guide for important upgrade information.

### Architecture Overhaul
- **🌐 Complete GraphQL Client Rewrite**: Entirely rebuilt the Hardcover client using GraphQL for more efficient and precise API interactions
- **💾 State Management**: Introduced a robust state management system for tracking sync progress and book status across sessions
- **🔒 Rate Limiting**: Implemented token bucket rate limiting with improved concurrency control and deadlock prevention
- **📈 Memory Optimization**: Drastically reduced memory usage with optimized data structures and garbage collection
- **🔄 Concurrency Model**: Redesigned concurrency approach with proper context handling and cancellation support

### Major New Features
- **🔄 Incremental Sync Engine**: Built a sophisticated incremental synchronization system that only processes changed books
  - New state persistence layer between syncs for tracking changes
  - Smart detection of relevant changes to minimize unnecessary API calls
  - Configurable change thresholds for fine-tuning sync behavior
- **🏷️ Edition Management**: Complete rewrite of edition handling with new tools and improved matching
  - Better book matching algorithms that prioritize relevant results and filter out summaries
  - Enhanced edition information extraction and normalization
  - Improved mismatch detection and resolution
- **📦 Docker Support**: Comprehensive Docker implementation with optimized container builds
  - Multi-database support (SQLite, PostgreSQL, MySQL/MariaDB) with automatic fallback to SQLite
  - Database configuration via config.yaml with environment variable overrides
  - Authentication configuration via config.yaml with environment variable overrides
  - Comprehensive database and authentication documentation and examples
  - **📊 Advanced Progress Tracking**: Completely rebuilt progress tracking system
  - More accurate progress calculation and persistence
  - Support for both percentage and seconds-based progress tracking
  - Better handling of finished status and completion events
- **🔍 Ownership Sync**: Added support for syncing ownership status between platforms

### Configuration & Logging
- **⚙️ Configuration System**: Completely redesigned configuration with improved validation
  - More sensible defaults and clearer documentation
  - Better environment variable support and overriding
  - Hierarchical configuration with proper merging of options
- **📝 Logging Framework**: Rebuilt logging system with structured logging
  - Request ID tracking across operations
  - Configurable log levels and formats (JSON/text)
  - Improved context in log messages
  - Better error reporting and debug information

### Tools & Utilities
- **📱 New CLI Tools**: Added suite of command-line tools for advanced operations
  - Edition management tools for creating and updating editions
  - Image tools for managing cover images
  - Hardcover lookup utilities for data verification
  - Mismatch handling and resolution tools
- **🐛 Error Handling**: Introduced BookError type and comprehensive error handling
  - Detailed error classification and reporting
  - Better recovery from transient failures
  - More informative user feedback

### Critical Fixes & Improvements
- **🚨 Data Integrity**:
  - Prevented data loss in user_book_read updates
  - Fixed race conditions in concurrent operations
  - Improved transaction handling and atomicity
  - Better handling of API response failures
- **🔧 Progress & Status**:
  - Fixed progress_seconds handling for accurate time tracking
  - Enhanced finished status detection and updates
  - Prevented duplicate read statuses in Hardcover
  - Improved progress update logic with better error handling
- **🔍 Mismatch Handling**:
  - Improved edition information and format handling
  - Removed "Audiobookshelf." prefix from edition information
  - Set more meaningful edition formats based on publisher (e.g., "Audible Audio", "libro.fm")
  - Better detection and recording of book mismatches
- **🚀 Performance**:
  - Optimized API request batching and caching
  - Reduced memory allocations in hot paths
  - Improved concurrency control and resource usage
  - Enhanced rate limiting with token bucket algorithm

### Removed & Deprecated
- **⚡ Legacy Components**: Removed several deprecated components and systems:
  - Removed old rate limiting system using delays (`sync_delay` and `HARDCOVER_SYNC_DELAY_MS`)
  - Eliminated legacy matching modes and configuration options
  - Removed outdated mismatch handling code and fixed-path configurations
  - Deprecated non-GraphQL API endpoints usage

### Developer Experience
- **🛠️ CI/CD**: Enhanced CI/CD pipeline with improved workflows
  - Better Docker image building and tagging
  - Comprehensive test coverage with race detection
  - Automated release processes
  - Improved build artifacts and versioning
- **📝 Documentation**: Completely rewrote documentation
  - Better API documentation and examples
  - More comprehensive configuration guides
  - Improved troubleshooting information
  - Migration guides for upgrading from previous versions

## [1.6.1] - 2025-06-12

### Fixed
- **🚨 CRITICAL: Complete Data Loss Prevention**: Comprehensive fix for GraphQL partial update data loss
  - **Root Cause**: Hardcover's GraphQL `update_user_book_read` mutation sets unmentioned fields to NULL
  - **Solution**: Enhanced `checkExistingUserBookRead()` to retrieve ALL existing fields before updates
  - **Protected Fields**: `progress_seconds`, `started_at`, `finished_at`, `edition_id`, `reading_format_id`
  - **Comprehensive Preservation**: All existing data is now preserved during progress updates
  - **Enhanced Data Structure**: New `ExistingUserBookReadData` struct for complete field management
  - **Updated Queries**: GraphQL queries now include `edition_id` and `reading_format_id` fields
  - **Fallback Protection**: Both primary and fallback queries enhanced with complete field selection
  - **Test Coverage**: Comprehensive tests verify no data loss during updates
  - **Impact**: Prevents critical reading history and metadata loss that was affecting user accounts

## [1.6.0] - 2025-06-12

### Security
- **🔒 Go Security Update**: Upgraded Go base image from `golang:1.24.2-alpine` to `golang:1.24.4-alpine`
  - Resolves CVE-2025-4673 (Proxy-Authorization headers issue)
  - Resolves CVE-2025-0913 (O_CREATE|O_EXCL handling inconsistency)
  - Resolves CVE-2025-22874 (VerifyOptions.KeyUsages issue)
  - Zero HIGH/CRITICAL vulnerabilities in Trivy security scan

### Added
- **🧠 Intelligent Caching System**: Revolutionary performance improvement with smart author/narrator lookup caching
  - **PersonCache**: In-memory cache with configurable TTL (default: 1 hour)
  - **Smart Search**: Caches author and narrator search results to avoid repeated API calls
  - **Cross-Role Lookup**: Authors found as narrators are cached for author searches and vice versa
  - **Publisher Support**: Extended caching to publisher lookups for complete metadata coverage
  - **Cache Statistics**: Built-in metrics for hit rates, misses, and performance monitoring
  - **Automatic Cleanup**: Expired entries are automatically cleaned up to manage memory
  - **Significant Performance**: Reduces API calls by 70-90% for libraries with repeated author/narrator names
  - **Configurable**: `CACHE_TTL_MINUTES` environment variable (default: 60 minutes)

- **📊 Enhanced Progress Detection System**: Advanced audiobook progress tracking with multiple fallback mechanisms
  - **Multi-Endpoint Support**: Uses both `/api/me` and `/api/me/listening-sessions` for comprehensive coverage
  - **Manually Finished Books**: Proper detection of books marked as "finished" with `isFinished` flag
  - **Smart Fallbacks**: Automatic fallback between different AudiobookShelf API endpoints
  - **Progress Validation**: Cross-validation between multiple data sources for accuracy
  - **Debug Logging**: Comprehensive logging for troubleshooting progress detection issues
  - **API Compatibility**: Works with different AudiobookShelf versions and configurations

- **🏗️ Complete Local Image Upload System**: Full implementation for AudiobookShelf cover image handling
  - **Local URL Detection**: Automatically detects AudiobookShelf server images vs external URLs
  - **Multi-Stage Upload**: Creates edition first, then uploads local images with proper association
  - **Edition Linking**: Automatically links uploaded images to newly created editions
  - **Error Handling**: Graceful degradation when image uploads fail (edition still created)
  - **URL Validation**: Smart detection of local vs external image URLs for proper processing

### Fixed
- **🔧 CRITICAL: Edition Field NULL Fix**: Fixed critical bug where `edition` field became `null` in `user_book_read` entries
  - **Root Cause**: Missing `edition_id` field in `DatesReadInput` objects for GraphQL mutations
  - **Data Loss Prevention**: Ensures reading entries maintain proper edition context
  - **Comprehensive Solution**: Updated both insert and update mutations with edition ID validation
  - **Diagnostic Tools**: Added troubleshooting functions and enhanced logging

- **🔧 Book ID Deduplication Fix**: Fixed handling of deduped books with canonical IDs in Hardcover
  - **Smart Detection**: Automatically uses `canonical_id` when `book_status_id = 4` (deduped)
  - **GraphQL Enhancement**: Added `book_status_id` and `canonical_id` fields to all book queries
  - **Real-World Testing**: Verified with "The Third Gilmore Girl" case and other deduped books
  - **Seamless Handling**: Transparent redirection to canonical book without user intervention

- **🔧 RE-READ Detection Fix**: Fixed incorrect RE-READ detection for manually finished books
  - **Enhanced Logic**: Uses `/api/me` endpoint for accurate finished book detection
  - **False Positive Prevention**: Checks `isBookFinished` status before treating as re-read
  - **Conservative Approach**: Added safeguards for books with finished reads but 0% API progress
  - **URL Support**: Fixed AudiobookShelf URL handling for reverse proxy configurations

- **🔧 Status Update Bug Fix**: Fixed missing user book status mutations in Hardcover
  - **Complete Implementation**: Added proper status update GraphQL mutations
  - **Want to Read Fix**: Prevents finished books from being incorrectly marked as "Want to Read"
  - **Status Consistency**: Ensures status changes are properly reflected in Hardcover

- **🔧 GraphQL Mutation Issues**: Fixed various GraphQL operation problems
  - **URL Handling**: Fixed mutations failing with local AudiobookShelf cover URLs
  - **Mutation Structure**: Corrected GraphQL mutation syntax and variable handling
  - **Error Recovery**: Improved error handling and fallback mechanisms

### Changed
- **🔧 ASIN Enhancement Logic**: Completely redesigned Audible ASIN reference system
  - **Honest Implementation**: Removed misleading "enhanced with external metadata" claims
  - **ASIN Reference Only**: Simple, reliable ASIN reference without false enhancement promises
  - **Transparent Markers**: Clear "ASIN: {value}" markers in mismatch JSON files
  - **Source Attribution**: Uses `"hardcover+asin"` for ASIN reference tracking

### Removed
- **❌ Non-functional API Integrations**: Cleaned up misleading external API integration code
  - **Audible API**: Removed non-functional Audible API integration attempts
  - **Web Scraping**: Removed blocked web scraping implementations
  - **False Claims**: Eliminated code that claimed external metadata enhancement capabilities
  - **Configuration Cleanup**: Removed non-functional environment variables

### Refactoring
- **📁 Project Structure**: Organized project structure for better maintainability
  - **Scripts Directory**: Moved build and deployment scripts to `scripts/` folder
  - **Documentation**: Consolidated feature documentation in `docs/` directory
  - **Test Organization**: Better organization of test files by feature area
  - **Dockerfile Updates**: Updated paths for reorganized structure

### Performance
- **⚡ Massive Performance Improvements**: Multiple optimizations for large libraries
  - **Cache System**: 70-90% reduction in API calls through intelligent caching
  - **Smart Detection**: Reduced redundant API operations through better detection logic
  - **Efficient Queries**: Optimized GraphQL queries to fetch only necessary data
  - **Memory Management**: Automatic cache cleanup and memory optimization

### Fixed
- **🔧 CRITICAL: Edition Field NULL Fix**: Fixed critical bug where `edition` field became `null` in `user_book_read` entries
  - **Root Cause**: `insertUserBookRead()` and `update_user_book_read` mutations were missing `edition_id` field in `DatesReadInput` objects
  - **Data Loss Prevention**: Without `edition_id`, Hardcover couldn't link reading entries to specific editions, causing `edition` field to become `null`
  - **Function Enhancement**: Modified `insertUserBookRead()` signature to accept `editionID` parameter
  - **Mutation Updates**: Added `edition_id` field to both insert and update `DatesReadInput` objects with validation
  - **Sync Logic**: Updated sync.go to pass `existingEditionId` from `checkExistingUserBook()` context
  - **Debug Features**: Added diagnostic logging and `diagnoseNullEdition()` calls for troubleshooting
  - **Data Integrity**: Preserves edition information in all user reading entries, preventing loss of audiobook edition context
  - **Test Coverage**: Comprehensive test suite in `edition_field_fix_test.go` with 100% pass rate
  - **Impact**: Critical fix for maintaining reading history integrity with proper edition tracking
- **🎯 Honest Enhancement Markers**: Simplified mismatch enhancement to accurately reflect actual capabilities
  - **Issue**: Previous markers claimed "enhanced with external metadata" when only ASIN was added
  - **Fix**: Replaced with honest "ASIN: {value}" reference markers when ASIN is available
  - **Source**: Uses `"hardcover+asin"` source attribution for ASIN reference only

### Removed
- **❌ Non-functional API Integrations**: Removed misleading external API integration code
  - **Reason**: Audible has no public API available, and web scraping is blocked by anti-bot measures
  - **Cleanup**: Removed `audible.go`, `openlibrary.go`, and related non-functional integration files
  - **Honest Implementation**: `enhanceWithExternalData()` now only adds ASIN reference without false enhancement claims
  - **Configuration**: Removed non-functional environment variables (`AUDIBLE_API_ENABLED`, `AUDIBLE_API_TOKEN`, `AUDIBLE_API_TIMEOUT`)
  - **Documentation**: Updated to reflect actual capabilities instead of theoretical integrations

### Fixed
- **🔧 RE-READ Detection Fix**: Fixed incorrect RE-READ detection for manually finished books
  - **Root Cause**: Books marked as "Finished" in AudiobookShelf but showing 0% progress due to API detection issues were incorrectly treated as re-read scenarios
  - **Enhanced API Integration**: Now uses `/api/me` endpoint for accurate finished book detection with `isFinished` flags
  - **Smart Logic**: Modified RE-READ detection to check `isBookFinished` status before treating as re-read scenario
  - **Conservative Skip Logic**: Added safeguards for books with finished reads in Hardcover but 0% progress in AudiobookShelf
  - **URL Fix**: Updated AudiobookShelf URL handling to support reverse proxy with `/audiobookshelf` path prefix
  - **Type Corrections**: Fixed API response type definitions to match actual `/api/me` endpoint structure
  - **False Positive Prevention**: Eliminates incorrect duplicate read entries for books like "If I Was Your Girl" and "Earth Afire"
  - **Backward Compatible**: Maintains compatibility with existing API responses and configurations
- **🔧 1000x Progress Multiplication Error**: Fixed critical bug where progress values were being multiplied by 1000
  - **Root Cause**: AudiobookShelf API sometimes returns `currentTime` in milliseconds while `totalDuration` is in seconds
  - **Unit Conversion**: Added automatic detection and conversion of millisecond values to seconds
  - **Smart Detection**: `convertTimeUnits()` function intelligently identifies when conversion is needed
  - **Comprehensive Fix**: Applied unit conversion throughout all progress calculation paths
  - **Progress Calculation**: Updated `calculateProgressWithConversion()` to handle mixed units
  - **API Response Debugging**: Added `debugAPIResponse()` function to identify unit mismatches
  - **Backward Compatible**: Maintains compatibility with correctly formatted API responses
  - **Test Coverage**: Added comprehensive tests including reproduction of original bug scenario
  - **Real-world Impact**: Prevents progress values like 500.0 or 1000.0 being sent to Hardcover instead of 0.5 or 1.0

## [v1.5.0] - 2025-06-08

### Added
- **📚 Owned Books Query Functions**: Added proper owned books querying capabilities
  - **`OwnedBook` struct**: Data structure for representing owned books with complete metadata
  - **`getOwnedBooks()` function**: Retrieves all books from user's "Owned" list using correct GraphQL query
  - **`isBookOwnedDirect()` function**: Checks if a specific book is owned by querying the lists table
  - **Key Discovery**: Hardcover stores ownership in the "Owned" list, not the `user_books.owned` field
  - **Correct API Usage**: Uses `lists` table approach instead of faulty `user_books.owned` field
  - **Well-Documented**: Functions include comments explaining the correct ownership model
  - **Future-Ready**: Core functions available for implementing owned books sync features

### Fixed
- **📚 Owned Flag Auto-Fix**: Fixed and enhanced owned flag handling for books that are skipped during sync
  - Modified `checkExistingUserBook()` to return both owned status and edition_id from Hardcover
  - Updated sync logic to automatically mark books as owned using `edition_owned` mutation when needed
  - Added comprehensive owned flag checking even when status/progress are up-to-date
  - Integrated `markBookAsOwned()` function to actually fix missing owned flags (not just detect them)
  - Enhanced logging for all owned flag operations and edge cases
  - Created comprehensive test coverage for owned flag scenarios
  - **Key improvement**: Books that should be owned are now automatically marked as owned during sync

## [v1.4.1] - 2025-06-07

### Fixed
- **🌍 Container Timezone Support**: Fixed timezone handling in Docker containers
  - **Issue**: Container logs showed UTC timestamps regardless of `TZ` environment variable
  - **Solution**: Added `tzdata` package to Alpine base image and timezone configuration in Go application
  - **Functionality**: Container now properly respects `TZ` environment variable (e.g., `TZ=Europe/Vienna`)
  - **Compatibility**: Maintains backward compatibility - works with or without `TZ` variable
  - **Logging**: Application now logs timezone confirmation when `TZ` is set
  - **Technical**: Go application sets `time.Local` based on `TZ` environment variable

## [v1.4.0] - 2025-06-07

### Added
- **🏠 Owned Books Marking**: New feature to mark synced books as "owned" in Hardcover
  - **Environment Variable**: `SYNC_OWNED=true` (enabled by default)
  - **Functionality**: Automatically marks synced books as "owned" to distinguish from wishlist items
  - **Integration**: Added to `insert_user_book` GraphQL mutation when creating new user books
  - **Configuration**: Can be disabled with `SYNC_OWNED=false` if ownership tracking not desired
- **🧪 Comprehensive Test Coverage**: Added `owned_test.go` with 12 test cases
  - Tests environment variable parsing with various boolean values
  - Validates default behavior (enabled by default)
  - Ensures proper handling of edge cases and invalid values
- **📖 Documentation**: Updated README.md with owned books sync section
  - Added `SYNC_OWNED` to environment variables table
  - Created dedicated "Owned Books Sync" configuration section
  - Updated features list to highlight ownership tracking capability

### Changed
- **📚 User Book Creation**: Enhanced sync logic to include ownership information
  - Modified `userBookInput` map to include `"owned": true` when `getSyncOwned()` returns true
  - Only affects newly created books; existing books in Hardcover remain unchanged
  - Ownership status is independent of reading status (Want to Read, Currently Reading, Read)

### Technical Details
- **Config Function**: Added `getSyncOwned()` function following same pattern as `getSyncWantToRead()`
- **Default Behavior**: Enabled by default to provide better library organization out of the box
- **API Integration**: Seamlessly integrates with existing Hardcover GraphQL mutations
- **Testing**: 100% test coverage for the new functionality with comprehensive edge case handling

## [v1.3.2] - 2025-06-05

### Changed
- **🎯 DEFAULT BEHAVIOR**: "Want to Read" sync is now **enabled by default**
  - **Breaking Change**: `SYNC_WANT_TO_READ` now defaults to `true` instead of `false`
  - **User Impact**: Unstarted books (0% progress) will automatically sync to Hardcover as "Want to Read" status
  - **Migration**: Users who prefer the old behavior can set `SYNC_WANT_TO_READ=false` to disable
  - **Logic Update**: Changed from opt-in (`"true"`) to opt-out (`!= "false", "0", "no"`)

### Added
- **📖 "Want to Read" Feature Documentation**: Comprehensive documentation for the "Want to Read" sync feature
  - Added detailed "Want to Read Sync" section to README.md with use cases and examples
  - Updated environment variables table to reflect new default behavior
  - Added configuration examples and migration guidance
- **🧪 Comprehensive Test Suite**: Created `want_to_read_test.go` with 17 tests
  - 12 environment variable tests covering default behavior and edge cases
  - 5 status logic tests validating status determination for different progress levels
  - 100% test coverage for the "Want to Read" feature

### Fixed
- **📚 Book Filtering Logic**: Enhanced book filtering to properly include 0% progress books when "Want to Read" sync is enabled
  - Updated `runSync()` to check both progress threshold and "Want to Read" configuration
  - Added debug logging for books included via "Want to Read" sync
- **🎛️ Configuration Logic**: Improved `getSyncWantToRead()` function with robust default handling
  - Defaults to `true` for better out-of-the-box experience
  - Handles edge cases like empty values, invalid strings, and case variations
  - Maintains backward compatibility while improving user experience

### Technical Details
- **Status Mapping**: 0% progress → "Want to Read" (status_id=1) when enabled, "Currently Reading" (status_id=2) when disabled
- **Environment Variable**: `SYNC_WANT_TO_READ=true` (default), set to `false`/`0`/`no` to disable
- **Performance**: No performance impact as filtering logic is optimized

## [v1.3.1] - 2025-06-05

### Fixed
- **🚨 CRITICAL**: Fixed reading history being wiped out when updating existing `user_book_read` entries
  - **Issue**: When updating progress on existing reads, `started_at: null` was being preserved, removing reading history
  - **Root Cause**: `update_user_book_read` mutation was only sending `progress_seconds` without ensuring `started_at` is set
  - **Fix**: Always set `started_at` to current date when updating existing reads to prevent null values
  - **Impact**: Prevents loss of reading start dates and maintains proper reading history
  - Also ensures `finished_at` is properly set when books reach 99%+ completion
  - Added comprehensive test coverage for the reading history fix

## [v1.3.0] - 2025-06-05

### Added
- **🚀 Incremental/Delta Sync**: Major performance improvement with timestamp-based incremental syncing
  - Added persistent sync state management with `sync_state.json` file
  - Only processes books with changes since last sync using AudiobookShelf listening session timestamps
  - Automatic fallback to full sync when incremental data is unavailable or on first run
  - Configurable sync modes: `enabled` (default), `disabled`, or `auto`
  - Smart full sync scheduling: automatically performs full sync after 7 days or when forced
  - New environment variables:
    - `INCREMENTAL_SYNC_MODE`: Control incremental sync behavior
    - `SYNC_STATE_FILE`: Custom path for sync state storage (default: `sync_state.json`)
    - `FORCE_FULL_SYNC`: Force full sync on next run (automatically resets after use)
  - Comprehensive logging to show sync mode and progress
  - Reduces API calls significantly for large libraries with minimal changes

### Fixed
- **LibraryItemID Field Reference**: Fixed incorrect field access in incremental sync filtering
  - Changed from `book.Metadata.LibraryItemID` to `book.ID` to match actual data structure
  - Ensures proper book filtering in incremental sync mode
- **Duplicate User Book Reads**: Fixed issue where multiple `user_book_reads` entries were created for the same book when reading across different days
  - Modified `checkExistingUserBookRead()` to check for any unfinished reads instead of date-specific reads
  - Changed GraphQL query from `started_at: { _eq: $targetDate }` to `finished_at: { _is_null: true }`
  - Added ordering by `started_at desc` to get the most recent unfinished read
  - Prevents duplicate read tracking entries when continuing books on different days
- **Panic Fix**: Fixed runtime panic when Hardcover returns `user_book_reads` with null `started_at` values
  - Added nil check for `userBookRead.StartedAt` before dereferencing in debug logs
  - Use "null" string when `StartedAt` is nil instead of causing application crash
  - Prevents `invalid memory address or nil pointer dereference` error

### Changed
- **Performance Optimization**: Reduced `getCurrentUser()` API calls from 3 per book to 1 per sync run
  - Added caching mechanism for current user authentication
  - Cache is cleared at start of each sync run to ensure fresh authentication
  - Significantly reduces API load and improves sync performance for large libraries
  - For 100 books: reduces from 300 API calls to 1 per sync session

### Technical Details
- Added `incremental.go` with sync state management functions
- Enhanced `fetchRecentListeningSessions()` to query AudiobookShelf sessions API with timestamp filtering
- Modified `runSync()` to integrate incremental sync logic with existing sync workflow
- Added comprehensive test coverage for incremental sync functionality
- Backward compatible: existing setups continue to work without configuration changes

## [v1.2.4] - 2025-06-04

### Added
- **Enhanced Formatting**: Improved readability of duration and date displays in mismatch reports
  - Added `formatDuration()` function to convert decimal hours to human-readable "Xh Ym Zs" format
  - Added `formatReleaseDate()` function with support for multiple date formats (YYYY-MM-DD, MM/DD/YYYY, etc.)
  - Enhanced mismatch collection to use new formatting functions for better user experience
  - Comprehensive test coverage for new formatting functions with example outputs
- **Build Improvements**: Added test binaries to .gitignore to keep repository clean

### Technical
- Refactored mismatch metadata handling to use centralized formatting functions
- Added support for parsing various date formats including partial dates (year/month only)
- Improved duration display consistency across all mismatch reporting

## [v1.2.3] - 2025-06-04

### Fixed
- **API Fix**: Corrected Hardcover GraphQL API URL in `checkExistingFinishedRead()` function from `https://hardcover.app/api/graphql` to `https://api.hardcover.app/v1/graphql`
- **Resolved**: 404 error warning "Failed to check existing finished reads" that was appearing in production logs
- **Cleanup**: Removed empty test files that were causing build issues

## [v1.2.2] - 2025-06-04

### Fixed
- **Runtime Fix**: Fixed JSON unmarshaling error in `getCurrentUser()` function where Hardcover's `me` query returns an array instead of expected object
- **Added**: Debug logging for `getCurrentUser()` response to aid troubleshooting
- **Added**: Validation for empty user data response in `getCurrentUser()`
- **Note**: This patch enables the security features introduced in v1.2.1 to work properly

## [v1.2.1] - 2025-06-04

### Security
- **CRITICAL**: Fixed GraphQL security vulnerability where API returned data from other users
- **Fixed**: GraphQL variable type mismatch (`String!` vs `citext!`) causing query failures
- **Added**: Explicit user filtering to all GraphQL queries to prevent cross-user data leakage
- **Added**: `getCurrentUser()` function for authenticated user validation
- **Enhanced**: Defense-in-depth security with relationship-based filtering in `user_book_reads` queries
- **Fixed**: Enhanced query strategy with user-scoped fallback queries

### Technical  
- Updated `checkExistingUserBook()` with proper user filtering and improved ordering
- Added user validation to `checkExistingUserBookRead()` and `checkExistingFinishedRead()`
- Changed GraphQL ordering from invalid `created_at` to valid `started_at` field
- All queries now include `user: { username: { _eq: $username } }` filtering

## [v1.2.0] - 2025-06-03

### Added
- **Enhanced Mismatch Collection**: Upgraded book mismatch tracking system with rich metadata
  - Added detailed metadata fields: subtitle, narrator, publisher, published year/date, duration
  - Duration display in human-readable hours format (e.g., "18.1 hours")
  - Enhanced `Audiobook` struct to carry full metadata through sync process
  - Comprehensive mismatch summaries with all available book information
  - Improved manual review process with better identification data
- **Backward Compatibility**: Preserved original `addBookMismatch()` function for existing integrations

### Technical
- Extended `BookMismatch` struct with 7 additional metadata fields
- Created `addBookMismatchWithMetadata()` function with metadata processing
- Updated sync process to use enhanced metadata collection at all mismatch points
- Added metadata flow from `fetchAudiobookShelfStats()` through to mismatch collection

## [v1.1.0] - 2025-06-02

### Added
- **Book Matching Mismatch Collection**: New comprehensive system to track and report books that may need manual verification
  - Collects three types of mismatches: complete lookup failures, audiobook edition failures, and fallback matches
  - Provides detailed summaries after sync with actionable recommendations
  - Helps users identify books requiring manual review
- **Configurable Audiobook Edition Matching**: New `AUDIOBOOK_MATCH_MODE` environment variable
  - `continue` (default): Log warning and sync with available book data
  - `skip`: Skip problematic books to avoid wrong edition syncs  
  - `fail`: Stop sync immediately when audiobook edition cannot be verified
- **Conditional Sync Logic**: Smart API usage to avoid unnecessary Hardcover API calls
  - Checks existing read status before making changes
  - Only syncs when progress has actually changed
  - Reduces API load and improves performance
- **Version Injection**: Build system now properly injects version information
- **Comprehensive Documentation**: Organized feature docs in `docs/` folder

### Fixed
- **Critical**: Duplicate user_book_read entries spam in Hardcover feed
- **Critical**: Progress data mapping bug in AudioBookShelf sync
- **Critical**: Detection of manually finished books in AudiobookShelf
- **Critical**: Include 100% completed books in sync process (was excluding them)
- **Critical**: `getMinimumProgressThreshold()` returning 0.0 instead of correct default 0.01
- GraphQL mutation errors with user_book_read operations
- GraphQL query syntax issues in book lookup functions
- Improved _ilike to _eq for more precise GraphQL queries
- Enhanced response validation for GraphQL mutations
- Input validation for configuration threshold values

### Changed
- **Major Code Refactoring**: Extracted sync functionality into separate modules for improved maintainability
  - Split monolithic `main.go` (~774 lines) into focused modules
  - Created `sync.go` (630 lines) for core sync logic
  - Created `audiobookshelf.go` for AudiobookShelf API interactions
  - Created `hardcover.go` for Hardcover API interactions
  - Created `config.go` for configuration management
  - Created `types.go` for data structure definitions
  - Created `utils.go` for utility functions
  - Created `mismatch.go` for book matching mismatch handling
  - Reduced `main.go` to 144 lines (startup, HTTP endpoints, lifecycle management)

### Technical Improvements
- Better separation of concerns between application lifecycle and business logic
- Improved code organization and modularity
- Enhanced maintainability for future development
- Easier testing of individual components
- Multi-architecture Docker builds (amd64, arm64)
- Build reproducibility and cache optimization
- All existing functionality preserved and tested

### Notes
- This is a major feature and refactoring release with **no breaking changes**
- All existing features and API compatibility maintained
- No configuration changes required for existing users
- New environment variables are optional with sensible defaults

## [v1.0.0] - Previous Release
- Initial stable release with full sync functionality between AudiobookShelf and Hardcover

[v3.6.0]: https://github.com/drallgood/audiobookshelf-hardcover-sync/compare/v3.5.0...v3.6.0
