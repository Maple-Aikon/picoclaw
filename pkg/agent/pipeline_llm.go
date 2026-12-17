// PicoClaw - Ultra-lightweight personal AI agent

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sipeed/picoclaw/pkg/constants"
	runtimeevents "github.com/sipeed/picoclaw/pkg/events"
	"github.com/sipeed/picoclaw/pkg/logger"
	"github.com/sipeed/picoclaw/pkg/providers"
)

const (
	// cooldownWaitBudget is the maximum number of cooldown waits a single
	// turn may perform. It is INDEPENDENT of the generic transient retry
	// budget (max_llm_retries): the transient budget is a few seconds of
	// backoff, which can never outlast the 60s first standard cooldown.
	cooldownWaitBudget = 2

	// cooldownWaitCeiling caps the CUMULATIVE cooldown wait of one turn when
	// the turn context has no deadline. It is a TOTAL, not a per-wait
	// budget: two waits of 30 minutes each must not add up to an hour.
	cooldownWaitCeiling = 30 * time.Minute

	// cooldownGracePeriod is added after a cooldown expires so the wall
	// clock and the cooldown clock cannot race at the boundary.
	cooldownGracePeriod = 2 * time.Second
)

// CallLLM performs an LLM call with fallback support, hook invocation, and retry logic.
// It handles PreLLM setup, the actual LLM invocation with retry, and AfterLLM processing.
// Returns Control indicating what the coordinator should do next.
func (p *Pipeline) CallLLM(
	ctx context.Context,
	turnCtx context.Context,
	ts *turnState,
	exec *turnExecution,
	iteration int,
) (Control, error) {
	al := p.al
	maxMediaSize := p.Cfg.Agents.Defaults.GetMaxMediaSize()

	// PreLLM: resolve media refs (except on iteration 1 where user media is already resolved)
	if iteration > 1 {
		exec.messages = resolveMediaRefs(exec.messages, p.MediaStore, maxMediaSize, exec.currentTurnStart)
	}

	// PreLLM: graceful terminal handling
	exec.gracefulTerminal, _ = ts.gracefulInterruptRequested()

	// Per-iteration goal-phase allowlist (Delivery Phase 4). Recompute
	// the tool allowlist based on the session's current goal phase so
	// the LLM only sees the lifecycle tools appropriate to where it is
	// in the goal lifecycle (Lock → set_goal only; Open → base ∪
	// view_goal + complete_goal; Checkpoint → base ∪ goal_progress +
	// complete_goal). This call is cheap (one YAML-less store read) and
	// idempotent — it must run on EVERY iteration so phase transitions
	// (e.g. set_goal during a turn) are picked up on the very next
	// iteration without an explicit transition hook.
	ts.applyPhaseAllowlist(ts.currentGoalPhase())

	exec.providerToolDefs = ts.agent.Tools.ToProviderDefs()
	exec.providerToolDefs = filterToolsByTurnProfile(exec.providerToolDefs, ts.profile)

	// Native web search support
	webSearchEnabled := al.cfg.Tools.IsToolEnabled("web") && turnProfileToolAllowed(ts.profile, "web_search")
	exec.useNativeSearch = webSearchEnabled && al.cfg.Tools.Web.PreferNative &&
		func() bool {
			if ns, ok := ts.agent.Provider.(providers.NativeSearchCapable); ok {
				return ns.SupportsNativeSearch()
			}
			return false
		}()
	if exec.useNativeSearch {
		filtered := make([]providers.ToolDefinition, 0, len(exec.providerToolDefs))
		for _, td := range exec.providerToolDefs {
			if td.Function.Name != "web_search" {
				filtered = append(filtered, td)
			}
		}
		exec.providerToolDefs = filtered
	}

	exec.callMessages = exec.messages
	if exec.gracefulTerminal {
		// Side-effects below MUST stay OUTSIDE the `msg.Content != ""` guard:
		// they are unconditional consequences of a graceful terminal, not of
		// the hint message existing.
		exec.providerToolDefs = nil
		ts.markGracefulTerminalUsed()
		if msg := ts.interruptHintMessage(); msg.Content != "" {
			exec.callMessages = append(append([]providers.Message(nil), exec.messages...), msg)
		}
	}
	// Phase 12.8: removed the legacy Tier 3 force-wrap (toolLimitHintMessage +
	// providerToolDefs=nil) that fired on RemainingIterations() <= 0. The
	// cap-hit case is now owned by the goal-phase machinery (Phase 11):
	//   - iter == iterationCap  → GoalPhaseCheckpoint allowlist (goal_progress
	//     + complete_goal only) lets the LLM either self-extend the cap
	//     (goal_progress → ExtendIterationCap) or finalize the goal
	//     (complete_goal → Phase 12.7 final-report iter).
	//   - iter >= maxIterationsCap → GoalPhaseFinal allowlist
	//     ([complete_goal] only).
	// If the LLM is text-only at GoalPhaseCheckpoint, Phase 12 text-only
	// recovery fires (soft → hard → archive) and breaks the turn.

	// Task summary injection: REMOVED in Phase 11.
	//
	// Per-turn goal scope means there is no cross-turn task context to
	// inject. The previous mechanism (StatusSnapshot +
	// injectedTaskSummary + taskSummaryChan + 50% threshold reminder) is
	// gone: turns are independent, the LLM seeds a fresh goal at turn
	// start, and the user-facing reply is emitted via complete_goal's
	// `summary` arg (or assistantText) at the end of the turn. There is
	// no longer a [Task context reminder] slot.
	//
	// Recovery hint injection (Phase 11.1): per-iteration recovery messages
	// (empty response, text-only streak, tool exec error) are stashed in
	// ts.pendingRecoveryMessage by recovery_goal.go before ControlContinue
	// re-enters this loop. We consume them here exactly once — next
	// iteration's LLM call sees the hint, then the field clears so the
	// hint does not repeat. Without this consumer (the Phase 5 → 11 gap),
	// the message was set but never reached the LLM context.
	//
	// Auto-load telemetry (R1 — next-iteration carry): this is an
	// INJECTION point, not a build point. The message is about to enter
	// exec.callMessages, i.e. the LLM context. Counting here measures
	// injections; counting at the builder (buildToolExecErrorRetryMessage)
	// would over-count, because checkToolExecErrorRecovery has two
	// callsites and the same failure can build the message twice while
	if recoveryMsg := ts.recoveryHintMessage(); recoveryMsg.Content != "" {
		exec.callMessages = append(append([]providers.Message(nil), exec.callMessages...), recoveryMsg)
		countRecoveryAutoLoadInject(ts, recoveryMsg.Content)
	}
	if err := p.routeMediaTurn(ts, exec); err != nil {
		return ControlBreak, err
	}

	exec.llmOpts = map[string]any{
		"max_tokens":       ts.agent.MaxTokens,
		"temperature":      ts.agent.Temperature,
		"prompt_cache_key": ts.agent.ID,
	}
	if exec.useNativeSearch {
		exec.llmOpts["native_search"] = true
	}
	applyTurnThinkingOptions(exec, ts.agent, exec.activeProvider, true)

	exec.llmModel = exec.activeModel

	// BeforeLLM hook
	if p.Hooks != nil {
		llmReq, decision := p.Hooks.BeforeLLM(turnCtx, &LLMHookRequest{
			Meta:             ts.eventMeta("runTurn", "turn.llm.request"),
			Context:          cloneTurnContext(ts.turnCtx),
			Model:            exec.llmModel,
			Messages:         exec.callMessages,
			Tools:            exec.providerToolDefs,
			Options:          exec.llmOpts,
			GracefulTerminal: exec.gracefulTerminal,
		})
		switch decision.normalizedAction() {
		case HookActionContinue, HookActionModify:
			if llmReq != nil {
				prevModel := exec.llmModel
				exec.llmModel = llmReq.Model
				exec.callMessages = llmReq.Messages
				exec.providerToolDefs = filterToolsByTurnProfile(llmReq.Tools, ts.profile)
				exec.llmOpts = llmReq.Options
				nativeSearchAllowed := exec.useNativeSearch &&
					turnProfileToolAllowed(ts.profile, "web_search")
				if !nativeSearchAllowed {
					delete(exec.llmOpts, "native_search")
				}
				if strings.TrimSpace(exec.llmModel) != "" && exec.llmModel != prevModel {
					p.applyBeforeLLMModelRewrite(ts, exec)
					applyTurnThinkingOptions(exec, ts.agent, exec.activeProvider, true)
				}
			}
		case HookActionAbortTurn:
			cancelConfiguredStreamingLLM(turnCtx, exec)
			exec.abortedByHook = true
			return ControlBreak, nil
		case HookActionHardAbort:
			cancelConfiguredStreamingLLM(turnCtx, exec)
			_ = ts.requestHardAbort()
			exec.abortedByHardAbort = true
			return ControlBreak, nil
		}
	}

	al.emitEvent(
		runtimeevents.KindAgentLLMRequest,
		ts.eventMeta("runTurn", "turn.llm.request"),
		LLMRequestPayload{
			Model:         exec.llmModel,
			MessagesCount: len(exec.callMessages),
			ToolsCount:    len(exec.providerToolDefs),
			MaxTokens:     ts.agent.MaxTokens,
			Temperature:   ts.agent.Temperature,
		},
	)

	logger.DebugCF("agent", "LLM request",
		map[string]any{
			"agent_id":          ts.agent.ID,
			"iteration":         iteration,
			"model":             exec.llmModel,
			"messages_count":    len(exec.callMessages),
			"tools_count":       len(exec.providerToolDefs),
			"max_tokens":        ts.agent.MaxTokens,
			"temperature":       ts.agent.Temperature,
			"system_prompt_len": len(exec.callMessages[0].Content),
		})
	logger.DebugCF("agent", "Full LLM request",
		map[string]any{
			"iteration":     iteration,
			"messages_json": formatMessagesForLog(exec.callMessages),
			"tools_json":    formatToolsForLog(exec.providerToolDefs),
		})

	// Single LLM call per retry iteration (Phase 2 refactor: extracted to callLLMCore method
	// to enable handleHookReplay helper to perform same-iteration replay without burning the
	// main iteration budget. See plan same-iteration-replay-loop-with-reusable-boundedretry-primitive-20260717.)
	var err error
	maxRetries := p.Cfg.Agents.Defaults.MaxLLMRetries
	if maxRetries <= 0 {
		maxRetries = 2
	}
	backoffSecs := p.Cfg.Agents.Defaults.LLMRetryBackoffSecs
	if backoffSecs <= 0 {
		backoffSecs = 2
	}
	// The cooldown wait budget is INDEPENDENT of the transient retry budget
	// below, so it lives outside the loop. It carries its own wait counter
	// and its own cumulative wait time (the 30-minute ceiling is a TOTAL
	// for the turn, not a per-wait allowance).
	cooldownState := &cooldownWaitState{}
	for retry := 0; retry <= maxRetries; retry++ {
		// Phase 12.30: log LLM call start. Combined with the
		// transient-retry loop below to expose attempt index for
		// provider-side retry classification.
		//
		// tools_visible here is the count the LLM actually sees,
		// after SetAllowlist + ToProviderDefs projection in
		// Pipeline.setupLLMRequest. Compare against tools_total
		// (logged on phase_start) — when they diverge, the
		// phase allowlist gate is suppressing tools.
		if IsAgentDebugEnabled() {
			AgentDebugLLMCall(ts.turnID, ts.sessionKey, iteration, ts.currentGoalPhase(), len(exec.providerToolDefs))
		}
		// Phase 12.49 §3.5: canary drift check on every LLM call.
		// Phase 12.50 F2: pass iter for grep correlation.
		// Emits a warn-level event when tools_visible deviates from the
		// per-phase baseline (Plan §3.5 + §4.20 L2). Production canary
		// for the strict-mode rollout.
		//
		// Phase 12.80: the canary measures the EXECUTABLE tool set
		// (EffectiveToolCount), NOT the projected schema count. The
		// projection USED TO be frozen (agent_init.go:
		// SetProjectionFrozen(true)) so len(exec.providerToolDefs) was the
		// whole registry at every phase — comparing it against a
		// per-phase baseline fired on EVERY call and buried the real signal
		// (measured: 8.430 spurious OPEN + 732 CHECKPOINT events per log
		// window).
		//
		// P1 (plan checkpoint-misfire-fix) makes the projection
		// PHASE-SCOPED (narrow phases project only their allowlist), so
		// the projected count is no longer phase-independent. The canary
		// still measures the EXECUTABLE set — EffectiveToolCount() —
		// which is the policy signal and is unchanged by P1.
		//
		// The agent-aware variant is used so OPEN can be checked against
		// the agent's own resolved allowlist (OPEN is a RELATIVE phase).
		CanaryCheckToolsVisibleForAgent(
			ts.agent.Definition,
			string(ts.currentGoalPhase()),
			ts.agent.Tools.Count(),
			ts.agent.Tools.EffectiveToolCount(),
			iteration,
			ts.turnID,
			ts.sessionKey,
			ts.agent.Tools,
		)
		exec.response, err = p.callLLMCore(ctx, turnCtx, ts, exec, exec.callMessages, exec.providerToolDefs, iteration)
		if err == nil {
			// Phase 12.30: log LLM response with tool call summary.
			if IsAgentDebugEnabled() {
				toolSummaries := make([]AgentDebugToolCall, 0)
				if exec.response != nil {
					for _, tc := range exec.response.ToolCalls {
						toolSummaries = append(toolSummaries, AgentDebugToolCall{
							Name:        tc.Name,
							ArgsSummary: summarizeArgs(tc.Arguments),
						})
					}
				}
				// Tier 1.1: pass Usage for cache + token telemetry (T7.3 gate).
				var usage *providers.UsageInfo
				if exec.response != nil {
					usage = exec.response.Usage
				}
				AgentDebugLLMResponse(ts.turnID, ts.sessionKey, iteration, ts.currentGoalPhase(), usage, toolSummaries)
			}
			break
		}
		if ts.hardAbortRequested() && errors.Is(err, context.Canceled) {
			_ = ts.requestHardAbort()
			exec.abortedByHardAbort = true
			return ControlBreak, nil
		}
		if isConfiguredStreamingVisibleError(err) {
			break
		}

		if hasMediaRefs(exec.callMessages) && isVisionUnsupportedError(err) {
			return ControlBreak, visionUnsupportedModelError(
				exec.llmModelName,
				len(ts.agent.ImageCandidates) > 0,
			)
		}

		errMsg := strings.ToLower(err.Error())
		retryReason, isTransientError := transientLLMRetryReason(err)
		isContextError := !isTransientError && (strings.Contains(errMsg, "context_length_exceeded") ||
			strings.Contains(errMsg, "context window") ||
			strings.Contains(errMsg, "context_window") ||
			strings.Contains(errMsg, "maximum context length") ||
			strings.Contains(errMsg, "token limit") ||
			strings.Contains(errMsg, "too many tokens") ||
			strings.Contains(errMsg, "max_tokens") ||
			strings.Contains(errMsg, "invalidparameter") ||
			strings.Contains(errMsg, "prompt is too long") ||
			strings.Contains(errMsg, "request too large"))

		// Cooldown-aware wait, evaluated BEFORE the generic transient branch.
		//
		// The generic transient path would classify a typed cooldown
		// exhaustion as "rate_limit" and retry it after 2s/4s of backoff -
		// which can never outlast the 60s first standard cooldown, so the
		// error would be swallowed and the turn would give up. The cooldown
		// branch owns that case with its own budget.
		//
		// A billing-blocked candidate set reaches this point with ok=false
		// (billing is never waitable) and therefore falls through to the
		// typed error below: fail fast, no multi-hour sleep.
		if cdWait, cdKey, cdOk := cooldownAwareWait(turnCtx, err, cooldownState); cdOk {
			cooldownState.waits++
			cooldownState.waited += cdWait
			al.emitEvent(
				runtimeevents.KindAgentLLMRetry,
				ts.eventMeta("runTurn", "turn.llm.retry"),
				LLMRetryPayload{
					Attempt:           cooldownState.waits,
					MaxRetries:        cooldownWaitBudget,
					Reason:            "cooldown",
					Error:             err.Error(),
					Backoff:           cdWait,
					CooldownWait:      true,
					CooldownCandidate: cdKey,
				},
			)
			logger.WarnCF("agent", "All fallback candidates in cooldown, waiting for the shortest one to expire", map[string]any{
				"error":     err.Error(),
				"candidate": cdKey,
				"wait":      cdWait.String(),
				"waits":     cooldownState.waits,
				"waited":    cooldownState.waited.String(),
			})
			if sleepErr := sleepWithContext(turnCtx, cdWait); sleepErr != nil {
				if ts.hardAbortRequested() {
					_ = ts.requestHardAbort()
					return ControlBreak, nil
				}
				// Keep the typed cooldown error reachable through errors.As
				// while still reporting the interruption.
				err = &cooldownWaitAbortedError{waitErr: sleepErr, cooldownErr: err}
				break
			}
			// A cooldown wait must NOT consume a transient attempt slot.
			retry = retryCounterAfterCooldownWait(retry)
			continue
		}

		if isTransientError && retry < maxRetries {
			backoff := time.Duration(retry+1) * time.Duration(backoffSecs) * time.Second
			al.emitEvent(
				runtimeevents.KindAgentLLMRetry,
				ts.eventMeta("runTurn", "turn.llm.retry"),
				LLMRetryPayload{
					Attempt:    retry + 1,
					MaxRetries: maxRetries,
					Reason:     retryReason,
					Error:      err.Error(),
					Backoff:    backoff,
				},
			)
			logger.WarnCF("agent", "Transient LLM error, retrying after backoff", map[string]any{
				"error":   err.Error(),
				"reason":  retryReason,
				"retry":   retry,
				"backoff": backoff.String(),
			})
			if sleepErr := sleepWithContext(turnCtx, backoff); sleepErr != nil {
				if ts.hardAbortRequested() {
					_ = ts.requestHardAbort()
					return ControlBreak, nil
				}
				err = sleepErr
				break
			}
			continue
		}

		if isContextError && retry < maxRetries && !ts.opts.NoHistory {
			al.emitEvent(
				runtimeevents.KindAgentLLMRetry,
				ts.eventMeta("runTurn", "turn.llm.retry"),
				LLMRetryPayload{
					Attempt:    retry + 1,
					MaxRetries: maxRetries,
					Reason:     "context_limit",
					Error:      err.Error(),
				},
			)
			logger.WarnCF(
				"agent",
				"Context window error detected, attempting compression",
				map[string]any{
					"error": err.Error(),
					"retry": retry,
				},
			)

			if retry == 0 && !constants.IsInternalChannel(ts.channel) {
				al.bus.PublishOutbound(ctx, outboundMessageForTurn(
					ts,
					"Context window exceeded. Compressing history and retrying...",
				))
			}

			compactReq := &CompactHookRequest{
				SessionKey: ts.sessionKey,
				Reason:     ContextCompressReasonRetry,
				Budget:     ts.agent.ContextWindow,
			}
			if p.Hooks != nil {
				compactReq, _ = p.Hooks.BeforeCompact(ctx, compactReq)
			}
			if compactErr := p.ContextManager.Compact(ctx, &CompactRequest{
				SessionKey: compactReq.SessionKey,
				Reason:     compactReq.Reason,
				Budget:     compactReq.Budget,
			}); compactErr != nil {
				logger.WarnCF("agent", "Context overflow compact failed", map[string]any{
					"session_key": ts.sessionKey,
					"error":       compactErr.Error(),
				})
			}
			ts.refreshRestorePointFromSession(ts.agent)
			if asmResp, asmErr := p.ContextManager.Assemble(ctx, &AssembleRequest{
				SessionKey: ts.sessionKey,
				Budget:     ts.agent.ContextWindow,
				MaxTokens:  ts.agent.MaxTokens,
			}); asmErr == nil && asmResp != nil {
				exec.history = asmResp.History
				exec.summary = asmResp.Summary
			}
			contextualSkills := ts.activeSkills
			if ts.agent.ContextBuilder != nil {
				contextualSkills = ts.agent.ContextBuilder.ResolveActiveSkillsForContext(ts.activeSkills)
			}
			ts.recordSkillContextSnapshot(skillContextTriggerContextRetryRebuild, contextualSkills)
			stableHistory, protectedTurnTail := splitHistoryForActiveTurn(
				exec.history,
				ts.persistedMessagesSnapshot(),
			)
			buildMessages := func(trimmedHistory []providers.Message) []providers.Message {
				fullHistory := append(append([]providers.Message(nil), trimmedHistory...), protectedTurnTail...)
				rebuildPromptReq := promptBuildRequestForTurn(ts, fullHistory, exec.summary, "", nil, p.Cfg)
				rebuildPromptReq.ActiveSkills = append([]string(nil), contextualSkills...)
				rebuilt := ts.agent.ContextBuilder.BuildMessagesFromPrompt(rebuildPromptReq)
				return resolveMediaRefs(
					rebuilt,
					p.MediaStore,
					maxMediaSize,
					len(rebuilt)-len(protectedTurnTail),
				)
			}
			originalHistoryCount := len(exec.history)
			var fit bool
			var trimmedStableHistory []providers.Message
			trimmedStableHistory, exec.callMessages, fit = trimHistoryToFitContextWindow(
				stableHistory,
				func(trimmedHistory []providers.Message) []providers.Message {
					rebuilt := buildMessages(trimmedHistory)
					if exec.gracefulTerminal {
						if msg := ts.interruptHintMessage(); msg.Content != "" {
							return append(append([]providers.Message(nil), rebuilt...), msg)
						}
					}
					return rebuilt
				},
				ts.agent.ContextWindow,
				exec.providerToolDefs,
				ts.agent.MaxTokens,
			)
			exec.history = append(trimmedStableHistory, protectedTurnTail...)
			exec.messages = buildMessages(trimmedStableHistory)
			exec.currentTurnStart = len(exec.messages) - len(protectedTurnTail)
			if exec.gracefulTerminal {
				msgs := append([]providers.Message(nil), exec.messages...)
				if msg := ts.interruptHintMessage(); msg.Content != "" {
					exec.callMessages = append(msgs, msg)
				}
			}
			if dropped := originalHistoryCount - len(exec.history); dropped > 0 {
				logger.WarnCF("agent", "Trimmed rebuilt history after context retry compaction", map[string]any{
					"session_key":     ts.sessionKey,
					"retry":           retry,
					"dropped_msgs":    dropped,
					"remaining_msgs":  len(exec.history),
					"context_window":  ts.agent.ContextWindow,
					"max_tokens":      ts.agent.MaxTokens,
					"still_overlimit": !fit,
				})
			} else if !fit {
				logger.WarnCF("agent", "Context still exceeds budget after retry compaction rebuild", map[string]any{
					"session_key":         ts.sessionKey,
					"retry":               retry,
					"history_msgs":        len(exec.history),
					"protected_turn_msgs": len(protectedTurnTail),
					"context_window":      ts.agent.ContextWindow,
					"max_tokens":          ts.agent.MaxTokens,
				})
			}
			if !fit {
				err = fmt.Errorf(
					"context window still exceeded after retry compaction; refusing to drop active turn messages: %w",
					err,
				)
				break
			}
			continue
		}
		break
	}

	if err != nil {
		al.emitEvent(
			runtimeevents.KindAgentError,
			ts.eventMeta("runTurn", "turn.error"),
			ErrorPayload{
				Stage:   "llm",
				Message: err.Error(),
			},
		)
		logger.ErrorCF("agent", "LLM call failed",
			map[string]any{
				"agent_id":  ts.agent.ID,
				"iteration": iteration,
				"model":     exec.llmModel,
				"error":     err.Error(),
			})
		return ControlBreak, fmt.Errorf("LLM call failed after retries: %w", err)
	}

	// AfterLLM hook
	if p.Hooks != nil {
		originalResponseContent := exec.response.Content // Save before hook may overwrite — needed by HookActionReplay
		llmResp, decision := p.Hooks.AfterLLM(turnCtx, &LLMHookResponse{
			Meta:     ts.eventMeta("runTurn", "turn.llm.response"),
			Context:  cloneTurnContext(ts.turnCtx),
			Model:    exec.llmModel,
			Response: exec.response,
		})
		switch decision.normalizedAction() {
		case HookActionContinue, HookActionModify:
			if llmResp != nil && llmResp.Response != nil {
				exec.response = llmResp.Response
			}
		case HookActionReplay:
			// Diagnostic auto-recovery (Step 2): hook detected malformed tool call,
			// injects recovery message via response.Content, and requests retry.
			//
			// Phase 2 wiring: we keep the pre-Phase-1 message-mutation semantics for
			// the FIRST iteration (append original assistant + recovery to exec.messages
			// so the LLM has context), then hand off to handleHookReplay which runs a
			// BoundedRetry loop within the same iteration. Subsequent retries (if the
			// hook keeps returning Replay) append more context to exec.messages without
			// burning the main iteration budget. See plan
			// same-iteration-replay-loop-with-reusable-boundedretry-primitive-20260717.
			cancelConfiguredStreamingLLM(turnCtx, exec)
			if llmResp != nil && llmResp.Response != nil {
				exec.response = llmResp.Response
			}
			if originalResponseContent != "" {
				exec.messages = append(exec.messages, providers.Message{
					Role:    "assistant",
					Content: originalResponseContent,
				})
			}
			recoveryContent := ""
			if exec.response != nil && exec.response.Content != "" {
				recoveryContent = exec.response.Content
			}
			if recoveryContent != "" {
				exec.messages = append(exec.messages, providers.Message{
					Role:    "user",
					Content: recoveryContent,
				})
			}
			return p.handleHookReplay(ctx, turnCtx, ts, exec, iteration)
		case HookActionAbortTurn:
			cancelConfiguredStreamingLLM(turnCtx, exec)
			exec.abortedByHook = true
			return ControlBreak, nil
		case HookActionHardAbort:
			cancelConfiguredStreamingLLM(turnCtx, exec)
			_ = ts.requestHardAbort()
			exec.abortedByHardAbort = true
			return ControlBreak, nil
		}
	}

	// Post-LLM processing (save finishReason, reasoning, emit event, tool-call
	// path). Extracted to proceedPastLLM so handleHookReplay can route the same
	// processing on a recovered response without duplicating the logic at this
	// call site. See plan
	// same-iteration-replay-loop-with-reusable-boundedretry-primitive-20260717.
	return p.proceedPastLLM(ctx, turnCtx, ts, exec, iteration)
}

func (p *Pipeline) applyBeforeLLMModelRewrite(ts *turnState, exec *turnExecution) {
	if p == nil || ts == nil || ts.agent == nil || exec == nil {
		return
	}
	rawModel := strings.TrimSpace(exec.llmModel)
	if rawModel == "" {
		return
	}

	defaultProvider := "openai"
	if p.Cfg != nil {
		if provider := strings.TrimSpace(p.Cfg.Agents.Defaults.Provider); provider != "" {
			defaultProvider = provider
		}
	}
	defaultProvider = effectiveDefaultProvider(defaultProvider)
	candidates := resolveModelCandidates(p.Cfg, defaultProvider, rawModel, nil)
	exec.activeCandidates = candidates
	exec.activeModel = resolvedCandidateModel(candidates, rawModel)
	exec.llmModel = exec.activeModel
	exec.activeModelConfig = resolveActiveModelConfig(p.Cfg, ts.agent.Workspace, candidates, rawModel, defaultProvider)
}

// callLLMCore performs a single LLM call with streaming + fallback candidate
// support. It was extracted from the CallLLM method as part of Phase 2 so that
// the handleHookReplay helper can re-invoke the same call path during
// same-iteration replay without invoking the outer retry loop or bumping the
// iteration counter. See plan
// same-iteration-replay-loop-with-reusable-boundedretry-primitive-20260717.
func (p *Pipeline) callLLMCore(
	ctx context.Context,
	turnCtx context.Context,
	ts *turnState,
	exec *turnExecution,
	messagesForCall []providers.Message,
	toolDefsForCall []providers.ToolDefinition,
	iteration int,
) (*providers.LLMResponse, error) {
	// A1 (2026-11-17) — TURN-TAIL PHASE AFFORDANCE.
	//
	// The phase affordance (the <goal_phase> banner + the
	// <goal_phase_channel>) is APPENDED AT THE TAIL of the request, as a
	// dedicated USER message. It is NOT written into the turn-root user
	// message any more.
	//
	// WHY (measured, A1 2026-11-16/17): the turn-root user message sits at
	// wire INDEX 2 ([0] system, [1] assistant, [2] user) with ~138
	// messages after it. Rewriting it in place on a phase transition
	// changed bytes in the MIDDLE of the request, and since MiniMax caches
	// by PREFIX that invalidated the cache for every message after it — i.e.
	// the whole current turn. Measured: uncached / this-turn-traffic ~=
	// 1.00, and 80.6% of all uncached tokens were spent at phase
	// transitions.
	//
	// Controlled probe at the API level (real payload + real key):
	//   V-INPLACE (rewrite in place = old behavior) uncached 18.848
	//   V-TAIL    (one dedicated USER message at the tail) uncached  3.293
	//   V-NONE    (control)                             uncached  3.191
	// => V-TAIL is 5.7x better.
	//
	// WHY HERE (callLLMCore) AND NOT IN CallLLM: callLLMCore is the single
	// choke point every provider call goes through (main path, recall
	// path, hook-replay path). Appending here guarantees the affordance
	// is present on EVERY request and on exactly ONE request (it is
	// applied to the local slice, never to exec.messages — so it cannot
	// accumulate across iterations/phase transitions).
	//
	// 🐞 This also closes the stale-channel bug: <goal_phase_channel> used
	// to be appended ONCE at turn build (context.go) and never refreshed, so
	// it said "SET (iter 1)" in 100% of prompts that also carried a banner
	// (measured 35/35 on prompt_history.log) while the banner said the real
	// phase. The measured consequence was a misfire rate of 54.42% at
	// CHECKPOINT (metric: runtime event agent.tool.exec_skipped).
	// Rendering banner + channel TOGETHER here means they can never
	// disagree again.
	// The affordance string is captured ONCE and reused for BOTH the wire
	// append and the observability capture, so the captured bytes are
	// byte-identical to the bytes the provider receives BY CONSTRUCTION
	// (not a re-render that could drift). See phase_affordance_capture.go.
	phaseAffordance := phaseAffordanceText(phaseAffordanceRequest(ts.agent.ContextBuilder, ts, iteration))
	messagesForCall = appendPhaseAffordanceWithCapture(messagesForCall, phaseAffordance,
		phaseAffordanceCaptureInput{
			turnID:         ts.turnID,
			sessionKey:     ts.sessionKey,
			iteration:      iteration,
			phase:          string(ts.currentGoalPhase()),
			phaseStartIter: ts.currentPhaseStartIter(),
		})
	providerCtx, providerCancel := context.WithCancel(turnCtx)
	ts.setProviderCancel(providerCancel)
	defer func() {
		providerCancel()
		ts.clearProviderCancel(providerCancel)
	}()

	p.al.activeRequestsInc()
	defer p.al.activeRequestsDec()

	if response, handled, streamErr := p.tryConfiguredStreamingLLM(
		providerCtx,
		ts,
		exec,
		messagesForCall,
		toolDefsForCall,
	); handled {
		return response, streamErr
	}

	runCandidate := func(
		ctx context.Context,
		candidate providers.FallbackCandidate,
	) (*providers.LLMResponse, error) {
		candidateProvider, err := providerForFallbackCandidate(
			ts.agent,
			exec.activeProvider,
			exec.activeCandidates,
			candidate.Provider,
			candidate.Model,
		)
		if err != nil {
			return nil, err
		}
		callOpts := shallowCloneLLMOptions(exec.llmOpts)
		delete(callOpts, "thinking_level")
		candidateCfg := resolveActiveModelConfig(
			p.Cfg,
			ts.agent.Workspace,
			[]providers.FallbackCandidate{candidate},
			candidate.Model,
			p.Cfg.Agents.Defaults.Provider,
		)
		candidateThinking := thinkingSettingsFromModelConfig(candidateCfg)
		applyThinkingOption(callOpts, candidateProvider, candidateThinking, true, ts.agent.ID)
		exec.suppressReasoning = shouldSuppressReasoningFor(candidateThinking)
		return candidateProvider.Chat(ctx, messagesForCall, toolDefsForCall, candidate.Model, callOpts)
	}

	if len(exec.activeCandidates) > 1 && p.Fallback != nil {
		var (
			fbResult *providers.FallbackResult
			fbErr    error
		)
		if hasMediaRefs(messagesForCall) {
			fbResult, fbErr = p.Fallback.ExecuteImage(
				providerCtx,
				exec.activeCandidates,
				func(ctx context.Context, provider, model string) (*providers.LLMResponse, error) {
					candidate := providers.FallbackCandidate{Provider: provider, Model: model}
					for _, configured := range exec.activeCandidates {
						if configured.Provider == provider && configured.Model == model {
							candidate = configured
							break
						}
					}
					return runCandidate(ctx, candidate)
				},
			)
		} else {
			fbResult, fbErr = p.Fallback.ExecuteCandidate(
				providerCtx,
				exec.activeCandidates,
				runCandidate,
			)
		}
		if fbErr != nil {
			return nil, fbErr
		}
		if fbResult.Provider != "" && len(fbResult.Attempts) > 0 {
			logger.InfoCF(
				"agent",
				fmt.Sprintf("Fallback: succeeded with %s/%s after %d attempts",
					fbResult.Provider, fbResult.Model, len(fbResult.Attempts)+1),
				map[string]any{"agent_id": ts.agent.ID, "iteration": iteration},
			)
		}
		for _, candidate := range exec.activeCandidates {
			if candidate.StableKey() != fbResult.IdentityKey {
				continue
			}
			exec.llmModelName = resolvedCandidateModelName(
				[]providers.FallbackCandidate{candidate},
				exec.llmModelName,
			)
			break
		}
		return fbResult.Response, nil
	}
	return exec.activeProvider.Chat(providerCtx, messagesForCall, toolDefsForCall, exec.llmModel, exec.llmOpts)
}

// proceedPastLLM handles the post-LLM-response pipeline: saving finishReason
// to turnState, suppressing reasoning, publishing pico reasoning, emitting
// the LLM response event, then dispatching to either the no-tool-call path
// (direct answer or steering) or the tool-call normalization path.
//
// Phase 2 refactor: extracted from CallLLM so that handleHookReplay can return
// ControlContinue and the caller can chain into the same processing without
// having to repeat all of this code at the call site.
func (p *Pipeline) proceedPastLLM(
	ctx context.Context,
	turnCtx context.Context,
	ts *turnState,
	exec *turnExecution,
	iteration int,
) (Control, error) {
	al := p.al

	// Save finishReason to turnState for SubTurn truncation detection
	if innerTS := turnStateFromContext(ctx); innerTS != nil {
		innerTS.SetLastFinishReason(exec.response.FinishReason)
		if exec.response.Usage != nil {
			innerTS.SetLastUsage(exec.response.Usage)
		}
	}

	if exec.suppressReasoning {
		exec.response.Reasoning = ""
		exec.response.ReasoningContent = ""
		exec.response.ReasoningDetails = nil
	}
	reasoningContent := responseReasoningContent(exec.response)
	shouldPublishPicoToolCallInterim := ts.channel == "pico" && len(exec.response.ToolCalls) > 0
	if shouldPublishPicoToolCallInterim {
		// Pico tool-call turns publish their reasoning/content/tool summary as a
		// structured sequence after the tool-call payload is normalized below.
	} else if ts.channel == "pico" {
		if exec.streamingPublisher != nil && exec.streamingPublisher.ReasoningPublished() {
			if err := exec.streamingPublisher.FinalizeReasoning(turnCtx, reasoningContent); err != nil {
				logger.WarnCF("agent", "Failed to finalize streamed pico reasoning", map[string]any{
					"channel": ts.channel,
					"chat_id": ts.chatID,
					"error":   err.Error(),
				})
			}
		} else {
			// Publish pico thoughts before the turn context is canceled at return time.
			// The async variant can race with turn teardown and intermittently drop the
			// thought message in CI even though the LLM produced reasoning content.
			al.publishPicoReasoning(turnCtx, reasoningContent, ts.chatID, ts.sessionKey, exec.llmModelName)
		}
	} else {
		go al.handleReasoning(
			turnCtx,
			reasoningContent,
			ts.channel,
			al.targetReasoningChannelID(ts.channel),
		)
	}
	al.emitEvent(
		runtimeevents.KindAgentLLMResponse,
		ts.eventMeta("runTurn", "turn.llm.response"),
		LLMResponsePayload{
			ContentLen: len(exec.response.Content),
			ToolCalls:  len(exec.response.ToolCalls),
			HasReasoning: exec.response.Reasoning != "" || exec.response.ReasoningContent != "" ||
				len(exec.response.ReasoningDetails) > 0,
			// F5: surface the provider's finish_reason so a truncated
			// response is visible in the event log instead of having to be
			// inferred from content_len==0.
			FinishReason: exec.response.FinishReason,
		},
	)

	llmResponseFields := map[string]any{
		"agent_id":       ts.agent.ID,
		"iteration":      iteration,
		"content_chars":  len(exec.response.Content),
		"tool_calls":     len(exec.response.ToolCalls),
		"reasoning":      exec.response.Reasoning,
		"target_channel": al.targetReasoningChannelID(ts.channel),
		"channel":        ts.channel,
	}
	if exec.response.Usage != nil {
		llmResponseFields["prompt_tokens"] = exec.response.Usage.PromptTokens
		llmResponseFields["completion_tokens"] = exec.response.Usage.CompletionTokens
		llmResponseFields["total_tokens"] = exec.response.Usage.TotalTokens
	}
	logger.DebugCF("agent", "LLM response", llmResponseFields)

	// No-tool-call path: steering check and direct response
	if len(exec.response.ToolCalls) == 0 || exec.gracefulTerminal {
		// Phase 5: evaluate goal-lifecycle recovery triggers (empty text + text-only streak).
		// Only fires when a goal is active. RecoveryAction determines whether we
		// re-invoke LLM in the same iteration, force-complete, or archive.
		if (ts.hasGoal() || ts.currentGoalPhase() == GoalPhaseSet) && !exec.gracefulTerminal {
			if action, msg := evaluateRecovery(ts, RecoveryContext{
				Phase:     string(ts.currentGoalPhase()),
				Iteration: iteration,
				// Phase 12.54: TextEmpty = Content=="" only. Reasoning is
				// internal thinking; reasoning-only = the model is silent.
				TextEmpty:              exec.response.Content == "",
				HasToolCalls:           false,
				MaxIterations:          ts.iterationCap,
				PostCompleteGoalReport: ts.postCompleteGoalReportSent,
				ToolKnowledgeRegistry:  ts.agent.Tools,
				// F5: provider-reported finish_reason — lets the recovery
				// layer tell "cut off by the token limit" apart from
				// "the model returned an empty response".
				FinishReason: finishReasonOf(exec.response),
			}); action != RecoveryNone {
				// Phase 12.56: publish the LLM's spoken text BEFORE recovery
				// intervenes — text-only responses carry content the user
				// should read even though the turn continues (retry forces
				// the LLM to act, not to re-say). Best-effort + void.
				publishTextOnlyBeforeRecovery(ctx, ts, exec)
				// Phase 12.27: RecoveryRetryNextIteration (Open phase only)
				// — carry the message forward via ts.pendingRecoveryMessage
				// and let the caller bump iter naturally. Do NOT invoke
				// RecallLLM (Phase 12.26) for this path — RecallLLM is for
				// SAME-iteration re-prompts only.
				if action == RecoveryRetryNextIteration {
					ts.pendingRecoveryMessage = msg
					logger.InfoCF("agent", "Text-only next-iter recovery: msg carried forward", map[string]any{
						"agent_id":        ts.agent.ID,
						"iteration":       iteration,
						"phase":           string(ts.currentGoalPhase()),
						"msg_len":         len(msg),
						"recovery_action": actionName(action),
					})
					return ControlContinue, nil
				}
				return p.handleGoalRecovery(ctx, turnCtx, ts, exec, iteration, action, msg)
			}
		}

		responseContent := exec.response.Content
		// Phase 12.54 (owner decision 2026-08-07): reasoning is the LLM's
		// internal thinking — NEVER promoted to main Content. reasoning-only
		// (Content=="") means the model thought but did not speak; the empty
		// response falls through to applyFallbackForEmptyResponse.
		// Phase 11: capture LLM text output so complete_goal can use it as
		// the final user reply when the tool's `summary` arg is empty.
		ts.assistantText = responseContent
		if steerMsgs := al.dequeueSteeringMessagesForScope(ts.sessionKey); len(steerMsgs) > 0 {
			cancelConfiguredStreamingLLM(turnCtx, exec)
			logger.InfoCF("agent", "Steering arrived after direct LLM response; continuing turn",
				map[string]any{
					"agent_id":       ts.agent.ID,
					"iteration":      iteration,
					"steering_count": len(steerMsgs),
				})
			exec.pendingMessages = append(exec.pendingMessages, steerMsgs...)
			return ControlContinue, nil
		}

		// G2: the F5 branch above only catches a truncated response whose
		// content is EMPTY (TextEmpty). A response the provider cut off
		// mid-way while STILL carrying text fell through to here and
		// reached the user verbatim with no warning. Name the truncation
		// on the final answer instead of letting the cut-off pass silently.
		responseContent = withTruncationNotice(responseContent, exec.response)

		exec.finalContent = responseContent
		logger.InfoCF("agent", "LLM response without tool calls (direct answer)",
			map[string]any{
				"agent_id":      ts.agent.ID,
				"iteration":     iteration,
				"content_chars": len(exec.finalContent),
			})
		return ControlBreak, nil
	}
	cancelConfiguredStreamingLLM(turnCtx, exec)

	// Tool-call path: normalize and prepare for tool execution
	exec.normalizedToolCalls = make([]providers.ToolCall, 0, len(exec.response.ToolCalls))
	for _, tc := range exec.response.ToolCalls {
		exec.normalizedToolCalls = append(exec.normalizedToolCalls, providers.NormalizeToolCall(tc))
	}

	// Phase 12.44 (owner directive 2026-08-03 + Q-E): the final-report iter
	// runs AFTER complete_goal — tools are locked by design (the Phase 12.7
	// goalCompleteReportHintText already tells the LLM "Tools are now locked —
	// do NOT call any tools"). Strip ALL tool calls here: they are NEVER
	// executed; only the LLM's text is taken for the user.
	// F23A: LLM drift at this iter is an anomaly → fail-fast in logs (not
	// swallowed silently). At most one warning per turn.
	if ts.pendingFinalReportIter && len(exec.normalizedToolCalls) > 0 {
		names := make([]string, 0, len(exec.normalizedToolCalls))
		for _, tc := range exec.normalizedToolCalls {
			names = append(names, tc.Name)
		}
		logger.WarnCF("agent", "Final-report iter: tool call(s) stripped (LLM drift; tools locked by design)",
			map[string]any{
				"agent_id":    ts.agent.ID,
				"iteration":   iteration,
				"tool_count":  len(names),
				"tool_names":  names,
				"session_key": ts.sessionKey,
				"turn_id":     ts.turnID,
			})
		exec.normalizedToolCalls = []providers.ToolCall{}
	}

	// Phase 12.61 (MiniMax 400 2013 root cause): rewrite tool-call ids khi CẦN
	// (trùng id đã tồn tại trong exec.messages / trùng trong batch / id rỗng) —
	// id unique giữ nguyên format provider. Đặt SAU strip site (final-report
	// iter): strip không gọi helper → toolCallSeq không đổi (T11b guard).
	if len(exec.normalizedToolCalls) > 0 {
		exec.normalizedToolCalls = ts.rewriteToolCallIDs(
			exec.normalizedToolCalls,
			collectToolCallIDs(exec.messages),
			time.Now,
		)
	}

	toolNames := make([]string, 0, len(exec.normalizedToolCalls))
	for _, tc := range exec.normalizedToolCalls {
		toolNames = append(toolNames, tc.Name)
	}
	logger.InfoCF("agent", "LLM requested tool calls",
		map[string]any{
			"agent_id":  ts.agent.ID,
			"tools":     toolNames,
			"count":     len(exec.normalizedToolCalls),
			"iteration": iteration,
		})

	exec.allResponsesHandled = len(exec.normalizedToolCalls) > 0
	assistantMsg := providers.Message{
		Role:             "assistant",
		Content:          exec.response.Content,
		ModelName:        exec.llmModelName,
		ReasoningContent: reasoningContent,
		ReasoningDetails: exec.response.ReasoningDetails,
	}
	for _, tc := range exec.normalizedToolCalls {
		argumentsJSON, _ := json.Marshal(tc.Arguments)
		toolFeedbackExplanation := toolFeedbackExplanationForToolCall(
			ts,
			exec.response,
			tc,
			exec.messages,
		)
		extraContent := tc.ExtraContent
		if strings.TrimSpace(toolFeedbackExplanation) != "" {
			if extraContent == nil {
				extraContent = &providers.ExtraContent{}
			}
			extraContent.ToolFeedbackExplanation = toolFeedbackExplanation
		}
		thoughtSignature := ""
		if tc.Function != nil {
			thoughtSignature = tc.Function.ThoughtSignature
		}
		assistantMsg.ToolCalls = append(assistantMsg.ToolCalls, providers.ToolCall{
			ID:   tc.ID,
			Type: "function",
			Name: tc.Name,
			Function: &providers.FunctionCall{
				Name:             tc.Name,
				Arguments:        string(argumentsJSON),
				ThoughtSignature: thoughtSignature,
			},
			ExtraContent:     extraContent,
			ThoughtSignature: thoughtSignature,
		})
	}
	exec.messages = append(exec.messages, assistantMsg)
	if !ts.opts.NoHistory {
		// Persist a display-only progress context on tool-call messages so the
		// web transcript can render "📊 #3/250 · Goal-Checkpoint" per call.
		if len(assistantMsg.ToolCalls) > 0 {
			assistantMsg.IterContext = toolFeedbackIterContext(ts)
		}
		ts.agent.Sessions.AddFullMessage(ts.sessionKey, assistantMsg)
		ts.recordPersistedMessage(assistantMsg)
		ts.ingestMessage(turnCtx, al, assistantMsg)
	}
	if shouldPublishPicoToolCallInterim {
		al.publishPicoToolCallInterim(
			turnCtx,
			ts,
			exec.llmModelName,
			reasoningContent,
			exec.response.Content,
			exec.normalizedToolCalls,
		)
	}
	return ControlToolLoop, nil
}

func providerForFallbackCandidate(
	agent *AgentInstance,
	activeProvider providers.LLMProvider,
	activeCandidates []providers.FallbackCandidate,
	provider string,
	model string,
) (providers.LLMProvider, error) {
	if agent != nil {
		if cp, ok := agent.CandidateProviders[providers.ModelKey(provider, model)]; ok && cp != nil {
			return cp, nil
		}
	}
	if activeProvider == nil {
		return nil, fmt.Errorf("fallback model %q has no active provider", model)
	}
	return activeProvider, nil
}

// cooldownWaitState tracks the cooldown-wait budget of a single turn.
//
// The cooldown budget is deliberately INDEPENDENT of the transient retry
// budget (max_llm_retries): the transient budget is a couple of seconds of
// backoff, which can never outlast the 60s first standard cooldown. This
// state therefore carries its own wait counter AND its own cumulative wait
// time, so that the ceiling is a TOTAL for the turn rather than a per-wait
// allowance.
type cooldownWaitState struct {
	// waits is the number of cooldown waits already performed this turn.
	waits int
	// waited is the cumulative time already spent waiting this turn.
	waited time.Duration
}

// cooldownAwareWait decides whether err justifies a cooldown wait, and how
// long that wait may be.
//
// It returns (wait, candidateKey, true) only when ALL of the following hold:
//
//   - err is a *providers.CooldownExhaustedError (every fallback candidate
//     was skipped because it was in cooldown);
//   - the cooldown wait budget still has a slot left;
//   - at least one candidate is in a WAITABLE standard cooldown. A billing
//     disable is NEVER waited on: it is an operator-level condition that
//     outlives any turn, so a billing-only set fails fast.
//
// The returned wait covers the cooldown expiry PLUS the grace period, and it
// is capped so that the CUMULATIVE wait of the turn stays within
// cooldownWaitCeiling and within the turn's own deadline.
//
// The cap is a REFUSAL, not a partial wait: if the cooldown expiry plus the
// grace does not fit, the wait is refused entirely. Sleeping only part of
// the cooldown and then retrying would re-enter the very same all-skipped
// state, so it is strictly worse than failing fast with the typed error.
func cooldownAwareWait(
	ctx context.Context,
	err error,
	st *cooldownWaitState,
) (time.Duration, string, bool) {
	if err == nil || st == nil {
		return 0, "", false
	}

	var ce *providers.CooldownExhaustedError
	if !errors.As(err, &ce) {
		return 0, "", false
	}

	// The cooldown budget is exhausted.
	if st.waits >= cooldownWaitBudget {
		return 0, "", false
	}

	// No waitable standard cooldown: billing-only (or nothing waitable).
	shortest, ok := ce.ShortestWaitable()
	if !ok {
		return 0, "", false
	}
	if shortest.CooldownRemaining <= 0 {
		return 0, "", false
	}

	// The grace period is part of the wait and must fit in the same budget.
	total := shortest.CooldownRemaining + cooldownGracePeriod

	// Cap 1: the cumulative ceiling for the whole turn.
	ceilingLeft := cooldownWaitCeiling - st.waited
	if ceilingLeft <= 0 || total > ceilingLeft {
		return 0, "", false
	}

	// Cap 2: the turn's own deadline.
	if dl, hasDeadline := ctx.Deadline(); hasDeadline {
		deadlineLeft := time.Until(dl)
		if deadlineLeft <= 0 || total > deadlineLeft {
			return 0, "", false
		}
	}

	return total, shortest.IdentityKey, true
}

// retryCounterAfterCooldownWait returns the retry counter for the next loop
// iteration after a cooldown wait.
//
// The retry loop is `for retry := 0; retry <= maxRetries; retry++`, so a
// `continue` inside it consumes one transient attempt slot. That would make
// the two budgets COUPLED: two cooldown waits would eat two of the three
// transient slots (maxRetries=2) and silently disable the generic transient
// retry. Decrementing the counter here cancels the loop's post-statement
// increment, so a cooldown wait consumes NO transient slot and the transient
// attempt budget stays exactly maxRetries+1.
//
// This function is the single source of truth for that arithmetic.
func retryCounterAfterCooldownWait(retry int) int {
	return retry - 1
}

// cooldownWaitAbortedError reports that a cooldown wait was interrupted (the
// turn context ended while sleeping) while carrying the original typed
// cooldown error.
//
// It unwraps to BOTH errors, so errors.Is(err, context.Canceled) keeps
// working AND errors.As(err, &cooldownErr) still finds the typed
// *providers.CooldownExhaustedError. Replacing the cooldown error with the
// sleep error would lose the information about WHICH candidate was in
// cooldown and for how long.
type cooldownWaitAbortedError struct {
	waitErr     error
	cooldownErr error
}

func (e *cooldownWaitAbortedError) Error() string {
	return fmt.Sprintf("cooldown wait aborted (%v): %v", e.waitErr, e.cooldownErr)
}

// Unwrap exposes both the interruption and the typed cooldown error.
func (e *cooldownWaitAbortedError) Unwrap() []error {
	return []error{e.waitErr, e.cooldownErr}
}

func transientLLMRetryReason(err error) (string, bool) {
	if err == nil {
		return "", false
	}

	// A typed cooldown exhaustion is owned by the cooldown-aware wait, NOT by
	// this path. The generic backoff is a couple of seconds and can never
	// outlast a standard cooldown (60s and up), so letting it fall through
	// to the string matching below would burn the transient budget and then
	// give up.
	var cooldownErr *providers.CooldownExhaustedError
	if errors.As(err, &cooldownErr) {
		return "", false
	}

	if failErr := providers.ClassifyError(err, "", ""); failErr != nil {
		switch failErr.Reason {
		case providers.FailoverTimeout:
			if failErr.Status >= 500 {
				return "server_error", true
			}
			return "timeout", true
		case providers.FailoverNetwork:
			return "network", true
		case providers.FailoverRateLimit, providers.FailoverOverloaded:
			return "rate_limit", true
		}
	}

	errMsg := strings.ToLower(err.Error())
	if errors.Is(err, context.DeadlineExceeded) ||
		strings.Contains(errMsg, "deadline exceeded") ||
		strings.Contains(errMsg, "client.timeout") ||
		strings.Contains(errMsg, "timed out") ||
		strings.Contains(errMsg, "timeout exceeded") {
		return "timeout", true
	}

	if strings.Contains(errMsg, "connection reset") ||
		strings.Contains(errMsg, "connection refused") ||
		strings.Contains(errMsg, "broken pipe") ||
		strings.Contains(errMsg, "no such host") ||
		strings.Contains(errMsg, "network is unreachable") ||
		strings.Contains(errMsg, "read tcp") ||
		strings.Contains(errMsg, "write tcp") ||
		strings.Contains(errMsg, "eof") {
		return "network", true
	}

	return "", false
}

// handleHookReplay runs the BoundedRetry loop for AfterLLM hook replay
// decisions. The caller (HookActionReplay case in CallLLM) has already:
//
//  1. Called the LLM once (initial response in exec.response).
//  2. Run the AfterLLM hook, which returned HookActionReplay (response
//     modified to recovery content).
//  3. Appended the original assistant content + recovery to exec.messages
//     so the LLM has proper context for the re-call.
//
// handleHookReplay then loops up to ts.replayCap times (BoundedRetry primitive),
// re-calling the LLM and re-firing the hook. On each Replay decision, the
// latest pre-hook LLM response + new recovery content is appended to
// exec.messages so the next LLM call has context. The loop exits when:
//
//   - Hook returns Continue/Modify → RetryDecisionDone → coordinator runs
//     the recovered response through the tool loop.
//   - Hook returns AbortTurn/HardAbort → RetryDecisionAbort → coordinator
//     breaks the turn.
//   - BoundedRetry cap is exhausted → graceful ControlContinue + warn
//     event so the coordinator bumps iteration and retries from a clean slate
//     (preserves the original "replay burns an iteration" behavior as a
//     safety net for runaway hooks).
//
// Phase 2 of plan
// same-iteration-replay-loop-with-reusable-boundedretry-primitive-20260717.
func (p *Pipeline) handleHookReplay(
	ctx context.Context,
	turnCtx context.Context,
	ts *turnState,
	exec *turnExecution,
	iteration int,
) (Control, error) {
	al := p.al

	decision, err := BoundedRetry(ctx, RetryConfig{
		Name:        "hook_replay",
		MaxAttempts: ts.replayCap,
		OnRetry: func(rc RetryContext, _ string) {
			al.emitEvent(
				runtimeevents.KindAgentLLMReplayAttempt,
				ts.eventMeta("runTurn", "turn.llm.replay.attempt"),
				LLMReplayAttemptPayload{
					Iteration: iteration,
					Attempt:   rc.Attempt + 1, // 1-indexed for humans
					Remaining: rc.Remaining,
					ElapsedMs: rc.Elapsed.Milliseconds(),
				},
			)
			// Phase 12.30: log retry attempt.
			if IsAgentDebugEnabled() {
				AgentDebugRetryAttempt(
					ts.turnID,
					ts.sessionKey,
					iteration,
					ts.currentGoalPhase(),
					rc.Attempt+1,
					"HookReplay",
				)
			}
			logger.DebugCF("agent", "Replaying LLM (same iteration)", map[string]any{
				"agent_id":  ts.agent.ID,
				"iteration": iteration,
				"attempt":   rc.Attempt + 1,
				"remaining": rc.Remaining,
			})
		},
		OnExhausted: func(rc RetryContext) {
			al.emitEvent(
				runtimeevents.KindAgentLLMReplayExhausted,
				ts.eventMeta("runTurn", "turn.llm.replay.exhausted"),
				LLMReplayExhaustedPayload{
					Iteration: iteration,
					Attempts:  rc.MaxAttempts,
					ElapsedMs: rc.Elapsed.Milliseconds(),
				},
			)
			logger.WarnCF("agent", "Replay cap exhausted, treating as continue", map[string]any{
				"agent_id":  ts.agent.ID,
				"iteration": iteration,
				"cap":       rc.MaxAttempts,
			})
			// Phase 6 Hook 3: BoundedRetry exhausted during LLM replay. If a
			// goal is active, archive it via Hook 1 (finalizeGoalOnTurnEnd)
			// with the bexhausted reason so the next session sees why this
			// goal did not complete. Phase 5's goalArchiveRequested flag is
			// also set so callers in the iteration loop can detect it.
			if ts.hasGoal() {
				ts.goalArchiveRequested = true
				if err := ts.finalizeGoalOnTurnEnd(GoalAbortReasonBexhausted + ":hook_replay"); err != nil {
					logger.WarnCF("agent", "Hook 3: finalizeGoalOnTurnEnd failed",
						map[string]any{"error": err.Error()})
				}
			}
		},
	}, func(ctx context.Context, rc RetryContext) (RetryDecision, error) {
		// Make the LLM call. callLLMCore uses exec.callMessages which already
		// contains the appended context from the caller (first attempt) or
		// the previous attempt's HookActionReplay handler (subsequent attempts).
		resp, err := p.callLLMCore(ctx, turnCtx, ts, exec, exec.callMessages, exec.providerToolDefs, iteration)
		if err != nil {
			return RetryDecisionAbort, err
		}
		if resp != nil {
			exec.response = resp
		}

		// Save the pre-hook LLM response content (for context appending if the
		// hook requests another Replay).
		preHookContent := ""
		if exec.response != nil {
			preHookContent = exec.response.Content
		}

		// Run AfterLLM hook on the new response.
		if p.Hooks == nil {
			return RetryDecisionDone, nil
		}
		llmResp, hookDecision := p.Hooks.AfterLLM(turnCtx, &LLMHookResponse{
			Meta:     ts.eventMeta("runTurn", "turn.llm.response"),
			Context:  cloneTurnContext(ts.turnCtx),
			Model:    exec.llmModel,
			Response: exec.response,
		})

		switch hookDecision.normalizedAction() {
		case HookActionContinue, HookActionModify:
			if llmResp != nil && llmResp.Response != nil {
				exec.response = llmResp.Response
			}
			return RetryDecisionDone, nil
		case HookActionReplay:
			if llmResp != nil && llmResp.Response != nil {
				exec.response = llmResp.Response
			}
			// Append the previous LLM response (assistant) + new recovery
			// (user) so the next LLM call has full context.
			if preHookContent != "" {
				exec.messages = append(exec.messages, providers.Message{
					Role:    "assistant",
					Content: preHookContent,
				})
			}
			recoveryContent := ""
			if exec.response != nil {
				recoveryContent = exec.response.Content
			}
			if recoveryContent != "" {
				exec.messages = append(exec.messages, providers.Message{
					Role:    "user",
					Content: recoveryContent,
				})
			}
			cancelConfiguredStreamingLLM(turnCtx, exec)
			return RetryDecisionRetry, nil
		case HookActionAbortTurn:
			exec.abortedByHook = true
			return RetryDecisionAbort, nil
		case HookActionHardAbort:
			_ = ts.requestHardAbort()
			exec.abortedByHardAbort = true
			return RetryDecisionAbort, nil
		}
		return RetryDecisionDone, nil
	})
	if err != nil {
		return ControlBreak, err
	}
	if decision == RetryDecisionAbort {
		if exec.abortedByHardAbort {
			return ControlBreak, nil
		}
		if exec.abortedByHook {
			return ControlBreak, fmt.Errorf("hook requested turn abort")
		}
	}
	// RetryDecisionDone OR exhausted retry → return ControlContinue.
	// Coordinator bumps iteration normally (for Done: pre-LLM processing
	// will run with the recovered response; for exhausted: clean re-attempt).
	return ControlContinue, nil
}

// publishTextOnlyBeforeRecovery publishes the LLM's spoken text (a
// no-tool-call response with non-empty Content) to the user BEFORE recovery
// retry intervenes. Text-only responses carry content the LLM intended for
// the user; the retry forces the LLM to ACT (call a tool), not to re-say —
// so the words are sent once and kept. Void + best-effort (PublishToUser
// semantics: no fail path by design).
//
// The message carries the 💬 text-only header ("💬 <turnID> (#iter/cap)
// Goal-<phase>" + blank line + text). This path fires only at
// Open/Checkpoint/Final — SET text-only is a valid turn end (no recovery,
// TextOnlySilent) and POST-FINAL is silent by design, so the header never
// appears at those phases.
//
// Phase 12.56 wire: called at (1) the no-tool-call branch of CallLLM before
// dispatching same-iter/next-iter recovery, and (2) inside
// handleGoalRecovery for attempts > 0 before re-prompting again. Tool-call
// responses are excluded (they have their own publish flow).
func publishTextOnlyBeforeRecovery(ctx context.Context, ts *turnState, exec *turnExecution) {
	if exec == nil || exec.response == nil {
		return
	}
	if exec.response.Content == "" || len(exec.response.ToolCalls) > 0 {
		return
	}
	text := exec.response.Content
	// G2: the text-only recovery path is the OTHER user-visible surface
	// for a truncated response that still carries text (F5 only owns the
	// empty case). Name the cut-off here too, before the 💬 header is
	// prepended, so the notice sits at the end of the spoken text.
	text = withTruncationNotice(text, exec.response)
	if header := iterContextHeader(ts, ts.currentGoalPhase(), iconTextOnly); header != "" {
		text = header + "\n\n" + text
	}
	ts.PublishToUser(ctx, text)
}

// handleGoalRecovery processes a recovery trigger using a same-iteration
// BoundedRetry loop, restoring the original Phase 5 design intent (plan
// §5.3, recovery_goal.go:8).
//
// Wire-up replaces applyRecoveryAction (Phase 12.10 iter-bump pattern) with
// a BoundedRetry loop inside this function. The caller (CallLLM outer loop)
// receives ControlContinue (retry successful, response populated) or
// ControlBreak (recovery exhausted → goal archived) without any iteration
// bump in either case.
//
// Per-attempt flow:
//  1. Caller already invoked callLLMCore once; response is in exec.response.
//  2. Evaluate recovery triggers on that response.
//  3. If RecoveryNone → return Done (response is good, caller continues).
//  4. If RecoveryRetrySameIteration / RecoveryForceComplete → set
//     pendingRecoveryMessage, return Retry.
//  5. If RecoveryArchiveGoal → archive + return Abort (turn ends).
//
// On retry, BoundedRetry invokes the wrapped func again, which:
//   - Rebuilds callMessages with the pendingRecoveryMessage injected
//   - Re-runs callLLMCore
//   - Re-evaluates recovery
//
// Exhausted → archive goal + return ControlBreak.
func (p *Pipeline) handleGoalRecovery(
	ctx context.Context,
	turnCtx context.Context,
	ts *turnState,
	exec *turnExecution,
	iteration int,
	action RecoveryAction,
	msg string,
) (Control, error) {
	al := p.al
	logFields := map[string]any{
		"agent_id":  ts.agent.ID,
		"iteration": iteration,
		"action":    actionName(action),
	}
	if msg != "" {
		logFields["message"] = msg
	}
	logger.InfoCF("agent", "Goal-lifecycle recovery action (same-iter BoundedRetry)", logFields)

	// Phase 12.37 D4: counter is IN-PER-ITER budget (cap=3). Do NOT reset
	// between attempts — counter must persist across same-iter retries so
	// the 3-attempt budget is enforced across the entire BoundedRetry loop.
	// Pre-12.37 reset was correct only because cap was 2 (bool one-shot);
	// with cap=3 the counter must accumulate. Sibling counters (text-only,
	// toolExec) still reset because their triggers have per-iter caps with
	// distinct semantics (text-only is escalation; toolExec is per-tool).
	ts.textOnlySoftRetriesDone = 0
	ts.textOnlyHardRetriesDone = 0
	ts.toolExecRecoveryAttempts = nil

	decision, err := BoundedRetry(ctx, RetryConfig{
		Name: "goal_recovery",
		// G3 (2026-12-17): 4 attempts, not 3.
		//
		// The goal-recovery ladder gives the model 3 retries (soft, soft,
		// hard) and archives the goal on the NEXT event. Each retry is one
		// extra provider call, so 3 retries + 1 archive event = 4 calls.
		//
		// Pre-G3 this was 3, and it WORKED only because the double-count
		// reached the cap one evaluation early: the counter hit
		// EmptyResponseRecoveryCap=3 after 3 evaluations instead of 4.
		// With the honest counter (one increment per real event) the
		// archive branch was never reached inside the loop: the retry
		// budget ran out instead, which archives with the GENERIC reason
		// and returns ControlContinue (the turn then ends with the
		// "max_tool_iterations" message instead of the accurate fallback).
		//
		// With MaxAttempts=4 the ladder is honest end to end: 3 hints to
		// the model (soft, soft, hard), then the archive event.
		MaxAttempts: 4,
		RetryDelays: recoveryBackoffDelays, // Phase 12.55 Q4: 3s/6s/10s
		OnRetry: func(rc RetryContext, _ string) {
			logger.InfoCF("agent", "Goal recovery retry (same iteration)", map[string]any{
				"agent_id":  ts.agent.ID,
				"iteration": iteration,
				"attempt":   rc.Attempt + 1,
				"remaining": rc.Remaining,
			})
			// Phase 12.30: log retry attempt.
			if IsAgentDebugEnabled() {
				AgentDebugRetryAttempt(
					ts.turnID,
					ts.sessionKey,
					iteration,
					ts.currentGoalPhase(),
					rc.Attempt+1,
					"GoalRecovery",
				)
			}
		},
		OnExhausted: func(rc RetryContext) {
			logger.WarnCF("agent", "Goal recovery exhausted, archiving goal", map[string]any{
				"agent_id":  ts.agent.ID,
				"iteration": iteration,
				"cap":       rc.MaxAttempts,
			})
			if ts.hasGoal() && !ts.goalArchiveRequested {
				ts.goalArchiveRequested = true
				// Phase 12.13: stamp abort_reason with phase-specific value
				// when the failure was a phase-specific lifecycle tool stuck
				// (set_goal/goal_progress/complete_goal fail 2x in a row).
				// Phase 12.53b D-F1: persist the real stuck count too
				// (stuckArchiveParams resolves reason+count from one phase).
				abortReason, stuckCount := ts.stuckArchiveParams(GoalAbortReasonBexhausted + ":goal_recovery")
				if _, finalizeErr := ts.finalizeGoalOnTurnEndWithCount(abortReason, stuckCount); finalizeErr != nil {
					logger.WarnCF("agent", "Goal recovery: finalizeGoalOnTurnEnd failed",
						map[string]any{"error": finalizeErr.Error()})
				}
			}
		},
	}, func(attemptCtx context.Context, rc RetryContext) (RetryDecision, error) {
		// Evaluate recovery triggers on the (possibly fresh) response.
		// For attempts > 0, re-invoke RecallLLM with pendingRecoveryMessage
		// injected into callMessages. Attempt 0 uses the response already
		// populated by the caller (CallLLM line 162-318).
		if rc.Attempt > 0 {
			logger.InfoCF("agent", "handleGoalRecovery attempt>0 enter", map[string]any{
				"agent_id":          ts.agent.ID,
				"iteration":         iteration,
				"attempt":           rc.Attempt,
				"pendingMsg":        msg,
				"callMsgsLenBefore": len(exec.callMessages),
			})
			ts.pendingRecoveryMessage = msg
			// Rebuild callMessages — mirrors the line 73-109 logic
			// (interruptHintMessage + pendingRecoveryMessage injection).
			exec.callMessages = append([]providers.Message{}, exec.messages...)
			if msg := ts.interruptHintMessage(); msg.Content != "" {
				exec.callMessages = append(exec.callMessages, msg)
			}
			if ts.pendingRecoveryMessage != "" {
				exec.callMessages = append(exec.callMessages, providers.Message{
					Role:    "user",
					Content: ts.pendingRecoveryMessage,
				})
				// Auto-load telemetry (R2 — same-iteration retry): the
				// message is entering the LLM context here, so this is an
				// INJECTION point.
				countRecoveryAutoLoadInject(ts, ts.pendingRecoveryMessage)
			}
			// Clear pendingRecoveryMessage after consumption so subsequent
			// attempts within this iteration do not re-inject the same hint.
			ts.pendingRecoveryMessage = ""

			// Phase 12.26 (Q5A): RecallLLM wraps callLLMCore with transient
			// retry semantics. For handleGoalRecovery, the 4-counter reset
			// already runs at outer entry (line 1133-1143) BEFORE BoundedRetry
			// so attempt 0 can re-evaluate fresh. setupFunc passes nil here
			// because per-attempt setup (msg injection) is OUTSIDE RecallLLM.
			resp, callErr := p.RecallLLM(attemptCtx, turnCtx, ts, exec, iteration, "handleGoalRecovery", nil)
			if callErr != nil {
				return RetryDecisionAbort, callErr
			}
			if resp != nil {
				exec.response = resp
			}
		}

		// If LLM called a tool, recovery is not needed (tools will be
		// executed by the caller).
		if len(exec.response.ToolCalls) > 0 && !exec.gracefulTerminal {
			return RetryDecisionDone, nil
		}

		// No active goal or graceful terminal — no recovery.
		// Phase 12.46: SET pre-goal (hasGoal=false, phase=Set) still gets
		// same-iter retry so empty responses at iter 1 recover cap 3.
		if (!ts.hasGoal() && ts.currentGoalPhase() != GoalPhaseSet) || exec.gracefulTerminal {
			return RetryDecisionDone, nil
		}

		// Evaluate recovery triggers on the (possibly fresh) response.
		//
		// G3 (2026-12-17): at attempt 0 the response was ALREADY evaluated
		// by the caller (CallLLM main path, pipeline_llm.go:925), which
		// incremented the recovery counters. Evaluating the SAME response
		// a second time double-counted ONE event as TWO, so the ladder
		// burned its budget one step early (TruncatedResponseTurnCap=4
		// was reached after 3 real events).
		//
		// At attempt 0 the response is the caller's response, so reuse the
		// caller's action/msg instead of re-evaluating. Only attempt > 0
		// has a NEW response (RecallLLM) that must be evaluated.
		var nextAction RecoveryAction
		var nextMsg string
		if rc.Attempt > 0 {
			evalCtx := RecoveryContext{
				Phase:     string(ts.currentGoalPhase()),
				Iteration: iteration,
				// Phase 12.54: TextEmpty = Content=="" only (reasoning is never
				// treated as speech).
				TextEmpty:             exec.response.Content == "",
				HasToolCalls:          false,
				MaxIterations:         ts.iterationCap,
				ToolKnowledgeRegistry: ts.agent.Tools,
				// F5: same finish_reason plumbing as the main path, plus the
				// PostCompleteGoalReport flag the main path already passes —
				// without it the two paths disagree about the final-report
				// iteration (the truncated branch guards on it).
				PostCompleteGoalReport: ts.postCompleteGoalReportSent,
				FinishReason:           finishReasonOf(exec.response),
			}
			nextAction, nextMsg = evaluateRecovery(ts, evalCtx)
		} else {
			// Attempt 0: the caller already evaluated this response and
			// already incremented the counters. Reuse its verdict.
			nextAction = action
			nextMsg = msg
		}

		switch nextAction {
		case RecoveryNone:
			// RecoveryNone after we've already fired at least one retry in
			// this iteration means the cap is reached (e.g. 2 of 2 empty-response
			// retries used). This is the "exhausted" terminal — archive the
			// goal and exit the retry loop with RetryDecisionAbort, so the
			// caller returns ControlBreak and the loop terminates the turn.
			if ts.emptyResponseRecoveryCount >= EmptyResponseRecoveryCap || ts.textOnlySoftRetriesDone > 0 ||
				ts.textOnlyHardRetriesDone > 0 ||
				ts.toolExecRecoveryAttempts != nil {
				logFields["action"] = "exhausted_archive"
				logger.InfoCF("agent", "Goal recovery exhausted in same iteration", logFields)
				if rc.Attempt > 0 {
					// Phase 12.56: last words of the final retry attempt
					// reach the user before the goal is archived.
					publishTextOnlyBeforeRecovery(attemptCtx, ts, exec)
				}
				ts.goalArchiveRequested = true
				return RetryDecisionAbort, nil
			}
			return RetryDecisionDone, nil
		case RecoveryRetrySameIteration, RecoveryForceComplete:
			if rc.Attempt > 0 {
				// Phase 12.56: the retry attempt's text-only content is
				// published before re-prompting again. Attempt 0 is the
				// caller's response, already published at the CallLLM site.
				publishTextOnlyBeforeRecovery(attemptCtx, ts, exec)
			}
			// Update msg for next attempt's callMessages injection.
			msg = nextMsg
			return RetryDecisionRetry, nil
		case RecoveryRetryNextIteration:
			// F5 (hard step of the truncated-response branch): the
			// iteration is bumped and the message is carried forward via
			// ts.pendingRecoveryMessage, which is consumed by
			// ts.recoveryHintMessage() on the next iteration's LLM call.
			// The goal is NOT archived at this level.
			//
			// Without this case the action fell through to the generic
			// RetryDecisionDone return below: the iteration WAS still
			// bumped (ControlContinue), but the message was LOST — the
			// next iteration never learned why it had to act.
			ts.pendingRecoveryMessage = nextMsg
			return RetryDecisionDone, nil
		case RecoveryArchiveGoal:
			if !ts.goalArchiveRequested {
				ts.goalArchiveRequested = true
				// Phase 12.13: stamp abort_reason with phase-specific value
				// when the failure was a phase-specific lifecycle tool stuck.
				// Phase 12.53b D-F1: persist the real stuck count too.
				abortReason, stuckCount := ts.stuckArchiveParams(GoalAbortReasonBexhausted + ":goal_recovery")
				if ts.truncatedResponseExhausted && abortReason == GoalAbortReasonBexhausted+":goal_recovery" {
					// F5: the truncated-response branch has its OWN abort
					// reason — reading the archived goal later tells the
					// real cause (the response was cut off), not the
					// generic "goal recovery exhausted". A phase-stuck
					// reason (higher priority) is kept as-is.
					abortReason = GoalAbortReasonTruncatedResponse
					stuckCount = 0
				}
				if _, finalizeErr := ts.finalizeGoalOnTurnEndWithCount(abortReason, stuckCount); finalizeErr != nil {
					logger.WarnCF("agent", "Goal recovery (archive in retry): finalizeGoalOnTurnEnd failed",
						map[string]any{"error": finalizeErr.Error()})
				}
			}
			return RetryDecisionAbort, nil
		}
		return RetryDecisionDone, nil
	})
	if err != nil {
		return ControlBreak, err
	}
	if decision == RetryDecisionAbort {
		return ControlBreak, nil
	}
	// Phase 12.57: a retry attempt that emits tool calls must EXECUTE them.
	// Pre-fix, the final attempt's tool calls were silently dropped: the
	// caller-loop dispatches from exec.normalizedToolCalls only, which the
	// recovery paths never populated (that was main-path proceedPastLLM's
	// job). At iter==iterationCap the drop is unrecoverable — the next loop
	// pass bumps past the cap and the turn ends with goalFinalized=false.
	// Stage the calls (normalize + assistant message, mirroring
	// recallAndCheckTool) and return ControlToolLoop so the caller-loop
	// runs ExecuteTools immediately, exactly like the main tool-call path.
	if decision == RetryDecisionDone && p.stageRecoveryToolCalls(ts, exec, turnCtx) {
		return ControlToolLoop, nil
	}
	_ = al
	return ControlContinue, nil
}

// stageRecoveryToolCalls prepares tool calls emitted by a recovery retry
// (handleGoalRecovery) for execution by the caller-loop's ExecuteTools:
// populates exec.normalizedToolCalls and appends the assistant tool_calls
// message to exec.messages (+ persistence trio), mirroring the staging in
// proceedPastLLM (pipeline_llm.go:819-905) and recallAndCheckTool
// (retry_execute_tool_chain.go:502-565). Without this staging a tool call
// from a retry attempt is silently dropped — the caller-loop only dispatches
// from normalizedToolCalls, and ExecuteTools' role="tool" results would
// reference an absent assistant message (Phase 12.41 A' — orphaned results
// trigger DeepSeek 400 invalid_request_error). Returns true when tool calls
// were staged (caller should return ControlToolLoop).
func (p *Pipeline) stageRecoveryToolCalls(ts *turnState, exec *turnExecution, turnCtx context.Context) bool {
	if exec.response == nil || len(exec.response.ToolCalls) == 0 || exec.gracefulTerminal {
		return false
	}
	exec.normalizedToolCalls = make([]providers.ToolCall, 0, len(exec.response.ToolCalls))
	for _, tc := range exec.response.ToolCalls {
		exec.normalizedToolCalls = append(exec.normalizedToolCalls, providers.NormalizeToolCall(tc))
	}
	// Phase 12.61: layer-1 rewrite (dup/empty/occupied) — mirror proceedPastLLM.
	if len(exec.normalizedToolCalls) > 0 {
		exec.normalizedToolCalls = ts.rewriteToolCallIDs(
			exec.normalizedToolCalls,
			collectToolCallIDs(exec.messages),
			time.Now,
		)
	}
	reasoningContent := responseReasoningContent(exec.response)
	assistantMsg := providers.Message{
		Role:             "assistant",
		Content:          exec.response.Content,
		ModelName:        exec.llmModelName,
		ReasoningContent: reasoningContent,
		ReasoningDetails: exec.response.ReasoningDetails,
	}
	for _, tc := range exec.normalizedToolCalls {
		argumentsJSON, _ := json.Marshal(tc.Arguments)
		assistantMsg.ToolCalls = append(assistantMsg.ToolCalls, providers.ToolCall{
			ID:   tc.ID,
			Type: "function",
			Name: tc.Name,
			Function: &providers.FunctionCall{
				Name:      tc.Name,
				Arguments: string(argumentsJSON),
			},
			ExtraContent:     tc.ExtraContent,
			ThoughtSignature: tc.ThoughtSignature,
		})
	}
	exec.messages = append(exec.messages, assistantMsg)
	if !ts.opts.NoHistory && p.al != nil {
		ts.agent.Sessions.AddFullMessage(ts.sessionKey, assistantMsg)
		ts.recordPersistedMessage(assistantMsg)
		ts.ingestMessage(turnCtx, p.al, assistantMsg)
	}
	return true
}

// actionName returns a human-readable label for a RecoveryAction.
func actionName(a RecoveryAction) string {
	switch a {
	case RecoveryNone:
		return "none"
	case RecoveryRetrySameIteration:
		return "retry_same_iteration"
	case RecoveryRetryNextIteration:
		return "retry_next_iteration"
	case RecoveryForceComplete:
		return "force_complete"
	case RecoveryArchiveGoal:
		return "archive_goal"
	}
	return "unknown"
}

// RecallLLM wraps callLLMCore with transient retry semantics for use inside
// BoundedRetry closure bodies. Same-iter retry (does NOT consume iterationCap
// slots) for transient LLM errors per transientLLMRetryReason semantics.
// Returns the latest *providers.LLMResponse or error.
//
// Phase 12.26 design (LOCKED):
//   - Transient retry ONLY (skip context compression — outer CallLLM handles
//     that via ContextManager.Compact on first error, not per BoundedRetry).
//   - BeforeLLM hook skipped (caller already ran).
//   - Caller manages exec.response assignment (caller pattern: exec.response
//     is the canonical source — RecallLLM returns the value; caller assigns).
//   - proceedPastLLM runs OUTSIDE RecallLLM (caller invokes after BoundedRetry
//     exit).
//   - setupFunc runs ONCE before BoundedRetry loop — absorbs caller setup
//     (counter reset, msg injection) so future callers can't forget
//     (Phase 12.26 Q5A: prevents sibling counter asymmetry bug class of
//     Phase 12.11/12.11.1).
//
// Used by the 2 BoundedRetry paths in pipeline_llm.go that handle goal
// recovery (handleGoalRecovery, retryLLMForBlockedTool). handleHookReplay
// is EXCLUDED per Q4A — different exhaustion control (ControlContinue vs
// ControlBreak) and hook-decision logic.
//
// setupFunc is optional. Pass nil if caller has no one-time setup.
// setupFunc runs in caller's context — has access to ts/exec/iteration
// via closure capture. setupFunc MUST NOT return error — if setup fails,
// that's a programming bug; let it panic.
func (p *Pipeline) RecallLLM(
	ctx context.Context,
	turnCtx context.Context,
	ts *turnState,
	exec *turnExecution,
	iteration int,
	helperName string,
	setupFunc func(),
) (*providers.LLMResponse, error) {
	const maxTransientRetries = 2 // smaller than outer's 2 to avoid 4-layer
	// compounding; outer already retried once
	// before BoundedRetry paths fire
	const backoffSecs = 1 // shorter than outer's 2s — BoundedRetry
	// outer loop has its own pacing

	start := time.Now()

	// Q5A: run caller-provided setup ONCE before any LLM call.
	// Absorbs counter reset, msg injection, or any other one-time init.
	// setupFunc is optional — caller passes nil if no setup needed.
	if setupFunc != nil {
		setupFunc()
	}

	var lastErr error

	for transientAttempt := 0; transientAttempt <= maxTransientRetries; transientAttempt++ {
		// Honor hard-abort between attempts
		if ts.hardAbortRequested() {
			logger.DebugCF("agent", "agent.recall_llm", map[string]any{
				"helper":    helperName,
				"transient": transientAttempt,
				"ok":        false,
				"error":     "hard_abort",
			})
			return nil, fmt.Errorf("hard abort requested before RecallLLM attempt")
		}

		// Phase 12.45: emit request event + agent-debug BEFORE the call.
		// Order invariant (A-F07): hard-abort check → emit request → call
		// → emit response/retry — never emit a request that cannot fire.
		p.emitReplayRuntimeEvent(
			runtimeevents.KindAgentLLMRequest,
			ts.eventMeta("runTurn", replayTracePath),
			LLMRequestPayload{
				Model:         exec.llmModel,
				MessagesCount: len(exec.callMessages),
				ToolsCount:    len(exec.providerToolDefs),
				MaxTokens:     ts.agent.MaxTokens,
				Temperature:   ts.agent.Temperature,
			},
		)
		if IsAgentDebugEnabled() {
			AgentDebugLLMCall(ts.turnID, ts.sessionKey, iteration, ts.currentGoalPhase(), len(exec.providerToolDefs))
		}
		// Phase 12.49 §3.5: canary drift check (replay path).
		// Phase 12.50 F2: pass iter for grep correlation.
		// Phase 12.80: measures the EXECUTABLE tool set, not the frozen
		// projected schema count (see the non-replay call site for the
		// full rationale).
		CanaryCheckToolsVisibleForAgent(
			ts.agent.Definition,
			string(ts.currentGoalPhase()),
			ts.agent.Tools.Count(),
			ts.agent.Tools.EffectiveToolCount(),
			iteration,
			ts.turnID,
			ts.sessionKey,
			ts.agent.Tools,
		)

		resp, callErr := p.callLLMCore(ctx, turnCtx, ts, exec, exec.callMessages, exec.providerToolDefs, iteration)
		if callErr == nil {
			// Phase 12.45: response event + agent-debug + prompt block.
			p.emitReplayRuntimeEvent(
				runtimeevents.KindAgentLLMResponse,
				ts.eventMeta("runTurn", replayTracePath),
				LLMResponsePayload{
					ContentLen:   len(resp.Content),
					ToolCalls:    len(resp.ToolCalls),
					HasReasoning: resp.Reasoning != "" || resp.ReasoningContent != "" || len(resp.ReasoningDetails) > 0,
					// F5: same finish_reason telemetry as the main path.
					FinishReason: resp.FinishReason,
				},
			)
			if IsAgentDebugEnabled() {
				toolSummaries := make([]AgentDebugToolCall, 0)
				for _, tc := range resp.ToolCalls {
					toolSummaries = append(toolSummaries, AgentDebugToolCall{
						Name:        tc.Name,
						ArgsSummary: summarizeArgs(tc.Arguments),
					})
				}
				// Tier 1.1: pass Usage (replay path — resp is *providers.LLMResponse).
				AgentDebugLLMResponse(
					ts.turnID,
					ts.sessionKey,
					iteration,
					ts.currentGoalPhase(),
					resp.Usage,
					toolSummaries,
				)
			}
			logReplayPromptBlock(replayBlockInput{
				turnID:     ts.turnID,
				helperName: helperName,
				iteration:  iteration,
				messages:   exec.callMessages,
				resp:       resp,
			})
			logger.DebugCF("agent", "agent.recall_llm", map[string]any{
				"helper":      helperName,
				"transient":   transientAttempt,
				"duration_ms": time.Since(start).Milliseconds(),
				"ok":          true,
			})
			return resp, nil
		}

		// Don't retry context errors — those go through ContextManager.Compact
		retryReason, isTransient := transientLLMRetryReason(callErr)
		if !isTransient {
			// A-F14: exactly one [RECALL FAILED] block per failed recall.
			logReplayPromptBlock(replayBlockInput{
				turnID:     ts.turnID,
				helperName: helperName,
				iteration:  iteration,
				messages:   exec.callMessages,
				err:        callErr,
			})
			logger.DebugCF("agent", "agent.recall_llm", map[string]any{
				"helper":      helperName,
				"transient":   transientAttempt,
				"duration_ms": time.Since(start).Milliseconds(),
				"ok":          false,
				"error":       classifyRecallError(callErr),
				"error_class": retryReason,
			})
			return resp, callErr
		}

		// Transient — log retry intent
		p.emitReplayRuntimeEvent(
			runtimeevents.KindAgentLLMRetry,
			ts.eventMeta("runTurn", replayTracePath),
			LLMRetryPayload{
				Attempt:    transientAttempt + 1,
				MaxRetries: maxTransientRetries + 1,
				Reason:     retryReason,
				Error:      callErr.Error(),
				Backoff:    backoffSecs * time.Second,
			},
		)
		logger.DebugCF("agent", "agent.recall_llm", map[string]any{
			"helper":    helperName,
			"transient": transientAttempt,
			"ok":        false,
			"error":     "transient",
			"reason":    retryReason,
		})
		lastErr = callErr

		if transientAttempt < maxTransientRetries {
			if sleepErr := sleepWithContext(ctx, time.Duration(backoffSecs)*time.Second); sleepErr != nil {
				return resp, sleepErr
			}
		}
	}

	// All transient attempts exhausted — A-F14: exactly one failed block.
	if lastErr != nil {
		logReplayPromptBlock(replayBlockInput{
			turnID:     ts.turnID,
			helperName: helperName,
			iteration:  iteration,
			messages:   exec.callMessages,
			err:        lastErr,
		})
	}

	return nil, lastErr
}

// classifyRecallError returns a short string describing the error class for
// observability logs. Used by RecallLLM to distinguish transient (retried)
// errors from fatal (propagated) errors.
func classifyRecallError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "context"
	}
	return "fatal"
}
