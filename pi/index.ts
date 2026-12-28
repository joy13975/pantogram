import { execFile } from 'node:child_process';
import { isDeepStrictEqual, promisify } from 'node:util';
import { realpathSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { anthropicMessagesApi, lazyStream, openAIResponsesApi } from '@earendil-works/pi-ai';

const SOURCE_DIR = dirname(realpathSync(fileURLToPath(import.meta.url)));
const PROVIDER = 'pantogram';
const DISPATCH_API = 'pantogram-proxy';
const RESPONSES_API = 'openai-responses';
const SESSION_HEADER = 'X-Claude-Code-Session-Id';
const PARENT_HEADER = 'X-Pantogram-Parent-Session-Id';
const NATIVE_LEVELS = ['off', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max'];
const CLAUDE_MODEL = /^(?:policy\/)?claude-/;
const CLAUDE_PROMPT_CACHE = { short: 300, long: 3600 };

async function connect() {
  const runtime = resolve(SOURCE_DIR, '../proxy_runtime.py');
  const { stdout } = await promisify(execFile)('python3', [runtime], { timeout: 45000, maxBuffer: 2 * 1024 * 1024 });
  return JSON.parse(stdout);
}

function nativeId(id) {
  if (typeof id !== 'string' || !id || /[\s:]/.test(id)) throw new Error('Pantogram: invalid native Pi session ID');
  return `pi:${id}`;
}

function lineage(manager) {
  const session = nativeId(manager.getSessionId());
  const children = manager.getEntries().filter(entry => entry.type === 'custom' && entry.customType === 'agentstrap.child');
  let parent;
  let role;
  for (const { data } of children) {
    const candidate = nativeId(data?.parentSessionId);
    if (candidate === session || typeof data.role !== 'string' || !data.role ||
        (parent !== undefined && (parent !== candidate || role !== data.role))) {
      throw new Error('Pantogram: conflicting child lineage');
    }
    parent = candidate;
    role = data.role;
  }
  return { session, parent };
}

function records(connection) {
  const base = new URL(connection.base_url);
  if (!['http:', 'https:'].includes(base.protocol) || base.username || base.password || base.search || base.hash ||
      typeof connection.key !== 'string' || !connection.key || !Number.isSafeInteger(connection.minimum) || connection.minimum <= 0 ||
      !Array.isArray(connection.models) || !connection.models.length) throw new Error('Pantogram: invalid connection');
  const models = new Map();
  for (const entry of connection.models) {
    if (typeof entry.id !== 'string' || !/^[^/#\s]+\/[^#\s]+$/.test(entry.id) || models.has(entry.id) ||
        !Number.isSafeInteger(entry.max_input_tokens) || entry.max_input_tokens < connection.minimum ||
        !Number.isSafeInteger(entry.max_tokens) || entry.max_tokens <= 0 || entry.max_tokens > entry.max_input_tokens) {
      throw new Error(`Pantogram: invalid route or limits: ${entry.id}`);
    }
    const levels = entry.supported_reasoning_levels ?? [];
    if (!Array.isArray(levels) || levels.some(item => typeof item.effort !== 'string' || !item.effort || /[\s#]/.test(item.effort)) ||
        new Set(levels.map(item => item.effort)).size !== levels.length) throw new Error(`Pantogram: invalid efforts: ${entry.id}`);
    const efforts = new Set(levels.map(item => item.effort));
    const thinkingLevelMap = Object.fromEntries(NATIVE_LEVELS.map(level => [level,
      efforts.has(level) || (level === 'off' && !efforts.size) ? level : null]));
    const id = entry.id.slice(entry.id.indexOf('/') + 1);
    const gpt = /^(?:policy\/)?gpt-/.test(id);
    const claude = CLAUDE_MODEL.test(id);
    models.set(entry.id, {
      type: 'chat', provider: PROVIDER, id: entry.id, name: entry.id,
      api: gpt ? RESPONSES_API : 'anthropic-messages',
      baseUrl: base.href.replace(/\/$/, '') + (gpt ? '/v1' : ''),
      reasoning: efforts.size > 0, thinkingLevelMap,
      ...(claude ? { promptCache: CLAUDE_PROMPT_CACHE } : {}),
      input: ['text', 'image'], cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
      contextWindow: entry.max_input_tokens, maxTokens: entry.max_tokens,
      compat: gpt ? { supportsMidConvoEffort: false, supportsStrictMode: true } : { forceAdaptiveThinking: true, supportsMidConvoEffort: false },
    });
  }
  return models;
}

function requireEffort(model, effort) {
  if (!NATIVE_LEVELS.includes(effort) || model.thinkingLevelMap[effort] !== effort) {
    throw new Error(`Pantogram: unsupported effort ${effort} for ${model.id}`);
  }
}

export function createExtension(discover = connect) {
  return async function (pi) {
    const connection = await discover();
    const models = records(connection);
    const registered = new Map([...models].map(([id, model]) => [id, { ...model, api: DISPATCH_API, headers: undefined }]));
    const requests = new WeakMap();
    const apiFor = model => model.api === RESPONSES_API ? openAIResponsesApi() : anthropicMessagesApi();
    const assertOwned = async (ctx, model = ctx.model) => {
      const actual = ctx.modelRegistry.getAll().filter(model => model.provider === PROVIDER);
      if (ctx.modelRegistry.getRegisteredNativeProvider(PROVIDER) !== undefined ||
          !isDeepStrictEqual(ctx.modelRegistry.getRegisteredProviderConfig(PROVIDER), registration) ||
          actual.length !== registered.size || actual.some(model => !isDeepStrictEqual(model, registered.get(model.id)))) {
        throw new Error('Pantogram: conflicting provider registration or models.json override');
      }
      if (model?.provider === PROVIDER) {
        const auth = await ctx.modelRegistry.getApiKeyAndHeaders(model);
        if (!auth.ok || auth.apiKey !== connection.key || Object.keys(auth.headers ?? {}).length ||
            (auth.baseUrl !== undefined && auth.baseUrl !== model.baseUrl)) throw new Error('Pantogram: conflicting request authentication or headers');
      }
    };
    const prepare = (model, options, binding) => {
      const expected = models.get(model.id);
      if (model.provider !== PROVIDER || !expected || !isDeepStrictEqual(model, registered.get(model.id))) {
        throw new Error(`Pantogram: unregistered route ${model.id}`);
      }
      if (options.apiKey !== connection.key) throw new Error('Pantogram: conflicting credentials');
      const requested = options.reasoning ?? options.reasoningEffort ?? options.effort ?? 'off';
      requireEffort(expected, requested);
      const { session, parent } = binding;
      const headers = new Headers(options.headers);
      const authorization = headers.get('authorization');
      if ((authorization !== null && (!/^Bearer /i.test(authorization) || authorization.slice(7) !== connection.key)) ||
          (headers.has('x-api-key') && headers.get('x-api-key') !== connection.key)) throw new Error('Pantogram: conflicting credential headers');
      for (const [name, value] of [[SESSION_HEADER, session], [PARENT_HEADER, parent]]) {
        if (headers.has(name) && headers.get(name) !== value) throw new Error(`Pantogram: conflicting identity header ${name}`);
        if (value !== undefined) headers.set(name, value);
      }
      const isClaude = CLAUDE_MODEL.test(model.id.slice(model.id.indexOf('/') + 1));
      const cacheRetention = options.cacheRetention ?? (isClaude && !parent ? 'long' : undefined);
      return {
        ...options,
        ...(cacheRetention !== undefined ? { cacheRetention } : {}),
        headers: Object.fromEntries(headers), transport: 'sse',
        async onPayload(payload, wireModel) {
          const replacement = await options.onPayload?.(payload, wireModel);
          const body = replacement ?? payload;
          if (body.model !== expected.id) throw new Error('Pantogram: request changed the exact route');
          const effort = expected.api === RESPONSES_API ? body.reasoning?.effort : body.output_config?.effort;
          requireEffort(expected, effort ?? 'off');
          if ((effort ?? 'off') !== requested) throw new Error('Pantogram: request changed the exact effort');
          return body;
        },
      };
    };
    const registration = {
      name: 'Pantogram', api: DISPATCH_API,
      apiKey: connection.key.replace(/\$/g, () => '$$').replace(/^!/, '$!'),
      models: [...registered.values()],
      streamSimple(model, transcript, options = {}) {
        const binding = requests.get(options.headers);
        return lazyStream(model, async () => {
          if (!binding) throw new Error('Pantogram: request has no owning Pi session');
          await assertOwned(binding, model);
          const prepared = prepare(model, options, binding);
          const wireModel = models.get(model.id);
          const api = apiFor(wireModel);
          return options?.reasoningEffort !== undefined || options?.thinkingEnabled !== undefined || options?.effort !== undefined
            ? api.stream(wireModel, transcript, prepared)
            : api.streamSimple(wireModel, transcript, prepared);
        });
      },
    };
    pi.registerProvider(PROVIDER, registration);
    pi.on('session_start', async (_event, ctx) => { await assertOwned(ctx); });
    pi.on('before_provider_headers', async (event, ctx) => {
      if (ctx.model?.provider !== PROVIDER) return;
      try {
        const binding = Object.freeze({ modelRegistry: ctx.modelRegistry, model: ctx.model, ...lineage(ctx.sessionManager) });
        requests.set(event.headers, binding);
        await assertOwned(binding);
      }
      catch (error) { ctx.abort(); throw error; }
    });
    pi.on('cache_warming_decision', () => ({ action: 'stop' }));
    pi.registerCommand('cmodel', {
      description: 'Select an exact Pantogram channel/model#effort',
      async handler(text, ctx) {
        const [route, effort, extra] = text.trim().split('#');
        const model = registered.get(route);
        if (!model || extra !== undefined || /\s/.test(text.trim())) throw new Error(`Pantogram: unknown route ${route}`);
        const level = effort ?? pi.getThinkingLevel();
        requireEffort(model, level);
        await assertOwned(ctx, model);
        if (!await pi.setModel(model)) throw new Error(`Pantogram: unavailable route ${route}`);
        pi.setThinkingLevel(level);
        if (pi.getThinkingLevel() !== level) throw new Error('Pantogram: Pi changed the requested effort');
      },
    });
  };
}

export default createExtension();
