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
  func (srv *HeartbeatService) NormalizeAIHeartbeats(user *models.User, from, to time.Time) (int, error)
  ```
- Implementation reuses the same pure normalization helper and timeout/forward-fill semantics as Phase 1:
  - Process the range in bounded chronological chunks (e.g. 24h) using keyset/time-ordered queries; carry the per-project anchor map across chunks and seed the first chunk with the latest anchors from `[from - timeout, from)` per project (or fetch candidate anchors in that overlap window).
  - Fetch only anchor/AI candidate rows (`type = file OR AI heartbeat`) in chronological `(time, id)` order to bound memory/work; do not update while iterating an open result set (materialize chunks, then update).
  - Stamp entity always; fill empty language/branch only; preserve `Hash`, timestamps, AI fields, and all other columns.
- Repository: add a batch update method that updates **explicit columns only**: `entity`, `language`, `branch`. Do not use `Save()` and do not modify `hash`, `created_at`, AI fields, etc. Update in chunks/transactions.
- Idempotent: a second run changes no rows.
- Invalidate/refresh HeartbeatService's own affected caches for the user (`entity_set_*`, latest-heartbeat caches, and any running anchor-cache entries that could be stale) after persisting changes, because these rows were inserted with pre-normalization values shortly before. The method should document this side effect.

### 4.2 Import flow integration

- In `routes/settings.go` import handler (`actionImport`), track the earliest and latest `hb.Time` streamed during the import.
- After all import batches are inserted and **before** calling the existing `h.regenerateSummaries(user)` (inside the existing `tryLockAggregation` flow), call `heartbeatSrvc.NormalizeAIHeartbeats(user, minImported, maxImported)`; skip if no heartbeats were imported.
- `regenerateSummaries` already clears summaries and fully regenerates durations, and the server's import flow locks aggregation, so no new event-bus rewrite event is needed for imports. The batch method's own heartbeat cache invalidation covers the insert-time cache updates made with pre-normalized values.
- Works regardless of import stream order and covers both WakaTime and Wakapi-to-Wakapi/raw imports.

### 4.3 Phase 2 tests

Keep tests minimal.

- Batch method: out-of-order/imported rows normalized in chronological order using a seed anchor; only `entity`/`language`/`branch` updated; rerun is a no-op.
- Import flow: normalization is invoked before `regenerateSummaries`.

---

## 5. Phase 3 — One-off historical migration

Purpose: normalize pre-existing legacy `(app, ai coding)` rows (session-ID entities, empty language/branch) so they are included under the narrowed exclusion and cleaned up. Runs offline on server startup before any new ingestion can happen.

### 5.1 Migration mechanics

- Add a new synchronous migration in `migrations/` registered via `registerPostMigration` with `background: false` (runs after schema migrations, blocking startup until complete), guarded by `hasRun` / `setHasRun`.
- Do not start service goroutines or rely on in-memory caches; operate directly on `*gorm.DB`. Reuse the shared pure normalization helper (without import cycles).
- Make it rerunnable/idempotent: only stamp entity/fill empty fields, never overwrite non-empty values; set the migration marker only after full success.

### 5.2 Algorithm

- Iterate users that have `(app, ai coding)` heartbeats (at minimum; skip others quickly).
- For each user, load the user's heartbeat timeout.
- Determine the earliest AI heartbeat timestamp for the user; candidate processing only needs to start at `earliestAI - timeout` (older file anchors cannot be within timeout of any AI heartbeat). Fetch candidates (`type = file OR AI heartbeat`) in bounded chunks ordered by `(time, id)` using keyset/time pagination; include the initial overlap window to seed anchors.
- Run the same forward-fill normalization pass, carrying the per-project anchor map across chunks (file anchors and already-normalized AI heartbeats, exact project matching, timeout equality accepted, file-before-AI on equal timestamps).
- Batch-update changed rows with explicit columns `entity`, `language`, `branch` in transactions; never change `hash`, `created_at`, AI fields, etc. Avoid iterating open result sets while updating (especially for SQLite): materialize each chunk, then update.
- Do **not** regenerate durations/summaries inside the migration; in-memory caches are empty because this runs at startup.

### 5.3 Rollout / derived data

- Previously legacy rows were excluded, and now they become normalized and included (with language/branch filled and generic entity). Existing persisted durations and summaries are therefore stale for users with such history.
- Document that affected users should run **Settings → Regenerate summaries** after upgrading; that action clears summaries and performs a full duration regeneration. Old values remain until then (lazy/incremental updates alone will not rewrite all historical durations).
- Because migration runs offline at startup before ingestion, no event-based invalidation or concurrency handling is required.

### 5.4 Phase 3 tests

- One SQLite migration integration test: legacy session-ID row gets the constant entity and filled empty language/branch from a preceding file anchor; `hash`/AI fields stay unchanged; rerun is a no-op.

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
| Anchor query + batch column update | `repositories/heartbeat.go`, `repositories/repositories.go`, mocks |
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
