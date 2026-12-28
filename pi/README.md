# Pantogram for Pi

## Runtime contract

The Pi provider ID is `pantogram`. Each model ID is the full Pantogram
`<channel>/<model>` route; Pi's native selector is therefore
`pantogram/<channel>/<model>`. `/cmodel <channel>/<model>#<effort>` selects an
exact route and effort. Unsupported routes or efforts are errors, never an
invitation for the managed selector to substitute a model or clamp thinking.

Catalog discovery uses `proxy_runtime.py` before Pi startup model selection.
The existing Pantogram service owns credentials, catalog reconciliation, and
readiness. No separate Pi login or persistent copy of its key is required.
The discovered static registration makes models synchronously available to
Pi's startup selector. Its internal `pantogram-proxy` API dispatches each full
route through Pi's built-in Responses or Messages implementation.

Conversation identity is `pi:<native Pi session ID>`. It travels in the
proxy's existing `X-Claude-Code-Session-Id` header; this is deliberate reuse
of a wire contract, not a Claude session identity. A native custom entry
`agentstrap.child` with `{parentSessionId, role}` supplies lineage through
`X-Pantogram-Parent-Session-Id`, also namespaced `pi:`. Resuming a session
retains its native identity. Missing or conflicting identity fails loudly.
Identity and lineage are captured immutably for each native request, including
concurrent sessions sharing services. Pi's summary/cache routing UUID is not
the conversation ID; compaction retains its owning conversation's headers.

The provider exposes supported native thinking levels from the catalog.
Catalog levels Pi cannot represent remain unavailable; explicit requests
for those levels fail. Pantogram disables native Pi warming.

The connection catalog has no pricing. Pi's required cost fields are zero
placeholders. Do not use them as warming-budget inputs.

The adapter forwards signed thinking and the native session identity to the shared proxy. See [Claude thinking recovery](../docs/auto-fallback.md#claude-thinking-recovery).

## Installation and operation

Follow [the client setup](../docs/INSTALL.md#connect-the-clients). The Pi-only installer links the extension in `~/.pi/agent` and sets `cacheWarming` to `off`. When neither a default provider nor a model exists it uses `model` and `thinking` from the private `config/clients.json`, preserving explicit settings. Restart Pi or run `/reload`.

Installation holds Pi's native settings lock and refuses concurrent drift or
unowned staging entries. Settings are committed before the extension link.
Failed activation rolls settings back without overwriting concurrent changes.

Pi startup must be able to reach the existing Pantogram runtime. Use Pi's model
listing to inspect available routes, and `/cmodel` to request an exact
route/effort.

## Pi runtime limitations

Pi's native thinking setter clamps before extensions observe the request.
`/cmodel` validates before calling it and checks the effective level afterward.
SDK/subagent consumers must likewise resolve an exact available route,
validate the requested level against its `thinkingLevelMap`, and assert the
effective level after selection. Arbitrary native controls are not exact
managed selectors, and the adapter cannot recover their original request.

Duplicate adapters and effective model, authentication or header overrides
are rejected by the managed selector and dispatch. Normal Pi session requests
also abort from the public header hook when provider ownership changes,
preventing ordinary replacement transports from issuing HTTP requests even
though Pi logs and swallows hook errors. Do not configure another owner or
effective `models.json` override for `pantogram`.

Extensions execute trusted process code. A caller bypassing session hooks, or
a replacement transport ignoring cancellation, is outside this boundary;
the adapter is not a security sandbox against other trusted extensions.
Adapter requests without the native request-header binding fail closed rather
than borrowing another session's identity. Final credential headers must match
the provider-owned key, regardless of header-name casing.

## Verification

`make test-pi` runs the installed Pi SDK and CLI against local fake endpoints,
without paid inference or service activation. It requires the installed Pi
release named in the test. Set `PI_PACKAGE_DIR` to use another package path. Team integration tests require the agentstrap Pi extension, discoverable via Pi settings or `AGENTSTRAP_PI_PACKAGE_DIR`.
Repeated fresh SDK and CLI startup, protocol streaming, identity, exact
selection, collisions and cancellation use real Pi consumers.
