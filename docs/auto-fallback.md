# Automatic subscription routing

Select a configured route with `/model auto-fallback/claude-sonnet-5-5`. Pantogram keeps the client on that model ID and chooses an eligible account for each request. Select `/model claude-sub-a/claude-sonnet-5-5` to pin the session and its helpers to one account. The examples use the channel names in [routing.example.json](../config/routing.example.json).

## Policy and assignment

The private `config/routing.json` sets subscription thresholds, ordered targets for each model and optional Requesty fallbacks. A model without a fallback reports an error when its pool is exhausted. You can reserve API accounts for explicit selection with `manual-only-prefixes`. For a model missing from the SDK catalog, `subscription-metadata` supplies capabilities for the listed subscriptions. SDK entries take precedence. Restart the proxy after editing policy. [Setup and examples](INSTALL.md#automatic-routing)

A new automatic session takes the next eligible subscription in round-robin order. A pool with one subscription always prefers that subscription. That assignment survives a proxy restart. Subsequent requests stay with its channel while eligible. The session and its automatic child agents share the assignment, including Haiku and search helpers. Eligibility includes the shared quota windows and model-specific windows for the model families actually used by that session. An explicit model change replaces the main family. Disabled credentials are excluded. Pinning a parent detaches an existing automatic child from ownership of that pinned session.

Each automatic model advertises the smallest registered target context window. Registration requires at least 500,000 tokens per target. The launcher checks both the Anthropic and Codex catalogs.

## API budgets

For manual channels, `daily-budgets` caps costs by calendar day in the configured timezone. Pantogram reserves each request’s maximum estimated cost before sending it and adjusts the total using reported usage. A request can exceed the remaining budget even when the balance is positive. The daily total in `~/.local/share/pantogram/spend.state.json` covers requests through this proxy only.

## Claude thinking recovery

If a changed conversation prefix invalidates signed thinking, the proxy can remove the rejected reasoning and retry the selected Claude route once before streaming starts. It remembers rejected signatures per session and route. The client keeps the conversation, tool results and new reasoning.

## Asynchronous checks and recovery

Subscription responses report current usage in their headers, and the proxy adopts it within a second, so a busy subscription stays current without extra calls. Quota HTTP calls only cover idle subscriptions and limits the headers omit. They run in a background worker every [quotaCheckInterval](../proxy/balancing.go), however busy the subscription is, because Anthropic's usage endpoint returns HTTP 429 after about five quick calls. A check that gets a 429 waits at least one full interval because repeated calls can prolong the limit. Inference uses cached data and never waits for that worker. Polls are shared across sessions and coalesced.

A cold cache is marked pending. The proxy can use an enabled subscription while its first check is in flight. Failed checks retain the last known utilization, show an error in stats, and retry with bounded exponential backoff; usage from a newer response also clears the error. They neither invent a zero quota nor prove that an exhausted channel recovered. Each HTTP read has a deadline. The worker uses the SDK's credential injection and normal credential refresh lifecycle. Claude subscriptions use Anthropic usage windows. OpenAI subscriptions use primary and secondary quota windows, including weekly-only plans. GPT helpers retain their selected automatic GPT model.

At or above the configured threshold, the proxy tries another eligible subscription, then the configured API model if enabled. It also catches a quota rejection before any response payload has reached the client and dispatches the next route within the same HTTP request. Anthropic's specific third-party extra-usage rejection also advances automatic routes, with the rejected prefix excluded only for that client type until its retry deadline. These client access rejections persist across quota polls and restarts. Other authentication and invalid-request errors remain errors. After response output has started, the proxy surfaces errors and does not replay potentially partial work.

An exhausted channel is checked at the earlier future deadline of its reported reset plus a minute or a periodic recheck, allowing unexpected vendor resets to be detected. An actual quota rejection stays blocked until a successful quota read. When an eligible subscription returns, requests move back from the API. The session’s original assignment has priority. Existing SDK quota cooldowns must also expire. [subscriptionQuotaPolicy](../proxy/main.go) bounds stale subscription quota caches without clearing independent model failures.

## Quotas and session visibility

Run `pantogram-stats`, or `pantogram-stats --watch` for a refreshing terminal table. It shows cached Claude usage, checker errors and the next background check, OpenAI and Requesty quotas, and running sessions with their channel, model and automatic/pinned mode. Idle and waiting automatic sessions show the proxy’s route for their next request. Busy sessions show the most recent route recorded by the proxy. The quota totals and session rows use the same inventory snapshot on every refresh. `--all` includes exited sessions. Existing active pinned sessions are recovered from the prior route records.

Both stats and quota use the shared [session inventory](../proxy_runtime.py). Claude Code uses process start identities and native session metadata. The native shell prompt counts as idle, and spare workers are excluded. OpenCode uses the server's active-session API for busy state. A Pantogram TUI plugin records the open sessions and current composer model from each local terminal. This lets the table show a model change before the server saves it. The session database supplies titles, parent identities, and the saved choice when a live composer choice is unavailable. Tabs saved for closed terminals and old proxy requests are history, visible only with `--all`. The table shows the selected model and, for automatic routes, the provider chosen for the next request. Standalone and remote-server TUIs are outside this local-service inventory.

Native Codex sessions use held thread writer locks and names from its thread database. The quota block counts them against a subscription when the signed-in account matches that proxy credential. In the opt-in sessions table, their mode is `direct` because they bypass the proxy. A held lock marks a Codex thread as `open` without assigning busy or idle status. Child agents and background jobs appear separately from user sessions. Client inspection errors fail visibly instead of inventing activity. OpenCode HTTP inspection has a bounded timeout.

A failed native database read marks that client's inventory unavailable and includes the database path. Available quotas and other client sessions still appear. One-shot commands return nonzero. The watcher keeps refreshing and retries failed snapshots on its next refresh. Successful reads clear the error.

Private state lives in `~/.local/share/pantogram/balancing.state.json`. Helper records under `session-routing/` contain session identities and routing state. Keep both outside Git. OAuth credentials remain in the existing auth directory.

## Verification

Automatic metadata is published from SDK model-registration events, after OAuth credentials load. Startup does not block the watcher or terminate the proxy while catalogs are incomplete.

The native end-to-end test uses a fixture policy with Requesty as the fallback. It launches the installed, unpatched Claude Code through the real Pantogram launcher and complete SDK proxy service. OAuth fixture files pass through the real SDK watcher, and provider HTTP transports are mocked. A single user turn receives a subscription quota rejection, continues a real Bash tool on the other subscription, continues another tool on Requesty after both subscriptions exhaust, and returns to the replenished subscription. The test verifies successful tool results, the channel sequence and persisted routing state. The same test exercises both model metadata formats through launcher startup.

Targeted SDK and routing tests cover simultaneous allocations, restarts, family-specific limits, helpers in both directions, explicit pinning, token counting, disabled credentials, failed and stalled quota reads, actual timeout, response-reported usage, coalesced polling, reset timers, SDK cooldown eligibility and partial-stream errors. Existing native web-search/provider-switch and compaction tests remain active.
