# AI Agent Heartbeat Normalization — Implementation Plan

Status: concrete implementation plan
Related: [#964](https://github.com/muety/wakapi/issues/964), [#999](https://github.com/muety/wakapi/issues/999), [alanhamlett's gist](https://gist.github.com/alanhamlett/3c36d1bd260b9cd9147aabbc490252be)

---

## 1. Background and decision

### 1.1 Context

- `(type = app, category = ai coding)` heartbeats are real user↔agent interaction heartbeats (prompt/token activity), not model idle time.
- Commit `21a2d65` (v2.18.0) excluded all of them from duration computation to fix #964 (session IDs as entities, large `unknown` language share).
- That over-corrected #999: excluding them breaks the duration timeline, so real file activity on sparse days is undercounted too.
- Legacy rows have entities like `Claude <session-id>` and empty language/branch.

### 1.2 Why we are not implementing full re-attribution

We initially considered implementing WakaTime-style re-attribution akin to [alanhamlett's gist](https://gist.github.com/alanhamlett/3c36d1bd260b9cd9147aabbc490252be): find the nearest real file heartbeat (left or right within the user's timeout, per project), rewrite the app heartbeat's `type` to `file`, copy entity/project/language/branch from the anchor, and persist the rewrite.

We decided against that for now in favor of a much simpler approach:

- Keep `(app, ai coding)` heartbeats as `type = app` / `category = ai coding`, and **count them in durations again** (with a narrowed exclusion for legacy un-migrated rows, see §2.4).
- Always stamp their entity with a single constant (`Unassigned AI agent session`).
- Fill their `language` and `branch` fields when empty by **forward-filling** from the latest anchor within the user's heartbeat timeout, matching on project only.
- Keep the existing client placeholder mechanism (`fillPlaceholders`) untouched; this is a separate, service-level mechanism that only applies to `(app, ai coding)` heartbeats.

Known, accepted limitations of the chosen approach:

- **(a) Forward-fill only:** only an anchor at or before the heartbeat's timestamp is used. There is no right/future attribution and no retroactive correction; heartbeats before the first file anchor (or beyond the timeout) remain empty/`unknown`.
- **(b) No attribution by entity:** agent time is not attributed to the (allegedly) edited file entity. It is counted under the generic entity `Unassigned AI agent session`; in normal (entity-ignored) summaries it may merge with agent file-edit heartbeats into one duration group when the remaining metadata matches (see §2.5).

Everything in the former draft plan (anchored re-attribution, rewrite events, coalescing orchestration, etc.) is superseded by this document.

---

## 2. Core semantics

### 2.1 Definitions

- **AI heartbeat:** `type == app` and `category` equals `ai coding` (case-insensitive comparison).
- **Normalized AI heartbeat:** an AI heartbeat whose entity is the constant `Unassigned AI agent session`. New live/import AI heartbeats are normalized before or after insertion; legacy un-migrated rows are not.
- **Anchor:** an eligible source for language/branch metadata:
  - any `type == file` heartbeat, or
  - an already normalized AI heartbeat (`type == app`, `category == ai coding`, `entity == Unassigned AI agent session`).
- **Anchor key:** `(userID, project)`, exact string match including the empty project.
- **Timeout:** `user.HeartbeatsTimeout()`.
- **Constant:** in `models/heartbeat.go`, e.g.
  ```go
  // UnassignedAIAgentSessionEntity is the entity assigned to (app, ai coding) heartbeats.
  const UnassignedAIAgentSessionEntity = "Unassigned AI agent session"
  ```

### 2.2 Normalization rule

For each AI heartbeat, in chronological order `(time ASC, id ASC; on equal time, file heartbeats before AI heartbeats)`:

1. Always set `Entity = models.UnassignedAIAgentSessionEntity`.
2. Find the latest anchor with the same `(userID, project)` satisfying:
   - `anchor.Time <= hb.Time`
   - `hb.Time - anchor.Time <= timeout` (equality accepted)
3. If an anchor exists:
   - if `hb.Language == ""`, copy `anchor.Language`;
   - if `hb.Branch == ""`, copy `anchor.Branch`.
   - Non-empty client-provided values are never overwritten.
4. Do not modify any other fields: `Type` stays `app`, `Category` stays `ai coding`, and `Project`, `Editor`, `AIModel`, `OperatingSystem`, `Machine`, `UserAgent`, `Time`, AI token/prompt/session fields, etc. remain untouched.
5. A normalized AI heartbeat is itself an anchor for subsequent heartbeats. This chains the forward-fill through a continuous agent session (consecutive gaps within `timeout`), even beyond `timeout` since the last file heartbeat.
6. Equal-timestamp tie-breaking: a file heartbeat is preferred over/processed before an AI heartbeat at the same timestamp.

Notes:

- Only empty strings count as empty (`""`). Do not special-case `"unknown"`.
- Do not store placeholder strings (`<<LAST_LANGUAGE>>`, etc.); normalization resolves values directly or leaves them empty.
- Normalization is idempotent: running it again over the same data changes nothing.
- **`Hash` is never recomputed or modified.** Callers compute the hash from the original payload before insertion; stored rows keep their original hash during batch rewrites so client retries and re-imports still deduplicate. Add a brief comment where relevant, e.g.:
  ```go
  // Keep Hash untouched: it is the dedup key derived from the original client payload.
  ```

### 2.3 Old `fillPlaceholders` stays separate

The existing request-scoped `fillPlaceholders` in `routes/api/heartbeat.go` continues to handle client-sent placeholders (project/language/branch). AI normalization runs later in `HeartbeatService` and only fills fields that are still empty. Do not inject placeholder tokens for AI heartbeats.

### 2.4 Narrowed exclusion while legacy rows exist

- Legacy `(app, ai coding)` rows with entities other than `Unassigned AI agent session` (e.g. `Claude <uuid>`) must remain excluded from durations until the one-off migration (Phase 3) normalizes them.
- New/normalized rows (`entity == UnassignedAIAgentSessionEntity`) are included in durations again.
- Implement the exclusion check in Go rather than extending the SQL exclusion builder:
  ```go
  // Keep excluding legacy un-migrated (app, ai coding) heartbeats (see #999).
  func (h *Heartbeat) IsExcludedFromDurations() bool {
      return h.Type == HeartbeatTypeApp &&
          strings.EqualFold(h.Category, HeartbeatCategoryAiCoding) &&
          h.Entity != UnassignedAIAgentSessionEntity
  }
  ```
- Skip excluded heartbeats at the very beginning of the `DurationService.getLive` loop, before any duration state/counting is updated. This preserves the previous timeline behavior (excluded rows do not bridge gaps).
- The old `models.ExcludeFromDurations`, `HeartbeatExclusionFilter`, and SQL `StreamWithinExcludingHeartbeats` plumbing can be removed if no other callers remain (update interfaces, mocks, and tests).

### 2.5 Duration grouping interaction

In `services/duration.go`, add a brief comment near the grouping logic explaining that `(app, ai coding)` and `(file, ai coding)` heartbeats may end up in the same duration group when their remaining metadata matches (as entity is ignored in normal summaries), and that this is reasonable because the app heartbeat inherits language/branch from a nearby anchor within the timeout and represents the same agent activity. In project-details mode (`includeEntities`), `Entity` is part of the group hash, so `Unassigned AI agent session` stays a separate entity group by design.

---

## 3. Phase 1 — Live normalization and duration counting

Scope: live HTTP ingestion, core normalization logic, anchor lookup/cache, duration inclusion. Imports and existing rows are handled in Phases 2 and 3 respectively.

### 3.1 Models

- Add `UnassignedAIAgentSessionEntity`, `IsAIHeartbeat()`, `IsNormalizedAIHeartbeat()` (or equivalent helper), and `IsExcludedFromDurations()` (with the `#999` comment above).
- Add a pure, side-effect-free normalization helper in the service layer (`services/heartbeat.go`), operating on a slice of heartbeats plus seed anchors. Keep it slice-based rather than channel/generator-based: callers already bound work by request batch or bounded chunks, so a slice keeps ordering, change detection, and testing simple without goroutine/channel lifecycle overhead.
  - Input: heartbeats (mutated or copied), seed anchors keyed by `(userID, project)`, and timeout per user.
  - Sorts/treats heartbeats deterministically in chronological order with file-before-AI tie-breaking for equal timestamps.
  - Applies §2.2 to every AI heartbeat and updates the anchor map with each file/normalized-AI heartbeat.
  - Reports which heartbeats changed (`Entity`/`Language`/`Branch`) and returns the resulting anchor map.
  - Handles mixed users/projects and exact empty-project matching.
- Remove `ExcludeFromDurations` / `HeartbeatExclusionFilter` if replaced by the Go filter, and add a shared WakaTime origin constant if needed to avoid an import cycle when skipping imports in §3.3.

### 3.2 Repository

- Add a generic repository method (anchor-specific query logic stays in `HeartbeatService`), e.g.:
  ```go
  func (r *HeartbeatRepository) GetLatestByUserWithin(userID string, filterMap map[string][]string, from, to time.Time) (*models.Heartbeat, error)
  ```
  - Inclusive bounds `time >= from AND time <= to` (zero bounds unbounded); exact filter matching including empty project via `IN (?)`.
  - Order by `time DESC, id DESC LIMIT 1`.
  - Expose through `repositories.IHeartbeatRepository` and regenerate mocks.
  - `HeartbeatService` resolves an anchor by querying the latest file heartbeat and the latest normalized AI heartbeat (type `app`, entity constant) with this method and picking the newer one (file preferred on ties).
- Remove `StreamWithinExcludingHeartbeats` if no longer used; update repository tests and interface/mocks.

### 3.3 Live path in `HeartbeatService`

- Add a running anchor cache in `HeartbeatService`:
  - Key: `(userID, project)`; value: anchor timestamp, language, branch (minimal struct).
  - Positive entries: e.g. TTL 24h; they are still validated against the heartbeat timestamp/timeout before use.
  - Negative entries (no anchor in range): short TTL (e.g. 1 minute) to avoid repeated DB queries for projects without file anchors; invalidated/overwritten as soon as a new anchor is inserted.
  - Thread-safe (mutex or `ttlcache`, consistent with existing caches); bounded/expiring.
- Integrate normalization into both `HeartbeatService.Insert` and `HeartbeatService.InsertBatch`:
  - Keep caller-provided `Hash` untouched. In `InsertBatch`, deduplicate by `Hash`, `Sanitize`, then normalize before entity cache updates, persistence, and `notifyBatch`. In `Insert`, normalize before persistence/cache update.
  - Skip heartbeats with WakaTime import origin (`Origin == "wakatime"`) in Phase 1; imports are handled explicitly in Phase 2 because their stream arrives in arbitrary day order. (Use a shared origin constant without creating an import cycle.)
  - For each AI heartbeat, use the running cache:
    - Valid hit: `anchor.Time <= hb.Time` and `hb.Time - anchor.Time <= timeout` → apply metadata without querying the DB.
    - Miss, cached anchor newer than `hb.Time` (out-of-order/replay), or cached anchor older than timeout → query `GetLatestByUserWithin` for `[hb.Time - timeout, hb.Time]`. Update the cache with the result only if it is newer than the cached anchor; on empty result set/refresh the short-TTL negative entry as appropriate. Never overwrite a newer cached anchor with an older query result.
  - Process an incoming batch in chronological order (using a temporary local anchor map seeded from the cache/DB) so earlier file or resolved-AI heartbeats in the same batch can anchor later AI heartbeats. After successful persistence, merge the batch's resulting anchors into the running cache (only if newer). On insert failure, do not commit cache updates or publish events.
  - Timeout comes from `hb.User.HeartbeatsTimeout()` (fall back safely to the default timeout if `User` is nil in tests/direct callers).
- Ensure insertion-time cache updates (`updateEntityUserCacheByHeartbeat`) and `EventHeartbeatCreate` consumers see the already-normalized entity/language/branch.

### 3.4 `DurationService`

- In `getLive`, stream raw heartbeats (`StreamAllWithinRaw`) and skip `hb.IsExcludedFromDurations()` before creating the duration/updating `latest`/counts/entity heuristics.
- Add the brief merging comment described in §2.5.
- Update `services/duration_test.go` (including the existing TODO around `ai coding` + editor/model combinations) and remove/adjust tests for the old exclusion filter.

### 3.5 Phase 1 tests

Keep tests minimal — cover the core behavior, not every edge case.

- Pure helper: entity stamped; empty language/branch filled from preceding anchor within timeout (including chaining through normalized AI heartbeats); non-empty values preserved; future anchors ignored; `Hash` unchanged.
- Repository: generic latest-heartbeat lookup respects filters/bounds.
- Live service: cache miss/hit and in-batch anchor chaining; WakaTime-origin heartbeats skipped in Phase 1.
- Duration: normalized AI heartbeats count/bridge gaps; legacy session-ID rows remain excluded.

---

## 4. Phase 2 — Import normalization

Purpose: WakaTime/Wakapi importers stream heartbeats in batches (legacy heartbeat importer fetches days concurrently), so live insertion order is not a reliable chronological order for forward-fill. Import normalization must run over all inserted heartbeats after insertion and before the import's existing summary regeneration.

### 4.1 Batch normalization API

- Add a reusable batch method on `HeartbeatService` (and interface/mocks), e.g.:
  ```go
  // NormalizeAIHeartbeats normalizes existing (app, ai coding) heartbeats of a user
  // in [from, to) using forward-fill anchors, updating only changed rows.
  // Returns the number of changed heartbeats.
  //
  // Side effect: invalidates/refreshes affected heartbeat caches for the user.
  func (srv *HeartbeatService) NormalizeAIHeartbeats(user *models.User, from, to time.Time) (int, error)
  ```
- Guard clauses: return `0, nil` if `user == nil` or `!to.After(from)`. Resolve the timeout via `user.HeartbeatsTimeout()` with a safe fallback to `models.DefaultHeartbeatsTimeout`.
- Reuse the same pure normalization helper (`ReattributeAIHeartbeats`) and timeout/forward-fill semantics as Phase 1. Extend its deterministic ordering (and the seed ordering below) to `(time ASC, file-before-AI, id ASC)`.
- **Seeding the overlap window (private implementation detail):**
  - Fetch the overlap window `[from - timeout, from)` with the generic repository query described in §4.2.
  - Sort rows chronologically with file-before-AI tie-breaking and build a per-project anchor map, including only rows that are valid anchors: `type == file` or already normalized AI heartbeats (`IsNormalizedAIHeartbeat()`). Unnormalized legacy AI rows in the overlap window must neither be rewritten nor used as anchors.
  - Keep this as a private helper/loop inside `NormalizeAIHeartbeats`; do not export a separate `SeedAIAnchors` API.
  - Do not simply include the overlap window in the update pass: that would allow legacy unnormalized AI rows to act as anchors and would rewrite rows outside `[from, to)`.
- **Chunked processing of `[from, to)`:**
  - Iterate the range in bounded 24h time chunks (`aiNormalizationChunkSize = 24 * time.Hour`) with a simple half-open `[chunkFrom, chunkTo)` loop (no generator needed). This keeps equal-timestamp rows together, avoiding split tie-breaking across chunks.
  - Fetch candidates via the generic repository query, run `ReattributeAIHeartbeats(chunk, anchors, timeout)`, and carry the returned anchor map across chunks so forward-fill chains across chunk boundaries.
  - Materialize each chunk before updating (no updating while iterating an open result set). Compare normalized rows against originals by ID and collect only changed AI heartbeats within `[from, to)` (where `Entity`, `Language`, or `Branch` differs).
  - Persist changed rows by updating **explicit columns only**: `entity`, `language`, `branch`.
  - Preserve `Hash`, timestamps, AI fields, non-empty language/branch values, and all other columns.
  - On repository error, stop and return the partial count plus error; rows remain idempotent on retry.
- Idempotent: a second run changes no rows.
- **Cache invalidation** (after persisting changes, including on partial failure once writes may have happened):
  - `entity_set_*` caches for summary types language, branch, and entity;
  - latest heartbeat user cache and latest heartbeat project caches for touched projects;
  - running anchor-cache entries (`AIAnchorKey{UserID, Project}`) for touched projects.
  - Document this side effect in the method comment. Counts and first/last-user caches are unaffected because timestamps and row counts do not change.

### 4.2 Repository and performance

- The notion of an "AI heartbeat" stays in the service layer; repository methods must remain generic.
- **No new candidate query method is required.** Reuse the existing generic `GetAllWithinByFilters()` with:
  ```go
  map[string][]string{
      "type": {models.HeartbeatTypeFile, models.HeartbeatTypeApp},
  }
  ```
  - This fetches file and app heartbeats for the user in half-open `[from, to)`, ordered by time.
  - The service filters/normalizes only AI heartbeats; non-AI app rows are ignored.
  - Query cost is bounded by the user's heartbeats within each 24h chunk, and `idx_time_user_project_lang` supports the user/time range seek. The extra `type IN` residual filter barely reduces rows (most rows are file heartbeats) and does not justify a new index or AI-specific SQL.
  - If profiling later shows the generic query or chunk count is a bottleneck, optimize with a generic OR-filter query rather than leaking AI semantics into the repository.
- Add one generic batch update method to `repositories/heartbeat.go` (and expose through `repositories.IHeartbeatRepository` and mocks):
  ```go
  // UpdateColumnsBatch updates only the explicitly listed columns for the given
  // heartbeats, keyed by (id, user_id). Other columns remain untouched.
  func (r *HeartbeatRepository) UpdateColumnsBatch(heartbeats []*models.Heartbeat, columns ...string) error
  ```
  - Chunk rows with `slice.Chunk` (already used in `repositories/base.go`; suitable: preserves order, creates fresh sub-slices, handles non-positive sizes) and wrap each chunk in a transaction.
  - Update each row by `(id, user_id)` using `Select(columns).Updates(hb)` or an explicit map built from the requested columns; never use `Save()`.
  - Ensure selected zero-value fields (e.g. empty strings) are written; verify in a repository test.
  - Service call: `UpdateColumnsBatch(changed, "entity", "language", "branch")`.

### 4.3 Prerequisite: make insert-time entity cache updates synchronous

- Currently `Insert`/`InsertBatch` call `go srv.updateEntityUserCacheByHeartbeat(hb)`, and `updateEntityUserCacheByHeartbeat` spawns another goroutine per field. During imports, these can still run after `InsertBatch` returns and re-add pre-normalized entity/language/branch values after post-import cache invalidation.
- Make these updates synchronous:
  - remove the outer `go` in `Insert` / `InsertBatch`;
  - remove the inner per-field `go`s in `updateEntityUserCacheByHeartbeat`.
- Performance impact is negligible and likely positive: each heartbeat only does in-memory `ttlcache.Get` calls plus short guarded set updates when cache entries exist; this is tiny compared to DB insertion and removes ten goroutines per heartbeat.
- Keep `go srv.notifyBatch(...)` unchanged.

### 4.4 Import flow integration

- In `routes/settings.go` import handler (`actionImportWakatime`), track the earliest and latest `hb.Time` streamed during the import using the zero values of `minImported` / `maxImported` (no separate `importedAny` flag):
  ```go
  if minImported.IsZero() || t.Before(minImported) {
      minImported = t
  }
  if maxImported.IsZero() || t.After(maxImported) {
      maxImported = t
  }
  ```
  Skip normalization when `minImported.IsZero()`.
- Extract the post-import handling into a small testable helper, e.g. `finalizeImport(user, r, minImported, maxImported)`.
- After all import batches are inserted and **before** calling the existing `h.regenerateSummaries(user)` (inside the existing `tryLockAggregation` flow), call:
  ```go
  h.heartbeatSrvc.NormalizeAIHeartbeats(user, minImported, maxImported.Add(time.Millisecond))
  ```
  Use `+1ms` because `CustomTime` stores millisecond precision and the range is half-open `[from, to)`. Log an error and continue to summary regeneration if normalization fails (matching existing import failure behavior); otherwise log the changed count.
- `regenerateSummaries` already clears summaries and fully regenerates durations, and the server's import flow locks aggregation, so no new event-bus rewrite event is needed for imports. The batch method's own heartbeat cache invalidation covers the insert-time cache updates made with pre-normalized values.
- Works regardless of import stream order and covers both WakaTime and Wakapi-to-Wakapi/raw imports.

### 4.5 Phase 2 tests

Keep tests minimal — cover the core mechanism only.

- Repository: one `UpdateColumnsBatch` test verifies only the requested columns change (including writing an empty string) while `hash`, timestamps, and AI fields remain untouched.
- Service: one `NormalizeAIHeartbeats` test covering the core flow — seed anchor from the overlap window, out-of-order rows in `[from, to)`, only changed AI rows persisted with normalized fields, returned count, and relevant cache invalidation. Existing pure-helper tests cover forward-fill/chaining/hash preservation.
- Routes: one focused `finalizeImport` test verifies normalization is called with `maxImported + 1ms` before summary regeneration when heartbeats were imported, and skipped when timestamps are zero.

---

## 5. Phase 3 — One-off historical migration

Purpose: normalize pre-existing legacy `(app, ai coding)` rows (session-ID entities, empty language/branch) so they are included under the narrowed exclusion and cleaned up. Runs offline on server startup before any new ingestion can happen.

### 5.1 Migration mechanics

- Add `migrations/20261223_normalize_ai_heartbeats.go`, registered via `registerPostMigration` with `background: false` (runs after schema migrations, blocking startup until complete) and migration name `20261223-normalize_ai_heartbeats`, guarded by `hasRun` / `setHasRun`.
- Do not start service goroutines or rely on in-memory caches; operate directly on `*gorm.DB`. Reuse `services.ReattributeAIHeartbeats` directly (no import cycle: `migrations` is only imported by `main.go` and `services` does not import `migrations`).
- Make it rerunnable/idempotent: only stamp entity/fill empty fields, never overwrite non-empty values; set the migration marker only after full success. On any error return it (migration runner aborts startup) and leave the marker unset; partial writes are safe to retry.
- Extract the migration body into an unexported helper (e.g. `normalizeLegacyAIHeartbeats(db) (int, error)`) so it can be tested directly and idempotency can be verified without relying only on the marker.

### 5.2 Algorithm

- Collect affected user IDs with one query:
  ```go
  db.Model(&models.Heartbeat{}).
      Where("type = ? AND category = ?", models.HeartbeatTypeApp, models.HeartbeatCategoryAiCoding).
      Distinct("user_id").
      Pluck("user_id", &userIDs)
  ```
  Category casing can be assumed lower-case (`ai coding`); this query is one full scan of the heartbeats table, which is acceptable for a one-off startup migration.
- For each user, load only `id` and `heartbeats_timeout_sec` from `users`; resolve timeout with fallback to `models.DefaultHeartbeatsTimeout`. If the user row is missing (orphaned heartbeats), log a warning and skip.
- Determine earliest and latest AI heartbeat timestamps for the user with two small `Select("time")` queries ordered `time ASC` / `time DESC` (avoids `MIN/MAX` return-type differences between SQLite/MySQL/Postgres when scanning into `CustomTime`).
- Compute the processing range `from = earliestAI - timeout` (older file anchors cannot be within timeout of any AI heartbeat) through `latestAI` inclusive. Convert to a half-open loop end `to = latestAI + 1ms` because `CustomTime` stores millisecond precision.
- Iterate the range in bounded half-open time windows of 24h:
  ```go
  for windowFrom := from; windowFrom.Before(to); {
      windowTo := windowFrom.Add(24 * time.Hour)
      if windowTo.After(to) {
          windowTo = to
      }
      // query candidates in [windowFrom, windowTo), normalize, update changed rows
      windowFrom = windowTo
  }
  ```
  Time-window pagination (rather than `LIMIT/OFFSET` or row-keyset pagination) avoids `OFFSET` scans, uses the `(user_id, time, ...)` index for a range seek on `idx_time_user_project_lang`, bounds memory to roughly one day of a user's rows, and keeps all rows with equal timestamps in the same chunk so file-before-AI tie-breaking remains correct. No dialect-specific SQL is needed; comparisons use `models.CustomTime` parameters (required because SQLite stores heartbeats' `time` as Unix epoch milliseconds, while MySQL/Postgres store timestamp columns).
- Candidate query per chunk (select only needed columns to reduce I/O and memory on large tables):
  ```go
  db.Model(&models.Heartbeat{}).
      Select("id", "user_id", "entity", "type", "category", "project", "branch", "language", "time").
      Where("user_id = ?", userID).
      Where("time >= ? AND time < ?", models.CustomTime(windowFrom.Local()), models.CustomTime(windowTo.Local())).
      Where("(type = ? OR (type = ? AND category = ?))", models.HeartbeatTypeFile, models.HeartbeatTypeApp, models.HeartbeatCategoryAiCoding).
      Order("time ASC").
      Order("id ASC").
      Find(&candidates)
  ```
- Run `services.ReattributeAIHeartbeats(candidates, anchors, timeout)` and carry the returned per-project anchor map across chunks (file anchors and normalized AI heartbeats, exact project matching, timeout equality accepted, file-before-AI on equal timestamps). Start with an empty anchor map; the first window begins at `earliestAI - timeout`, so its preceding file heartbeats seed anchors naturally.
- Materialize each chunk before updating (never update while an open result set is iterating, especially on SQLite). Compare normalized AI rows against originals by ID; collect only rows where `Entity`, `Language`, or `Branch` changed. Log per-chunk debug counts (`user_id`, chunk from/to, candidates, changed).
- Batch-update changed rows in explicit column updates, chunked by 1024 rows with one transaction per chunk:
  ```go
  db.Model(&models.Heartbeat{}).
      Where("id = ? AND user_id = ?", hb.ID, hb.UserID).
      Updates(map[string]any{
          "entity":   hb.Entity,
          "language": hb.Language,
          "branch":   hb.Branch,
      })
  ```
  Using an explicit map (rather than `Save`) guarantees only those columns are written and that empty strings are persisted, while `hash`, timestamps, `created_at`, AI fields, etc. remain untouched on all dialects.
- Do **not** regenerate durations/summaries inside the migration; in-memory caches are empty because this runs at startup.

### 5.3 Logging

- Migration start: log affected user count (`slog.Info`).
- Per user, before processing: log `user_id`, processing range `from`/`to` (formatted, e.g. RFC3339), resolved timeout, and elapsed time after completion with total changed rows (`slog.Info`). This keeps track of which user is being migrated over which historical date range.
- Per chunk: `slog.Debug` with user, chunk range, candidate and changed counts.
- On failure: log `slog.Error` with `user_id`, range, and error, then return wrapped error so startup fails visibly; migration marker stays unset.
- On completion: `slog.Info` with total users/changed count and elapsed time; include a reminder that affected users should run **Settings → Regenerate summaries**.

### 5.4 Rollout / derived data

- Previously legacy rows were excluded, and now they become normalized and included (with language/branch filled and generic entity). Existing persisted durations and summaries are therefore stale for users with such history.
- Document that affected users should run **Settings → Regenerate summaries** after upgrading; that action clears summaries and performs a full duration regeneration. Old values remain until then (lazy/incremental updates alone will not rewrite all historical durations).
- Because migration runs offline at startup before ingestion, no event-based invalidation or concurrency handling is required.

### 5.5 Phase 3 tests

- One SQLite migration integration test (following repository SQLite test setup with `config.Empty()`/`config.Set`): legacy session-ID row gets the constant entity and filled empty language/branch from a preceding file anchor; `hash`, timestamps, and AI fields stay unchanged; second run is a no-op (also verify rerun after removing the marker leaves the row unchanged, proving helper idempotency).

---

## 6. Out of scope / non-goals

- No nearest-file re-attribution, no rewriting `type` to `file`, no file-entity attribution, no right-side/future attribution, no retroactive correction.
- No backfill of `AISession` from legacy entity strings.
- No new event-bus rewrite events or lifecycle invalidation framework for the migration/import batch path beyond the existing import regeneration and heartbeat cache invalidation.
- No periodic/cron normalization safety net.
- Existing `fillPlaceholders` semantics for client-sent placeholders remain unchanged.

---

## 7. Touchpoints

| Area | Files |
|---|---|
| Constants/helpers | `models/heartbeat.go` |
| Pure normalization helper | `services/heartbeat.go` |
| Anchor query (Phase 1) + generic batch column update (Phase 2) | `repositories/heartbeat.go`, `repositories/repositories.go`, mocks |
| Live normalization, anchor cache, batch normalizer, cache invalidation | `services/heartbeat.go`, `services/services.go`, mocks |
| Duration inclusion and merge comment | `services/duration.go` |
| Import integration | `routes/settings.go` |
| Historical migration | new file in `migrations/`, shared helper reuse |
| Tests | `models/heartbeat_test.go`, `repositories/heartbeat_test.go`, `services/heartbeat_test.go`, `services/duration_test.go`, `routes/settings_test.go`, migration test |

---

## 8. Decision log

| Date | Decision |
|---|---|
| 2026-12-21 | Use simple normalization instead of anchor-based file re-attribution; known limitations: forward-fill only and no file-entity attribution. |
| 2026-12-21 | Keep `(app, ai coding)` as `app`; stamp constant entity `Unassigned AI agent session`; fill empty language/branch only. |
| 2026-12-21 | Anchors are file heartbeats or already normalized AI heartbeats; 1:1 timeout lookback, forward-fill only, exact project-level matching (including empty project). |
| 2026-12-21 | Never recompute `Hash`; normalization happens after caller hashing for live path and preserves hash on batch updates. |
| 2026-12-21 | Keep legacy session-ID rows excluded via Go-side filter (`entity != constant`, see #999); new normalized rows count in durations again. |
| 2026-12-21 | Live path uses running per-(user, project) anchor cache with short-TTL negative caching and DB fallback on misses/invalid hits. |
| 2026-12-21 | Imports are normalized in a separate post-import batch pass before the existing `regenerateSummaries`; historical backfill is a separate synchronous startup migration followed by manual summary/duration regeneration. |
| 2026-12-23 | Phase 2 repository stays generic: reuse `GetAllWithinByFilters` with file/app type filter and add generic `UpdateColumnsBatch(heartbeats, columns...)`; AI semantics remain in the service layer. |
| 2026-12-23 | Phase 2 seeding is a private detail of `NormalizeAIHeartbeats` (overlap window anchors) rather than an exported helper; chunk processing uses a plain 24h time-window loop and `slice.Chunk` only for repository batch updates. |
| 2026-12-23 | Phase 2 makes insert-time entity cache updates synchronous to avoid racing post-import invalidation; the in-memory operations are cheap compared to DB inserts. |
| 2026-12-23 | Phase 2 import range tracking reuses zero-value `minImported`/`maxImported` timestamps; tests cover only the core update, normalization, and import-ordering behavior. |
| 2026-12-23 | Phase 3 migration uses bounded 24h half-open time windows ordered by `(time, id)` with `CustomTime` parameters and minimal column selection for large heartbeats tables; equal timestamps stay within one chunk to preserve tie-breaking. |
| 2026-12-23 | Phase 3 updates changed rows with explicit `entity`/`language`/`branch` column maps in 1024-row transaction batches, never `Save()`; `hash`, timestamps, and AI fields remain untouched across all DB dialects. |
| 2026-12-23 | Phase 3 logs per-user `user_id` plus from/to range (INFO), chunk progress counts (DEBUG), failures with context (ERROR), and completion summary; marker is set only after full success. |
