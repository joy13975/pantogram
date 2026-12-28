# Install Pantogram on macOS

Run from a permanent checkout. Installed commands and the OpenCode plugins link back to it. Keep the checkout after installation. Never put tokens in a prompt, a screenshot, a tracked file or a shell command line.

## Install once

1. Check for Git, Make, Python 3.11+ as `python3`, `uv`, `htpasswd` with bcrypt support, and Go with the toolchain in [go.mod](../proxy/go.mod). Add `$HOME/.local/bin` to PATH. Use a persistent Python installation because launchd runs that interpreter.
2. Check for existing Pantogram files in `config/`, `local/`, `~/.local/share/pantogram/`, `~/.local/bin/` and `~/.config/opencode/plugins/`. Preserve existing accounts. If Pantogram is already installed, use [Update](#update) or [Add an account](#add-an-account). Resolve conflicts with unrelated commands or plugins before installation.
3. On a fresh checkout run

   ```sh
   uv run --no-project --python "$(command -v python3)" python install.py --init
   make install
   ```

   Initialization generates independent local and management keys, the management hash and empty provider lists. It refuses existing files. The installer builds the pinned CLIProxyAPI service, installs the commands and both OpenCode plugins, and generates launchd jobs and a Codex profile. It leaves account sign-in and startup to the steps below.
4. Add at least one account, then [connect the clients](#connect-the-clients). For subscriptions, install the CLIProxyAPI v8 `cliproxyapi` executable with the matching login flag and Google Chrome for renewal. Claude Code is required for `pantogram-claude`, `pantogram-quota` and `pantogram-stats`.

## Add an account

Choose a unique, short channel name without slashes or whitespace. Reserve `auto-fallback` and `pantogram-helper`. Use only accounts the user authorizes. Keep paid routes pinned unless the user explicitly enables automatic API use.

### Claude or ChatGPT subscription

1. Sign in **one account at a time**. Use exactly one command below. Let the user complete the provider's browser flow. Use a separate empty staging directory for each login so a repeat sign-in cannot overwrite an existing credential.

   ```sh
   umask 077
   root="$HOME/.local/share/pantogram"
   stage="$(mktemp -d "$root/login.XXXXXX")"
   printf '{"config-version":8,"oauth":{"auth-dir":"%s"}}\n' "$stage" > "$stage/login.conf"
   # Claude
   cliproxyapi -config "$stage/login.conf" -claude-login
   # ChatGPT
   cliproxyapi -config "$stage/login.conf" -codex-login
   ```

2. In the new credential JSON, verify `type` is `claude` or `codex`. Set its top-level `prefix` to the channel name, for example `claude-sub-a` or `openai-sub`. Preserve every other field, including account and organization IDs. Check for a matching identity or prefix in `$root/auth/` before installing. Keep the provider-generated filename for renewal. Move the file into `$root/auth/` with mode 600 without replacing another file. Remove the temporary login config and empty staging directory.
3. In `config/auth.json`, map the prefix under `chrome-profiles` to the Chrome profile directory that holds the account. Use the directory name from Chrome's Profile Path, such as `Default` or `Profile 1`. See [auth.example.json](../config/auth.example.json).
4. The explicit route is `<prefix>/<model>`. To balance subscriptions, follow [Automatic routing](#automatic-routing). Run `pantogram reauth <prefix>` for a later renewal. It requires an existing credential.

### API key

In the ignored `config/proxy.json`, copy only the desired entries from [proxy.example.json](../config/proxy.example.json) into the corresponding arrays in `api-keys`. Keep the existing server, access, OAuth and management sections. Use the provider's actual model IDs and limits. Remove unsupported models and policies.

| Provider | Entries to copy | Key source |
| --- | --- | --- |
| Anthropic | `claude` entry with prefix `claude-reserve` | Keychain service `pantogram-anthropic` |
| OpenAI | `codex` entry with prefix `openai-reserve` | Keychain service `pantogram-openai` |
| Requesty | Both `requesty-api` entries under `claude` and `openai-compatibility` for Messages and Responses | `REQUESTY_API_KEY` in `local/secrets.json` |
| Bedrock | `claude` entry with prefix `claude-aws` | Keychain service `pantogram-bedrock` |

Have the user enter the key in a generic password item in macOS Keychain or edit the private secrets file locally. Each `api-key` accepts either `{"keychain-service":"service-name"}` or a reference such as `"${REQUESTY_API_KEY}"`. See [secrets.example.json](../config/secrets.example.json). Keep the generated keys and hash. Never copy example values over them.

Use unique prefixes for separate keys. For Requesty automatic fallback keep the canonical `requesty-api` prefix. Put explicit-only prefixes in `manual-only-prefixes` in `config/routing.json`. For Bedrock replace all sample ARNs, region, rates, timezone and limit in the provider and matching `daily-budgets` entry. Example prices are illustrative.

### Automatic routing

Leave `threshold-used-percent` and `models` empty for pinned routes only. For automatic routing, select matching entries from [routing.example.json](../config/routing.example.json). For example, two subscriptions without API fallback can use

```json
{
  "threshold-used-percent": {"claude-sub-a": 95, "claude-sub-b": 95},
  "models": {
    "claude-sonnet-5-5": {
      "subscriptions": ["claude-sub-a/claude-sonnet-5-5", "claude-sub-b/claude-sonnet-5-5"]
    }
  }
}
```

Every subscription target needs a threshold and a registered model with at least 500,000 tokens of context. Include only accounts you configured. Add a `fallback` pointing to a registered Requesty model **only with permission to spend**. See [routing behavior](auto-fallback.md).

## Connect the clients

All four adapters read the shared connection settings in `~/.claude/settings.json`. Create the file if needed. Merge the following into its `env` object. Preserve unrelated settings and resolve any conflicting provider setup with the user. Substitute the configured host, port and an available route. If the top-level `model` is set, ensure it is also available. The monitor manages `modelPicker` from the live catalog.

```json
{
  "ANTHROPIC_BASE_URL": "http://127.0.0.1:8318",
  "ANTHROPIC_DEFAULT_MODEL": "claude-sub-a/claude-sonnet-5-5",
  "CLAUDE_CODE_MAX_CONTEXT_TOKENS": "500000",
  "ANTHROPIC_DEFAULT_OPUS_MODEL": "pantogram-helper/opus",
  "ANTHROPIC_DEFAULT_SONNET_MODEL": "pantogram-helper/sonnet",
  "ANTHROPIC_DEFAULT_HAIKU_MODEL": "pantogram-helper/haiku",
  "ANTHROPIC_DEFAULT_FABLE_MODEL": "pantogram-helper/fable"
}
```

Set `model` and `thinking` in `config/clients.json` to a supported route and Pi effort before enabling Codex or Pi. Keep the loopback bind. Run `make install` after edits, then [verify](#verify).

| Client | Activation |
| --- | --- |
| Claude Code | Make the stock Claude binary available as `claude-original` on PATH. For example, if the current `claude` is the native executable, run `ln -s "$(command -v claude)" "$HOME/.local/bin/claude-original"`. Check the target after upgrades. Start `pantogram-claude`. Leave the original command in place. |
| OpenCode | Restart stock OpenCode. Use `/model <prefix>/<model>` in the terminal. |
| Codex | Link `~/.local/share/pantogram/pantogram.config.toml` to `~/.codex/pantogram.config.toml` with an absolute symlink target. Start `codex -p pantogram`. Plain `codex` keeps its existing provider. |
| Pi | Run `uv run --no-project --python "$(command -v python3)" python install.py --pi`, then restart or `/reload`. See [Pi setup](../pi/README.md). |

## Verify

Start the proxy on demand and print **only model IDs**. Running the runtime helper directly prints the local API key.

```sh
uv run --no-project --python "$(command -v python3)" python - <<'PY'
from pathlib import Path
from proxy_runtime import connect

connection = connect(Path.home() / ".local/share/pantogram")
for model in connection["models"]:
    print(model["id"])
PY
```

Check that the selected channel and expected routes appear. For Claude Code also run `pantogram-claude --version`. These checks require no inference. Logs are in `~/Library/Logs/pantogram/`. Keep logs, OAuth files, `local/` and runtime state private.

## Update

Keep `local/secrets.json`, the non-example files in `config/` and `~/.local/share/pantogram/auth/` backed up privately. Run `make install` after changes. It does not restart running jobs. For a new binary or routing policy, restart the proxy when idle. Substitute the prefix from `config/clients.json`.

```sh
launchctl kickstart -k "gui/$(id -u)/local.pantogram.proxy"
```

On first use the launcher registers both jobs. If you change a job's label, checkout path or interpreter, unload the previous jobs when idle before starting again. For an older installation missing `clients.json`, copy [clients.example.json](../config/clients.example.json) and preserve the old launchd label prefix and desired model. The auth directory is `${AUTH_DIR}` in the proxy template. Repoint any old Codex profile symlink to the generated profile after checking for customizations.
