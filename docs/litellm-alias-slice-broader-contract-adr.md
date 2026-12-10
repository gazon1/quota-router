# ADR: broader snapshot/filter contract beyond alias-only

Status: **proposed** (issue #152). The narrow `DecisionDoc` alias-slice contract stays as it is; nothing here is implemented yet.

## Context

The alias-slice handoff (issue #146) is deliberately narrow: Go decides, LiteLLM enforces exactly one thing.

- `GET /v1/alias/state` returns a single `DecisionDoc` (one global "latest" doc):
  `version`, `observed_at`, `max_age_seconds`, `chosen_deployment`, plus optional diagnostics (`decision_id`, `session_id`, `selected_reason_code`, `no_route_reason_code`).
- The plugin (`deploy/litellm-alias-slice/plugin`) validates freshness/version and keeps only `chosen_deployment` among the request's candidates. Missing/invalid/stale/future/rolled-back state fails closed.
- Go remains the source of truth for routing, leases, affinity and audit. The plugin never selects, never polls quota, never owns a lease.

The single global "latest" document is not a request-scoped correlation mechanism. With two concurrent decisions A and B, B can replace A before A reaches LiteLLM; A then presents its own ticket against B's document and is correctly rejected. The publisher does not retain A's state. That is acceptable only for a sequential or explicitly serialized flow; request-scoped lookup by unique ticket, bounded TTL and ticket-reuse rules are a separate architectural decision.

Future needs may want more than "the one chosen deployment": per-alias snapshots, filters by task/capability/session, or a list of allowed deployments. This ADR records whether that is worth doing, what shape it would take if so, and the boundary that must not move.

## Decision

**No broader contract now.** The alias-only `DecisionDoc` remains the supported contract. This ADR is the place a broader contract would be specified if a concrete need appears; until then, adding one would only widen what LiteLLM knows about routing without a proven requirement.

The reasons the narrow contract is enough for the current slice:

1. **The consumer needs one answer.** The plugin's only job is to restrict a request's candidate set to the Go-chosen deployment. A richer payload does not change that decision; it would only give the plugin more data it must not act on.
2. **Cross-alias escape is the risk being managed.** Every extra field is another way for the plugin to select something Go did not choose. The narrow contract makes "only `chosen_deployment` may be selected" a one-line invariant.
3. **Fail-closed is simpler with one doc.** A snapshot/filter contract multiplies the invalid states (partial snapshot, filter that matches nothing, stale sub-section) that each need a defined refusal.

## If a broader contract is later needed

Recorded here as a **proposal only**, to keep the design discussion out of the implementation:

- **Shape:** a versioned envelope `SchemaVersion` + the unchanged `DecisionDoc` core + an optional `snapshots` map (alias → deployment) and an optional `filter` (task class, capabilities, session). Unknown fields stay ignored, as the plugin already does, so the narrow fields keep working for an old plugin.
- **Compatibility:** the narrow `DecisionDoc` is the required subset. A plugin that only reads `chosen_deployment` must behave exactly as today against the richer document. `version`/`observed_at`/`max_age_seconds` keep their meaning for the whole envelope.
- **Boundary that must not move:** the plugin may still only *narrow* the candidate set. A snapshot or filter never lets it select a deployment Go did not publish, never lets it cross aliases, and never moves quota polling, leases or affinity into LiteLLM.
- **Fail-closed matrix:** every new sub-state (missing snapshot entry, empty filter result, stale sub-section) must map to "no eligible candidate", not to a fallback.
- **Rollout:** opt-in field, default off; e2e matrix extended only for the fields actually implemented; docs updated with the same narrow-first checklist.

## Consequences

- Nothing changes for the current slice: the plugin, endpoint and docs keep the alias-only contract.
- A future implementation is a separate, explicit track with its own ADR update and e2e evidence, not an ad-hoc extension of the current payload.
- The boundary stays clear: broader *visibility* into a decision is allowed; broader *authority* for LiteLLM is not.
