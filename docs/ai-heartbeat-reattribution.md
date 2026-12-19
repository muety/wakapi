# AI Agent Heartbeat Re-attribution — Implementation Plan

Status: draft for review
Related: [#964](https://github.com/muety/wakapi/issues/964), [#999](https://github.com/muety/wakapi/issues/999), [alanhamlett's re-attribution gist](https://gist.github.com/alanhamlett/3c36d1bd260b9cd9147aabbc490252be)

---

## 1. Background

### 1.1 How Wakapi derives statistics

- Incoming heartbeats are stored as-is in the `heartbeats` table. Each row has a `type` (`file`, `domain`, `url`, `event`, `app`), a `category` (e.g. `coding`, `ai coding`), an `entity`, project, language, editor, AI model, AI session metadata, etc.
- **Durations** are computed from heartbeats (`services/duration.go`): consecutive heartbeats closer than the user's heartbeat timeout are merged into one duration; a duration carries the project/language/editor/etc. of its first heartbeat and a "most prominent entity" heuristic.
- **Summaries** are computed from durations (`services/summary.go`). Dashboard totals *and heartbeat counts* therefore derive from durations (`Durations.TotalNumHeartbeats()`), not from the raw heartbeat count.
- Relaying to WakaTime happens in middleware **before** the handler, i.e. before storage. Rewriting stored heartbeats therefore does not affect what has already been relayed.
- Heartbeat deduplication uses `Heartbeat.Hash`, a hash over the heartbeat's identifying fields, enforced by a unique index. `Hash` is only used for insert-time deduplication; nothing recomputes it later.

### 1.2 Issue #964 ("Claude sessions with wrong stats")

Reported against v2.17.5, closed 2026-09-13. It described two distinct problems:

1. **AI model parsed as editor.** Newer claude-code-wakatime user agents contain the model token right after the `goX.Y` token (e.g. `... go1.26.5 opus/5 claude-code/2.1.220 ...`), so Wakapi classified `opus`, `sonnet`, etc. as editors.
2. **Agent "thinking"/interaction heartbeats counted as file activity.** Claude Code sends heartbeats with `type = app`, `category = ai coding`, `entity = Claude <session-id>` and no language. Before the fix they were counted like regular file heartbeats, which inflated durations, made `unknown` the top language, and cluttered the UI with session-ID entities.

The editor/model part was fixed separately (`d316b9f`, migration `20260820_fix_ai_model_as_editor.go`), which reclassifies editors such as `Claude-code`, `Codex-cli` and `Opencode-cli` for `category = 'ai coding'`.

The duration part was fixed in commit `21a2d65` (v2.18.0) by **excluding** all `(type = app, category = ai coding)` heartbeats from duration computation:

- `models/heartbeat.go`: `HeartbeatType*`/`HeartbeatCategoryAiCoding` constants, `HeartbeatExclusionFilter`, and
  `ExcludeFromDurations = [{Type: app, Category: ai coding}]`.
- `repositories/heartbeat.go`: `StreamWithinExcludingHeartbeats` translates the filters into SQL using De Morgan's laws
  (`COALESCE(type,'') != 'app' OR COALESCE(category,'') != 'ai coding'`).
- `services/duration.go`: `getLive` uses that stream instead of `StreamAllWithinRaw`.

Raw heartbeats remain stored and are still relayed; only durations and everything derived from them are affected.

### 1.3 Issue #999 ("Count AI agent interaction time again")

Opened 2026-10-19. The exclusion turned out to be an over-correction:

- On sparse days, removing `app` heartbeats does not only remove their own time. It **breaks the timeline**, so gaps that the app heartbeats used to bridge now exceed the timeout and time from real `file` heartbeats is lost too (reported example: 28:43 with all heartbeats vs. 7:34 without; WakaTime reported 28 min, Wakapi 8 min).
- A second instance confirmed the regression with a 761k-heartbeat database: the Wakapi/WakaTime ratio moved from ~0.999 before 2.18 to ~1.66 afterwards.
- The `app` heartbeats are real user↔agent interaction heartbeats (prompt lengths, token counts), not model idle time. Agent file edits arrive separately as `type = file, category = ai coding`.
- **WakaTime's behavior**: it initially stores the heartbeats as `type = app`, then re-attributes them server-side to a nearby real file heartbeat: same timestamp, entity/project/language/branch/etc. taken from the anchor, `type` rewritten to `file`, `category` kept as `ai coding`. Session IDs thereby disappear from the UI while the time is preserved.
- Alan Hamlett shared the server-side logic: [gist](https://gist.github.com/alanhamlett/3c36d1bd260b9cd9147aabbc490252be). It runs debounced on incoming heartbeats (every few minutes), processes one user and one UTC day at a time, and finds the nearest `file` heartbeat to the left or right within the user's timeout, per project.
- muety's decision in the issue: partially revert the drastic #964 change, re-attribute `(app, ai coding)` heartbeats to real file heartbeats, and keep ignoring unattributed ones for the time being. For "agent-only" users (ops-heavy workflows with almost no file heartbeats), unattributed heartbeats should eventually be counted under a generic entity instead of a session ID. The current issue discussion converged on the placeholder entity **"Unattributed AI agent session"**.

### 1.4 Why re-attribution instead of simply counting app heartbeats

Simply counting `(app, ai coding)` again would restore parity with WakaTime but reintroduce the #964 UI problems: dozens of `Claude <uuid>` entities in plots and filters, and a large `unknown` language share. Re-attributing to real file heartbeats preserves time while keeping the UI meaningful. Truly isolated agent sessions are collapsed into a single placeholder entity.

---

## 2. Goals and non-goals

### Goals

- Re-attribute `(app, ai coding)` heartbeats to nearby real `file` heartbeats, following WakaTime's semantics where sensible.
- Keep the rewrite persistent in the database, so all read paths (summaries, project details, API, exports) behave consistently.
- Trigger invalidation of derived data automatically, so no caller can forget it.
- Keep the behaviour deterministic and idempotent.
- Preserve heartbeat deduplication (client retries, re-imports).

### Non-goals (in phase 1)

- No change to duration aggregation or to `models.ExcludeFromDurations` (still excludes `(app, ai coding)`).
- No historical backfill.
- No periodic batch/cron safety net.
- No rewrite of incomplete user agents (the second routine in WakaTime's gist). Separate concern.
- No eager summary/duration rebuild after invalidation; data is recomputed lazily.

---

## 3. Phase overview

| Phase | Scope |
|---|---|
| **1** | Live re-attribution on ingestion, event-based invalidation, placeholder for isolated heartbeats |
| **2** | Batch routine as a safety net (periodic/catch-up for users and windows missed by the live path) |
| **3** | Count placeholder-stamped `(app, ai coding)` heartbeats again (partial revert of #964; requires Phase 4 or narrowed exclusion) |
| **4** | Full historical backfill (TBD; prerequisite if Phase 3 drops exclusion globally) |

Phase 1 is described in detail below; phases 2–4 are outlined in sections 5–7.

---

## 4. Phase 1 — Live re-attribution

### 4.1 Constants and definitions

- `models.HeartbeatType*` already exist (`file`, `domain`, `url`, `event`, `app`).
- Existing: `models.HeartbeatCategoryAiCoding = "ai coding"`.
- New: placeholder entity constant, user-visible:
  ```go
  // AICodingSessionEntity is the entity assigned to (app, ai coding) heartbeats
  // that could not be attributed to any real file heartbeat.
  const AICodingSessionEntity = "Unattributed AI agent session"
  ```
- Definitions used throughout this document:
  - **AI heartbeat**: `type == app` and `category == ai coding` (category compared case-insensitively for robustness).
  - **File anchor**: any heartbeat with `type == file`. This includes real file heartbeats and already re-attributed AI heartbeats (which are `type = file`, `category = ai coding`).
  - **Promotion**: rewriting an AI heartbeat to `type = file` with the anchor's metadata.
  - **Placeholder**: rewriting an AI heartbeat's `entity` to `AICodingSessionEntity`, keeping `type = app`.
  - **Chain tip**: the most recent file anchor (real or promoted) at a given point in time.

### 4.2 Invariants

1. `Hash` is **never** recomputed or updated during a rewrite. It is the deduplication key; changing it would cause client retries and re-imports to insert duplicates. Only the identifying fields are rewritten, while the original hash stays.
2. The rewrite method publishes an invalidation event itself (see 4.5). Any caller automatically triggers invalidation.
3. Only `type = file` heartbeats can be anchors. Placeholders and unpromoted AI heartbeats never anchor.
4. A promoted heartbeat immediately becomes an anchor for subsequent heartbeats (chaining), and remains an anchor on later passes.
5. The algorithm is idempotent: running it twice over the same range produces the same result.
6. Raw heartbeats are never deleted.
7. Project boundaries are respected: an AI heartbeat with project `P` is only attributed to an anchor of project `P`. Only project-less AI heartbeats may use the latest global anchor (and inherit its project).

### 4.3 Public API

New method on `services.HeartbeatService`, exposed through `IHeartbeatService` (mocks must be regenerated):

```go
// ReattributeAIHeartbeats rewrites (app, ai coding) heartbeats of the given user
// within [from, to). Returns the number of changed heartbeats.
// Publishes config.EventHeartbeatRewrite after persisting changes.
func (srv *HeartbeatService) ReattributeAIHeartbeats(user *models.User, from, to time.Time) (changed int, err error)
```

The pure algorithm is implemented as an internal, side-effect-free function so it can be tested without a database:

```go
// reattributeAIHeartbeats takes time-ordered heartbeats (including seed anchors
// before `from`) and returns the subset that needs to be updated.
// When deferTrailingBefore is non-zero (used on intermediate chunks), pending AI
// heartbeats at >= deferTrailingBefore are left untouched so the next overlapping
// chunk can right-attribute them in one write.
func reattributeAIHeartbeats(hbs []*models.Heartbeat, seeds []*models.Heartbeat, from, to time.Time, timeout time.Duration, deferTrailingBefore time.Time) []*models.Heartbeat
```

### 4.4 Trigger and cutoff selection

The live path runs for a user when heartbeats have accumulated, but not on every heartbeat:

- Subscribe to `config.EventHeartbeatCreate` in `AggregationService`.
- Maintain two per-user timestamps in memory:
  - `pendingFrom[userID]` = earliest `hb.Time` received since the last run (defines the data lower bound).
  - `dirtySince[userID]` = wall-clock `time.Now()` when the user first became pending since the last run (defines the coalescing window).
- A ticker (every minute, started in `AggregationService.Schedule()`) dispatches runs for users whose `dirtySince` is at least **5 minutes** old. Using wall-clock arrival time rather than `hb.Time` ensures offline replays still coalesce for 5 minutes and forward-skewed client clocks (`Timely` allows up to `+1h`) do not delay the window. This is a fixed coalescing window, **not** a debounce: later heartbeats do not postpone the run.
- Trigger on **any** heartbeat type (not only `file`), so app-only bursts can still be attributed to a recent anchor promptly. Imported heartbeats (`Origin == imports.OriginWakatime`) are handled directly in the import flow rather than through the coalesced live queue (see §4.8 / §4.9).
- Per-user single-flight and the existing `AggregationService.lockUsers` prevent overlap with summary aggregation. If the lock is busy, re-queue and retry on the next tick.

Range selection (half-open `[from, to)`, matching `HeartbeatRepository.GetWithin`):

```
timeout := user.HeartbeatsTimeout()
from    := pendingFrom - timeout
to      := now (sampled at run start)
```

Note: Because `Heartbeat.Timely` allows timestamps up to 1 hour in the future, any incoming heartbeat with `hb.Time >= to` is outside `[from, to)` and must remain queued in `pendingFrom` for a subsequent run once wall-clock time catches up.

The lookbehind is exact, for two reasons:

- Right-attribution can only reach one timeout into the past. An AI heartbeat older than `from` cannot be within `timeout` of any file heartbeat at or after `pendingFrom`.
- Forward chaining is represented by the chain tip. Promoted heartbeats are `type = file`, so the latest file anchor before `from` **is** the current chain tip. If that tip is older than `from - timeout`, it cannot anchor anything inside the range anyway.

Seeds: fetch `[from - timeout, to)` in a single `GetWithin` query and split in Go: heartbeats with `Time < from` seed `lastFile` (global) and `lastFileByProject` with the latest `file` anchor per project (supporting **left-attribution** of AI heartbeats at or after `from`); heartbeats with `Time >= from` form the in-range input.

Downtime behaviour: `pendingFrom` is derived from heartbeat timestamps, not from a persistent watermark. If the server was down, buffered heartbeats are replayed with their original timestamps; the earliest replayed heartbeat sets `pendingFrom`, while `dirtySince` coalesces the replay burst over 5 minutes, so one run covers the whole downtime. Heartbeats lost by the client itself are out of scope.

### 4.5 Re-attribution algorithm

Inputs: time-ordered heartbeats in `[from, to)`, plus seed anchors from `[from - timeout, from)`. Ordering is `time ASC, id ASC` (sorted in Go after fetching) for determinism.

Single pass, similar to the gist, but with **in-pass chaining** and chronological draining:

```
lastFile          = latest seed anchor (global), or nil
lastFileByProject = latest seed anchor per project
pendingGlobal     = []   // AI heartbeats without project
pendingByProject  = map[project][]*Heartbeat

for hb in hbs:
    if hb.Type == file:
        // drain matching project & global pending queues together in (time, id) order
        pending := mergeSorted(pendingByProject[hb.Project], pendingGlobal)
        delete(pendingByProject, hb.Project)
        pendingGlobal = nil

        for p in pending:
            prev := lastFileByProject[hb.Project]
            if p.Project == "" {
                prev = lastFile
            }
            if !tryPromote(p, previous = prev, next = hb) {
                // hb is after p and > timeout away (otherwise tryPromote succeeds),
                // so no future file anchor can reach p either
                placeholder(p)
            }

        lastFile = hb
        lastFileByProject[hb.Project] = hb
    else if isAIHeartbeat(hb):
        if hb.Project == "":
            pendingGlobal.append(hb)
        else:
            pendingByProject[hb.Project].append(hb)

// end of range: no future anchor inside the range; process all remaining pending in global (time, id) order
remaining := mergeSortedAll(pendingGlobal, pendingByProject...)
for p in remaining:
    prev := lastFileByProject[p.Project]
    if p.Project == "" {
        prev = lastFile
    }
    if p within timeout of prev:
        promote(p, prev)
    else if deferTrailingBefore != zero && !p.Time.Before(deferTrailingBefore):
        leave untouched  // intermediate chunk boundary only; next overlapping chunk handles it
    else:
        placeholder(p)   // immediate placeholder; keeps type = app so a later file heartbeat within timeout can still promote it
```

`tryPromote(p, previous, next)`:

1. Determine the nearest anchor:
   - both: smaller absolute time distance; ties prefer `previous`
   - one: that one
   - none: fail
2. If distance `> timeout`: fail. (Distance equal to the timeout is accepted, matching WakaTime.)
3. If the AI heartbeat has a project, it must equal the anchor's project (guaranteed by bucketing; assert defensively).
4. Rewrite:
   - `Type = "file"`
   - `Entity = anchor.Entity`
   - `Project = anchor.Project`
   - `ProjectRootCount = anchor.ProjectRootCount`
   - `Branch = anchor.Branch`
   - `Language = anchor.Language`
   - `Lines`, `LineNo`, `CursorPos`: only if currently zero (preserve original values otherwise)
   - keep `Category = "ai coding"`, `Editor`, `AIModel`, `AISession`, AI token/prompt fields, `UserAgent`, `Machine`, `OperatingSystem`, `IsWrite`, `Time`, `CreatedAt`, `Hash`
5. Update `lastFile` and `lastFileByProject` with the promoted heartbeat, so the next AI heartbeat can chain from it.

`placeholder(p)`:

- `Entity = models.AICodingSessionEntity`
- keep `Type = "app"` (it remains excluded from durations in phase 1)
- keep everything else, including `AISession`
- no other changes

Notes:

- AI heartbeats that are already promoted on a previous pass are `type = file` and therefore anchors; they are never re-evaluated. This matches WakaTime and gives stable results.
- There is intentionally **no backward chaining**: a newly arriving file heartbeat does not retroactively promote a chain of AI heartbeats stretching arbitrarily far into the past. Right-attribution is limited to one timeout span, which is the semantics of nearest-left-or-right anyway.
- Placeholder stamping happens immediately at end-of-range (no deferral), so isolated end-of-session AI heartbeats do not stay stuck with `Claude <session-id>` when no further heartbeats arrive. Because placeholders keep `type = app`, a later `file` heartbeat arriving within `timeout` still promotes them on the next pass.
- For project-less AI heartbeats, the global bucket may use an anchor from any project and inherits that anchor's project.

### 4.6 Persistence

- Repository: add `UpdateBatch([]*models.Heartbeat) error` (or equivalent) that updates explicit columns only. Do **not** use `Save()` and do **not** update `hash`, `created_at`, `user_agent`, or AI fields.
- Batched updates in a transaction (chunked) to avoid one round-trip per row.
- **Chunked range processing:** If `to.Sub(from)` exceeds a bounded window (e.g., `24 * time.Hour`), `ReattributeAIHeartbeats` processes `[from, to)` sequentially in 24-hour chunks so large imports and long offline batches never load a user's entire history into memory at once. Each chunk fetches `[chunkFrom - timeout, chunkTo)` (seeds + chunk rows) and commits `UpdateBatch` per chunk. Intermediate chunks set `deferTrailingBefore = chunkTo - timeout` and the next chunk starts at `chunkTo - timeout`, overlapping by `timeout` so cross-boundary right-attribution happens in a single write. Accumulate `OldestChanged`, `OldestPromoted`, `OldestPromotedDayStart`, and `Count` across all chunks and publish a single `EventHeartbeatRewrite` (and invalidate `HeartbeatService` caches once) at the end if `Count > 0`.
- Keep `HeartbeatRepository.queryAddTimeSorting` unchanged (so `GetLatestByUser` / `GetLatestByFilters` `ORDER BY time DESC LIMIT 1` queries continue to use `(user_id, time, ...)` indexes without extra sort keys). Sort the fetched slice in Go by `(Time, ID)` (`time ASC, id ASC`) so equal timestamps are processed deterministically.
- Rewriting changes the stored `entity` permanently. Session identity remains available in `AISession` for real heartbeats and imports. Reversibility is not provided in phase 1; this matches WakaTime's behaviour. If reversibility ever becomes necessary, it requires a shadow column or an in-memory rewrite at read time.
- The unique index on `hash` remains untouched, so retries and re-imports deduplicate as before.

### 4.7 Event-based invalidation

Add to `config/eventbus.go`:

```go
EventHeartbeatRewrite = "heartbeat.rewrite"
```

Payload (placed near the other heartbeat models):

```go
type HeartbeatRewrite struct {
    UserID                string
    OldestChanged         time.Time
    OldestPromoted        time.Time // zero if only entities/placeholders changed
    OldestPromotedDayStart time.Time // start of user-TZ day containing OldestPromoted
    Count                 int
}
```

`ReattributeAIHeartbeats` publishes, after persisting:

```go
srv.eventBus.Publish(hub.Message{
    Name: config.EventHeartbeatRewrite,
    Fields: map[string]interface{}{
        config.FieldUserId:  user.ID,
        config.FieldPayload: &models.HeartbeatRewrite{...},
    },
})
```

The method documents this side effect. Publishing inside the method guarantees that any caller (live path, future batch/backfill) triggers invalidation.

Subscribers (all guard on `OldestPromoted.IsZero()` in phase 1):

| Service | Action |
|---|---|
| `DurationService` | Load user via `userService`, then `DeleteByUserAfter(user, OldestPromoted.Add(-user.HeartbeatsTimeout()))` (and update `dirtyFrom` if earlier) |
| `SummaryService` | `DeleteByUserAfter(userID, OldestPromotedDayStart)` (also invalidates its in-memory summary cache) |
| `ProjectService` | `invalidateProjectStatsCache(userID)` (12h raw-heartbeat project stats cache) |
| `ActivityService` | New event bus subscription + `invalidateUserCache(userID)` deleting `chart_<userID>_*` keys (6h chart cache) |
| `HeartbeatService` | Does not subscribe; it invalidates its own per-user caches (`entity_set_*_<userID>`, `latest_heartbeat_user_<userID>`, and `latest_heartbeat_project_<userID>_*`) synchronously in the method (targeted, not a global `flushCaches()`) |

Invalidation semantics verified in the repositories:

- `DurationRepository.DeleteByUserAfter(user, t)` deletes durations whose **end** is `>= t`. Because a newly promoted heartbeat can merge into an immediately preceding persisted duration whose `TimeEnd()` is up to `timeout` earlier than `OldestPromoted` (otherwise `DurationService.Regenerate` would merge in memory and hit `ON CONFLICT DO NOTHING` on `durations.id` during `InsertBatch`), padding by `-user.HeartbeatsTimeout()` ensures that preceding duration is deleted and cleanly recomputed.
- `SummaryRepository.DeleteByUserAfter(userID, t)` deletes summaries whose `to_time >= t`. Because `SummaryService.Summarize` sets `ToTime = durations.Last().Time` (not `23:59:59`), a promoted heartbeat later on the same day than the last previously counted duration would otherwise miss `to_time >= OldestPromoted`. Passing `OldestPromotedDayStart` (`datetime.BeginOfDay(OldestPromoted.In(user.TZ()))`) ensures the containing day's summary is always invalidated.

No eager rebuild: after invalidation, `DurationService.Get` recomputes missing ranges and `SummaryService.Retrieve` regenerates missing slots lazily. The in-memory summary cache is invalidated by `DeleteByUserAfter`; the project stats and activity chart caches are invalidated by the event.

Event delivery is asynchronous (hub subscriber goroutines) and failures are logged, exactly like the existing `EventHeartbeatCreate` invalidation. Consequences:

- A concurrent read can briefly observe stale derived data between the rewrite commit and the delete.
- There is no retry if a delete fails; data self-heals on the next read/regeneration.

Both properties already exist in the current ingestion path and are accepted.

### 4.8 Orchestration in `AggregationService`

`AggregationService` already has all required dependencies (`userService`, `summaryService`, `heartbeatService`, `durationService`), job queues, and `lockUsers`. It gains:

1. An `EventHeartbeatCreate` subscription (initialized cleanly without spawning background tickers in `NewAggregationService`) that updates `pendingFrom[userID] = min(existing, hb.Time)` and sets `dirtySince[userID]` to `time.Now()` if not already present. It skips imported heartbeats (`hb.Origin == imports.OriginWakatime`) so imports do not fire re-attribution mid-stream on partial chunks.
2. A coalescing ticker (1 minute, started in `AggregationService.Schedule()`) that dispatches due users (`time.Since(dirtySince) >= 5m`, not in flight) onto a worker queue (e.g. `QueueProcessing`, not the single-worker `QueueDefault` which can be blocked by `AggregateSummaries` or other cron jobs).
3. `ReattributeAIHeartbeats(users)` orchestration:
   ```
   for each user:
       now := time.Now()
       atomically snapshot & remove (pendingFrom, dirtySince) for user
       // keep any future-skewed portion >= now queued if needed
       timeout := user.HeartbeatsTimeout()
       from    := pendingFrom - timeout
       if !lockUsers({user}): merge snapshot back into pending; continue
       changed, err := heartbeatService.ReattributeAIHeartbeats(user, from, now)
       unlockUsers({user})
   ```
   It does **not** delete durations/summaries and does **not** call `AggregateSummaries`.
4. Heartbeats arriving during a run re-add the user to `pendingFrom` / `dirtySince`, so they are covered by the next tick.
5. **Import & `SettingsHandler` lock coordination:** `SettingsHandler` (`routes/settings.go`) acquires `h.tryLockAggregation(user.ID)` across the import (or before `regenerateSummaries`), and runs `h.heartbeatSrvc.ReattributeAIHeartbeats(user, minImported - timeout, maxImported + timeout)` once after all import batches finish and **before** calling `regenerateSummaries(user)` (`AggregateSummaries`). To close the race where live `ReattributeAIHeartbeats` could grab `lockUsers` between `SettingsHandler.tryLockAggregation` and `AggregateSummaries`, expose/unify the per-user lock on `AggregationService` (e.g. `TryLockUser` / `UnlockUser`, or have `ReattributeAIHeartbeats` use a separate `reattributeLock` that `AggregateSummaries` waits on briefly instead of failing).

No cron or startup catch-up is added in phase 1 (see phase 2).

### 4.9 Edge cases

- **Equal timestamps**: nearest-distance ties prefer the previous anchor; ordering is `time, id`.
- **No previous anchor**: AI heartbeats are right-attributed if within timeout, otherwise stamped immediately with the placeholder at end-of-range.
- **No project on AI heartbeat**: global bucket; inherits the anchor's project on promotion.
- **Project on AI heartbeat with no anchor in that project**: no cross-project fallback; becomes placeholder immediately at end-of-range.
- **Anchor exactly at the timeout distance**: accepted (WakaTime uses `>` as the rejection condition).
- **Already promoted heartbeats**: treated as ordinary file anchors; never re-evaluated.
- **Placeholder heartbeats**: `type = app`, so they remain identifiable and can still be promoted if a later `file` heartbeat arrives within the timeout horizon.
- **Null/empty category**: not an AI heartbeat; ignored.
- **Case of category**: compare case-insensitively.
- **Long offline/downtime batches**: handled safely via 24h chunking inside `ReattributeAIHeartbeats` (overlapping by `timeout`).
- **Imports**: `EventHeartbeatCreate` skips `OriginWakatime` imports so they do not churn mid-stream or collide with post-import `regenerateSummaries`; `routes/settings.go` invokes chunked `ReattributeAIHeartbeats` over the imported range once all batches are inserted, right before `regenerateSummaries`. Already re-attributed WakaTime imports are ordinary file anchors and need no work.
- **Relay**: unaffected (runs before storage).
- **Users with unknown projects setting**: unaffected; the project of a promoted heartbeat is preserved or inherited from the anchor.

### 4.10 Touchpoints

| Area | Files |
|---|---|
| Constants, placeholder, event payload | `models/heartbeat.go` |
| Event constant | `config/eventbus.go` |
| Pure algorithm + chunked rewrite + publish + own cache invalidation | `services/heartbeat.go` |
| Interface + mocks | `services/services.go`, `mocks/heartbeat_service.go` |
| Batch update | `repositories/heartbeat.go`, `repositories/repositories.go`, `mocks/heartbeat_repository.go` |
| Invalidation subscribers | `services/duration.go`, `services/summary.go`, `services/project.go`, `services/activity.go` |
| Orchestration | `services/aggregation.go` |
| Import coordination & lock unification | `routes/settings.go` |
| Tests | `services/heartbeat_test.go`, `services/duration_test.go`, `services/summary_test.go`, `services/aggregation_test.go`, `repositories/heartbeat_test.go` |

### 4.11 Tests

Unit tests for the pure algorithm (table-driven, `to` injected, no clock dependence):

1. Nearest previous anchor.
2. Nearest next anchor.
3. Tie between previous and next prefers previous.
4. Distance exactly equal to timeout is promoted; greater than timeout is not.
5. Chaining: `h1` (file) → `h2` (app) → `h3` (app), where `h3` is farther than timeout from `h1` but within timeout of the promoted `h2`; `h3` is promoted through the chain.
6. Isolated AI heartbeat is stamped immediately with the placeholder at end-of-range (and when a subsequent `file` heartbeat is `> timeout` away).
7. Already-placeholdered heartbeat (`type = app`, `entity = AICodingSessionEntity`) is still promoted if a subsequent pass introduces a `file` anchor within `timeout`.
8. `deferTrailingBefore` leaves trailing pending heartbeats untouched on intermediate chunk boundaries so the next overlapping chunk resolves them in one write.
9. Project isolation: no cross-project attribution.
10. Project-less AI heartbeat uses the global anchor and inherits its project.
11. Chronological ordering across `pendingGlobal` and `pendingByProject` (interleaved global and project AI heartbeats before a `file` anchor and at end-of-range, and pending queue draining so failed/promoted items are never re-evaluated against future anchors).
12. Already-promoted heartbeat acts as an anchor and is not modified.
13. Idempotency: second run changes nothing.
14. Seed anchors before `from` enable attribution of the first in-range heartbeat.
15. Fields copied/preserved as specified (`lines`/`lineno`/`cursorpos` only when zero; category/editor/AI fields unchanged).

Service/repository tests:

16. Persistence keeps `hash` unchanged and updates only the intended columns; multi-day ranges chunk cleanly with `timeout` overlap and emit a single `EventHeartbeatRewrite`.
17. `ReattributeAIHeartbeats` publishes `EventHeartbeatRewrite` with the correct `OldestPromoted` and `OldestPromotedDayStart`, and invalidates `entity_set_*`, `latest_heartbeat_user_*`, and `latest_heartbeat_project_*` caches.
18. Subscribers delete the expected durations (with `-timeout` padding) and summaries (from `OldestPromotedDayStart`) and invalidate the expected caches.
19. Orchestration coalesces multiple heartbeats by `dirtySince` (wall-clock receipt time, not `hb.Time`), skips `OriginWakatime` imports, and respects `lockUsers`.

### 4.12 Explicitly out of scope for phase 1

- Rewriting incomplete AI user agents.
- Counting placeholder heartbeats.
- Backfill or periodic safety net.
- Any change to `models.ExcludeFromDurations` or `getLive`.
- Changing the language of unattributed heartbeats (they remain `unknown`; relevant in phase 3).

---

## 5. Phase 2 — Batch routine safety net

Purpose: catch up on windows the live path missed (process restarts between ingestion and a coalesced run, silent periods with app-only heartbeats, imports that bypass events, etc.) and optionally run a longer lookback.

Sketch (to be refined):

- A scheduled job (likely daily/hourly) iterating `userService.GetActive(false)` (users active within `WAKAPI_INACTIVE_DAYS`, default 7).
- Fixed lookback (e.g. 24h–7d) per user, converted to a range with the same rule: `from = windowStart - timeout`, plus seed anchors from `[from - timeout, from)`.
- Reuses `HeartbeatService.ReattributeAIHeartbeats` unchanged (which already chunks multi-day ranges); invalidation comes for free via the event.
- Must use the same per-user locking as the live path to avoid concurrent runs.
- Open questions: schedule/cron expression, lookback length, whether to include users with no recent activity, whether to add a startup catch-up, and how to bound work on large instances.

---

## 6. Phase 3 — Count placeholder-stamped AI heartbeats

Purpose: stop excluding `(app, ai coding)` heartbeats from durations so that unattributed agent sessions count towards totals (the SGMemo ops-workflow case), with a single placeholder entity instead of session IDs.

Required changes:

- **Prerequisite / exclusion narrowing:** Either run Phase 4 (historical backfill) before enabling Phase 3, or narrow `models.ExcludeFromDurations` / `StreamWithinExcludingHeartbeats` so it still excludes `(type = app, category = ai coding)` rows whose `entity != models.AICodingSessionEntity`. Removing the exclusion unconditionally before Phase 4 would count un-backfilled historical `Claude <session-id>` rows and freshly ingested pre-coalesced heartbeats, reintroducing #964.
- **Invalidation trigger update:** `DurationService`, `SummaryService`, and `ActivityService` must switch their `EventHeartbeatRewrite` guard from `OldestPromoted.IsZero()` to `OldestChanged.IsZero()` (using `OldestChanged` / its day start), because placeholder stamping changes `Entity` and now affects `Duration.Entity` and `Summary.Entities`.
- Verify that placeholder heartbeats now contribute to durations, summaries, heartbeat counts, project totals, etc.
- Consequences to handle:
  - Placeholder heartbeats have no language; `unknown` language share will grow. Decide whether to (a) accept it, (b) borrow a "best guess" language from the most recent file heartbeat of the project (even if too far for time attribution), or (c) treat the placeholder as a distinct category/entity in language charts.
  - Placeholder heartbeats use `type = app`; ensure duration grouping/entity heuristics behave sensibly.
  - Entity filter lists must show the placeholder instead of dozens of session IDs (already handled by the phase 1 rewrite).
- Existing summaries/durations must be invalidated/regenerated for the change to apply retroactively (full regeneration path already exists via Settings → Regenerate summaries).
- Update `services/duration_test.go` TODOs and add coverage for `(app, ai coding)` + editor/model combinations.

---

## 7. Phase 4 — Backfill (TBD)

Purpose: rewrite historical `(app, ai coding)` heartbeats that predate phase 1.

Open design points:

- Full history per user, processed in bounded chunks (e.g. by day/week) with sequential processing so chains and seed anchors are carried across chunk boundaries. Per-chunk commits; no long-running transactions.
- Trigger: one-time background job gated by a key-value marker, an explicit admin/settings action, or an environment/config flag. To be decided.
- Performance and database compatibility: avoid iterating open result sets while updating (especially SQLite); use keyset pagination or materialized chunks.
- Invalidation per user via the same event; historical summaries/durations must be regenerated (or lazily recomputed after deletion).
- Idempotency and resumability: a crashed backfill must be restartable without duplicating work (or at least without incorrect results); already-promoted heartbeats are anchors, so re-running is safe.
- Reversibility: rewriting is destructive; decide whether a shadow/original-entity column is needed before running it at scale.

---

## 8. Decision log

| Date | Decision |
|---|---|
| 2026-12-19 | Re-attribute to nearest real file heartbeat, left or right, within the user's heartbeat timeout, per project. |
| 2026-12-19 | Promoted heartbeats chain: they become anchors for subsequent AI heartbeats, within the same pass and across passes. |
| 2026-12-19 | No backward chaining; right-attribution is limited to one timeout span. |
| 2026-12-19 | Isolated AI heartbeats are stamped immediately at end-of-range with the placeholder entity "Unattributed AI agent session" and keep `type = app`, so a later `file` anchor within `timeout` can still promote them. |
| 2026-12-19 | Rewrites preserve the original `Hash` to keep insert-time deduplication intact. |
| 2026-12-19 | Invalidation is event-based; the event is published inside the rewrite method so callers cannot forget it. |
| 2026-12-19 | Duration (padded by `-timeout`), summary (from user-TZ day start), project-stats, activity-chart, and heartbeat latest/entity-set caches are invalidated; no eager rebuild. |
| 2026-12-19 | Orchestration lives in `AggregationService`; live runs coalesce over a 5-minute wall-clock window (`dirtySince`, 1-minute ticker on worker queue), triggered by any heartbeat. |
| 2026-12-19 | No backfill and no periodic batch job in phase 1; both are follow-up phases. |

## 9. References

- Issue #964 — https://github.com/muety/wakapi/issues/964
- Issue #999 — https://github.com/muety/wakapi/issues/999
- Alan Hamlett's re-attribution implementation — https://gist.github.com/alanhamlett/3c36d1bd260b9cd9147aabbc490252be
- Exclusion fix commit `21a2d65` — "fix: exclude ai coding agent thinking time from heartbeats aggregation (resolve #964)"
- Editor/model parsing fix `d316b9f` and migration `migrations/20260820_fix_ai_model_as_editor.go`
- Current code: `models/heartbeat.go`, `repositories/heartbeat.go`, `services/duration.go`, `services/summary.go`, `services/heartbeat.go`, `services/aggregation.go`
