# Pantogram

![Claude Code, OpenCode, Codex and Pi share one proxy. When subscription A reaches its limit, the session continues on B. API fallback is optional.](docs/assets/routing.svg)

Pantogram is a local model router for macOS. Pin a session to one account or let Pantogram switch between subscriptions as quotas change. Paid fallback is opt-in.

**Tell your agent**

> Install Pantogram from this repository using [docs/INSTALL.md](docs/INSTALL.md). Keep my existing client settings and leave paid fallback off.

**Then, for each account**

> Follow [Add an account](docs/INSTALL.md#add-an-account) for my **[Claude subscription, ChatGPT subscription, or API provider]**. Name it **[channel]**. Let me handle sign-in or enter the key locally. Verify the route without sending a prompt.

Use `pantogram-stats --watch` to see quotas and active sessions. [How automatic routing works](docs/auto-fallback.md)

[MIT License](LICENSE)
