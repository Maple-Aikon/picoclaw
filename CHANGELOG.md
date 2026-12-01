# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [v0.3.3-maple] - 2026-12-01

### Removed

- **Phase 10: Remove `extend_turn_iteration` tool + `/extend` command (vĩnh viễn)**
  - Removed `extend_turn_iteration` core tool. The iteration cap is now constant per turn (equal to `agent.MaxIterations`). Users typing `/extend` are treated as unknown commands — no error message, no announcement (silent rollout).
  - Removed 3-tier windowed hint logic in `pkg/agent/pipeline_llm.go` (`iterationExtendingHintMessage`, `iterationCapReachedMessage`). The Tier 3 force-wrap (`toolLimitHintMessage` + `providerToolDefs=nil`) was removed later in Phase 12.8 — the cap-hit case is now owned by the goal-phase machinery.
  - Removed `MaxIterationsCap` field from `AgentInstance`; the `/extend` command and its dispatcher are gone.
  - **Note (Phase 10.1)**: `MaxIterationsCap` was **restored** on `agents.defaults` (`pkg/config/config.go`, default `200`) so `goal_progress` can self-extend the iteration cap. `max_iterations_cap` is therefore a **valid** config field again — it is no longer rejected as unknown.
  - Removed `/extend` slash command from `BuiltinDefinitions` and its dispatcher in `pkg/agent/agent_command.go`.
  - Net: −1952 LOC across 21 files. Test count: `pkg/agent/` 694 PASS / 2 FAIL (pre-existing baseline accepted since Phase 4), `pkg/agent/goal/` 72 PASS / 0 FAIL.

### Added

- **Phase 12 (deferred, NOT implemented): `/new-goal <objective>` slash command** — planned first-class user UX to seed a goal from the user side (would replace what `/extend` previously provided). Skeleton in plan §7.1. **Not shipped in this release** — `commands.BuiltinDefinitions()` (`pkg/commands/builtin.go`) does not register it.

### Changed

- **Phase 9: Remove `extractTaskWithFallback` / `resolveTaskModel` / `extractTaskSummary` (post-replacement cleanup)**
  - Removed 3 dead LLM-driven task-summary functions in `pkg/agent/pipeline_setup.go` (−165 LOC).
  - Removed `pkg/config/legacy_summarize_task_model.go` + its test (−73 LOC).
  - Removed `SummarizeTaskModel` field + env binding + call site in `pkg/config/config.go`. The `agents.defaults.summarize_task_model` config field is now rejected as an unknown field at boot.
  - Net: −209 LOC. Live verified: post-deploy gateway restart fires 0 WarnCF logs (Phase 8.3 had fired `setting="pico-gemma-local"` every boot).
  - Removed `legacyTaskSummary sync.Map` field from `pkg/agent/agent.go` and the `useGoalProgress` migration flag. Phase 7's graceful-degradation path is no longer reachable in production (`useGoalProgress=true` since 2026-07-21, confirmed unreachable on live binary).
  - Simplified `pkg/agent/turn_state_snapshot.go` to a thin file: the Phase 7-8.3 cross-turn task-summary mechanism (`StatusSnapshot`, `loadTaskSummary` / `storeTaskSummary`, `injectedTaskSummary`) was **removed** — goal scope is now per-turn. The `StatusSnapshot` / `RenderGoalSnapshot` / `UpdateStatusSnapshot` / `LoadStatusSnapshot` plumbing is gone (`pkg/agent/goal/snapshot.go` deleted, methods removed from `pkg/agent/goal/store.go`). The two-tier flag dispatch (`!useGoalProgress` vs `useGoalProgress`) is gone.
  - `extractTaskWithFallback` and `extractTaskSummary` were **removed entirely** (Phase 9) — they were no-op stubs since Phase 8.2. Only a historical comment remains in `pkg/agent/agent_test.go`.
  - `agents.defaults.summarize_task_model` is **not** deprecated-with-WarnCF: the field was removed from the config struct, so setting it is rejected as an unknown field at boot (same as Phase 9's original intent).

### Tests

- `pkg/agent/turn_state_snapshot_test.go` rewritten — 4 test functions covering the goal workspace path helper, the goal-store backend path, and the per-turn stale-goal archive at turn start (`TestArchiveStaleGoalOnTurnStart` + the no-active-goal case). Legacy-mode tests deleted.
- `pkg/config/legacy_summarize_task_model_test.go` was added in Phase 9 and **removed again** with the field it covered — the file no longer exists in this tree.

### Fixed

- **Launcher setup CSRF guard** (`1b3585a0`, covered by `35586423`) — cross-site launcher setup requests are now rejected; the guard has a dedicated test.
- **Gateway startup blocked by a stale PID file** (`c312f134`, `d8b43700`) — a zombie PID no longer blocks startup, and the PID file now records the process incarnation (`boot_id` + `start_ticks`) so a recycled PID or a file that survived a reboot no longer blocks a fresh start. Deployed and verified live on 2026-12-01.
- **Telegram 429 flood control** (`8ed30922`, `43740a51`) — 429s on media and edit-fallback paths are classified, the animator stops, and the wait is capped.
- **MCP process lifetime** (`b04c4f03`, `2a21a888`) — the MCP server owns its process lifetime instead of the caller's context, and the idle-timeout policy is no longer visible to the user.

### Changed

- **CI: all five PR checks green** (`c23c84a9`) — Linter, Security Check, Tests, Race Detector, and the fifth check now pass (Go 1.26.11 toolchain, dependency bumps, `-tags goolm` on the race build, `atomic.Int64`).
- **`tool_knowledge` auto-load + digest budget** (`56eaed33`, `c7bdda25`, `d348c7e1`, `21bfb426`, `9289c621`, `8fd83b5d`) — entries auto-load by the real runtime tool name, the digest budget is water-filled globally (never cutting mid-word), deny patterns match case-insensitively and detect heredocs, and knowledge bodies are no longer truncated on write.
- **Goal-phase affordance at the wire build site** (`d9e96253`, `e6ba625b`, `630a297d`, `6ef4b153`, `bf759e0b`) — the phase affordance is captured at the tail of the turn instead of rewriting the middle of the chain, and the system prompt stays byte-constant across goal-phase transitions.
- **Seahorse HTTP-only path** (`4bfd0591`, `b43b30c4`, `4e0d51a5`) — the SQLite queue fallback is gone, and both `falkor_ok` shapes are accepted so the health gate stops silently dropping writes.

### Removed

- 22 verified-unused symbols removed across the repo (`de92640b`), plus the dead `renderDigest` / `firstHeadedIndex` / `trimToRuneBoundary` / `smartTruncate` / `hardTruncate` helpers (`807f5ccb`, `652aaaeb`).

## [v0.3.0.1] - 2026-07-01

### Added

- **`extend_turn_iteration` tool** — LLM-controlled iteration budget for long-running turns.
  - Opt-in via new `max_iterations_cap` agent field (default `0` = extension disabled, preserving legacy behavior). When `> 0`, the `extend_turn_iteration` tool is auto-registered.
  - Three-tier windowed behavior in `CallLLM`:
    1. **Soft hint** — when 1 or 2 iterations remain, append a reminder to the LLM call describing the available tool and current budget.
    2. **Cap-reached** — when current iteration equals the cap, only the extend tool is exposed; all other tools are stripped.
    3. **Absolute ceiling** — when `iterationCap == max_iterations_cap`, all tools are stripped and the turn ends via the existing `toolLimitResponse` fallback.
  - The tool requires an `intent` argument describing the LLM's forward-looking plan (used for goal-drift detection during the extension segment).
  - Extension is by the agent's default `MaxIterations`, clamped to `MaxIterationsCap`. A partial extension is applied when only the residual budget remains.
  - Post-extension reminders: an immediate `[Task context reminder]` fires at iteration N+1 (reusing the existing task summary); a midpoint reminder fires at the midpoint of the new extension segment.
  - Circuit breaker around `extend_turn_iteration` execution: 3 consecutive failures trigger a per-session break, preventing runaway loops when the cap ceiling is reached.

### Configuration

```json
{
  "agents": {
    "defaults": {
      "max_tool_iterations": 20,
      "max_iterations_cap": 50
    }
  }
}
```

When `max_iterations_cap` is `0` (default) or omitted, the `extend_turn_iteration` tool is not registered and behavior is identical to pre-feature turns.

### Changed

- **`/extend` slash command (per-turn opt-in)** — `extend_turn_iteration` is no longer auto-enabled by `max_iterations_cap` alone.
  - The tool is always registered when `max_iterations_cap > 0`, but only callable in turns opened via `/extend <message>`.
  - Per-turn flag `ts.extendEnabled` is set by `applyExtendCommand` (intercepting handler before the command executor), strips the `/extend ` prefix, and forwards the remainder as the user message to the LLM.
  - `filterOutExtendTool()` removes `extend_turn_iteration` from the provider tool list on non-`/extend` turns. Turns without opt-in retain the legacy `toolLimitResponse` ceiling via the absolute-ceiling tier (Tier 3) regardless.
  - The 3-tier windowed-hint logic (Tier 1 soft hint, Tier 2 cap-reached) is now gated on `ts.extendEnabled`; Tier 3 always fires. This preserves the prior ceiling behavior for ordinary turns.
  - `/help` automatically includes `/extend <message>` via the `BuiltinDefinitions` registry.
  - Misconfiguration: `max_iterations_cap == 0` with the tool registered surfaces an info log at startup; the tool returns a runtime error when called.

[v0.3.0.1]: https://github.com/sipeed/picoclaw/compare/v0.3.0...v0.3.0.1
[v0.3.3-maple]: https://github.com/Maple-Aikon/picoclaw/compare/v0.3.2-maple.20260719.23fa91a7...v0.3.3-maple
[Unreleased]: https://github.com/sipeed/picoclaw/compare/v0.3.3-maple...HEAD
