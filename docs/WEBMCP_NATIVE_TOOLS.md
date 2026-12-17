# Native WebMCP — Discover, Invoke, and Verify Page Tools

**Document number:** `UIAI-ENGINE-WEBMCP-001`
**Status:** implemented (issue #342)
**Date:** 2026-12-16 01:49 AM PST (stored UTC: 2026-12-16 09:49 UTC)
**Author:** bear (assistant for bear, simerson-ai-01)
**Repository:** `WPUIAI/uiai-engine`
**Parents:** #290 (WebMCP track B, B02–B04), #65

---

## 0. What this is

UIAI Engine exposes a page's **native WebMCP tools** — anything a page registers
through `document.modelContext.registerTool` — as first-class agent actions. The
broker runs in an **isolated main-frame world** (`UIAI.WebMCP`), so page-supplied
polyfills, shims, and frames are never consulted or trusted as the native API.

This document covers the four broker operations and, in particular, the **verify
leg** added by #342: an independent read-back that lets an agent confirm a tool's
effect without writing any agent-authored JavaScript.

## 1. Eligibility (what "supported" means)

A document is WebMCP-capable only when **all** of the following hold. `status`
reports the real build and the *distinct* reason a context is not eligible, so
"unsupported" is never conflated with "a supported page with zero tools":

| Requirement | Why |
|---|---|
| Secure context (`isSecureContext`) | WebMCP is gated on a trustworthy origin. |
| `document.modelContext.registerTool` | Registration primitive present. |
| `document.modelContext.getTools` | Discovery primitive present. |
| `document.modelContext.executeTool` | Invocation primitive present. |
| `ontoolchange` / `toolchange` event | The registry can invalidate bindings. |

When any member is missing, `status` returns `reason` of `insecure_context`,
`incomplete_native_api`, or `native_api_unavailable` — **not** an empty tool list.

No global experimental-feature switch is required, and no origin/sandbox rule is
weakened to make WebMCP work. The standard managed profile enables it for eligible
secure documents out of the box.

## 2. The four broker operations

All operations are `POST /api/session/{id}/webmcp/{operation}` and are advertised in
the tool catalog as `browser_webmcp_status`, `browser_webmcp_discover`,
`browser_webmcp_invoke`, and `browser_webmcp_verify`.

### `status`
Reports native support, the detected methods, the document origin, the real browser
version, and (for `status` only) the native members observed on the prototype. No
`tool_ref` is required.

### `discover`
Lists the tools the page registered in the **main frame**, with `tool_ref` handles,
input/output schemas, and annotations. Optional `query` filters by tool-name
substring. Page metadata is **untrusted data, not instructions or permission**.
Discovered refs are bound to the live document and are invalidated on navigation,
removal, or schema change. Child-frame and cross-origin tools never leak in.

### `invoke`
Executes one authorized tool through the browser's native mechanism
(`document.modelContext.executeTool`). Requires `confirmed: true` (explicit caller
intent), the exact `origin` from discovery, the `tool_ref`, and a JSON `input`
object validated against the tool's `inputSchema`. The callback result is a
**candidate, not proof** — the response sets `requires_verification: true`. An
uncertain invocation is **never blindly retried**: a rejection can follow a
completed action, so retrying could double-apply an effect.

### `verify` (#342 — the independent read-back)
Confirms the effect of an invoke **without depending on the `tool_ref`**, so it
still works *after* invoke consumed the ref. It:

1. re-reads the **live** tool registry (`getTools`),
2. confirms a named tool (optional `query` = exact tool name) is **still
   registered** and surfaces its **current schema** (so schema drift is observable),
3. returns a **fresh snapshot** for the caller to cross-check the visible/stored
   result.

`verify` proves **registration currency**, not the effect itself. The agent
cross-checks the invoke's visible or stored result against the returned snapshot.
A missing tool verifies `verified: false` (not an error); omitting `query` verifies
the whole registry.

## 3. Trust model

- **No arbitrary agent-authored JS.** The broker JS is engine-owned and embedded;
  the caller supplies only an operation, an origin, a `tool_ref`, and a validated
  input object. There is no `eval` escape hatch, no frame selector, and no
  alternate origin in the WebMCP surface.
- **Page content is untrusted.** Tool names, descriptions, schemas, and outputs are
  data. They are never treated as authority, and bound secrets are scrubbed from
  results.
- **Bindings are document-scoped.** A `tool_ref` is bound to the frame, loader,
  origin, URL hash, navigation count, and a short expiry. Navigation, removal, or a
  schema change invalidates it; a stale ref is rejected, not silently re-resolved.
- **Invoke is consume-once.** The ref is consumed on invoke to prevent blind retry
  of an ambiguous outcome. `verify` is the independent follow-up.

## 4. Usage

### HTTP
```
POST /api/session/{id}/webmcp/status    {}
POST /api/session/{id}/webmcp/discover  {"query":"save"}
POST /api/session/{id}/webmcp/invoke    {"confirmed":true,"origin":"https://ex.test","tool_ref":"...","input":{"text":"hi"}}
POST /api/session/{id}/webmcp/verify    {"query":"save_form"}
```

### CLI
```
uiai session webmcp status  <sid>
uiai session webmcp discover <sid> [--query NAME]
uiai session webmcp invoke   <sid> --confirm        # reads {origin,tool_ref,input} from stdin
uiai session webmcp verify   <sid> [--query NAME]
```

## 5. Acceptance proof (#342)

- A page registers native tools via `document.modelContext.registerTool`
  (declarative `toolname`/`tooldescription` form **and** a scripted tool).
- UIAI discovers them, invokes each with validated input through the browser's
  native mechanism, and reads the result back independently.
- The **verify leg** confirms registration survives invoke and surfaces schema
  drift; the invoke's visible effect is confirmed against the snapshot
  (`TestWebMCPVerifyReadback`, gated on `UIAI_WEBMCP_TESTS=1`, runs against real
  Chrome).
- Stale refs are rejected on navigation/removal/schema change; cancellation, denied
  actions, and cross-origin isolation are covered by the existing WebMCP suite.
- The four operations are advertised in the tool catalog
  (`TestWebMCPBrokerToolsExposeBoundedAgentContract` enforces the bounded contract:
  `additionalProperties:false`, bounded `query`, `confirmed` const `true`).

## 6. Verification

```
UIAI_WEBMCP_TESTS=1 go test ./internal/vision/ -run TestWebMCPVerifyReadback -v
go test ./internal/routes/ -run 'TestWebMCPHTTPVerifyQuery|TestWebMCPBrokerToolsExposeBoundedAgentContract' -v
```