# ADR: broader snapshot/filter contract beyond alias-only

Status: **proposed** (issue #152). The narrow `DecisionDoc` alias-slice contract stays as it is; nothing here is implemented yet.

## Context

The alias-slice handoff is deliberately narrow: Go decides, LiteLLM enforces exactly one thing.

- `GET /v1/alias/decisions/{decision_id}?session_id=...` returns one request-scoped `DecisionDoc`: `version`, `observed_at`, `max_age_seconds`, `chosen_deployment`, `decision_id`, `session_id`, plus optional reason codes.
- The plugin verifies the decision/session identity, validates freshness, and keeps only `chosen_deployment` among the request's candidates. Missing/invalid/stale/cross-session state fails closed.
- `GET /v1/alias/state` is a diagnostic latest-state view, not an enforcement source.
- Go remains the source of truth for routing, leases, affinity and audit. The plugin never selects, never polls quota, never owns a lease.

Future needs may want per-alias snapshots, filters by task/capability/session, or a list of allowed deployments. This ADR records whether that is worth doing and the boundary that must not move.

## Decision

**No broader contract now.** The alias-only `DecisionDoc` remains the supported contract. This ADR is the place a broader contract would be specified if a concrete need appears; until then, adding one would only widen what LiteLLM knows about routing without a proven requirement.

The reasons the narrow contract is enough for the current slice:

1. **The consumer needs one answer.** The plugin's only job is to restrict a request's candidate set to the Go-chosen deployment.
2. **Cross-alias escape is the risk being managed.** Every extra field is another way for the plugin to select something Go did not choose.
3. **One request-scoped decision is the isolation boundary.** A global latest-state document cannot keep concurrent sessions apart, regardless of how many fields it carries.
4. **Fail-closed is simpler with one doc.** A snapshot/filter contract multiplies the invalid states that each need a defined refusal.

## If a broader contract is later needed

Recorded here as a **proposal only**:

- **Shape:** a versioned envelope `SchemaVersion` + the unchanged `DecisionDoc` core + an optional `snapshots` map and an optional `filter`.
- **Compatibility:** the narrow fields remain required, and an old plugin keeps behaving the same.
- **Boundary:** the plugin may only narrow the candidate set. It may never add a deployment, choose outside the request-scoped decision, or move quota/lease/affinity ownership into LiteLLM.
- **Fail-closed matrix:** every missing, stale, partial, empty, or mismatched sub-state maps to no eligible candidate.
- **Rollout:** opt-in field, default off; separate evidence and ADR update before implementation.

## Consequences

- Nothing changes for the current slice.
- The request-scoped endpoint and per-session binding remain the architecture.
- Broader visibility can be considered later; broader authority for LiteLLM is not.
