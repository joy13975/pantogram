import { execFile } from 'node:child_process';
import { promisify } from 'node:util';
import { fileURLToPath } from 'node:url';
import { realpathSync } from 'node:fs';
import { dirname, resolve } from 'node:path';

const CLAUDE_MODEL = /^(?:policy\/)?claude-/;
const CATALOG_POLL_MS = 60_000;

function stripEphemeralTtl(block) {
  const cc = block?.cache_control;
  if (!cc || typeof cc !== 'object' || cc.type !== 'ephemeral' || cc.ttl === undefined) return false;
  delete cc.ttl;
  return true;
}

function stripSubagentCacheTtl(body) {
  let changed = stripEphemeralTtl(body);
  if (Array.isArray(body.tools)) {
    for (const tool of body.tools) changed = stripEphemeralTtl(tool) || changed;
  }
  if (Array.isArray(body.system)) {
    for (const block of body.system) changed = stripEphemeralTtl(block) || changed;
  }
  if (Array.isArray(body.messages)) {
    for (const message of body.messages) {
      if (!Array.isArray(message?.content)) continue;
      for (const block of message.content) changed = stripEphemeralTtl(block) || changed;
    }
  }
  return changed;
}

export async function prepareHttpRequest(event, baseURL) {
  const url = new URL(event.request.url);
  if (url.origin !== baseURL || !['/v1/messages', '/v1/responses'].includes(url.pathname)) return;
  if (!event.request.headers.has('x-opencode-session-id')) {
    event.request.headers.set('x-opencode-session-id', event.sessionID);
  }
  if (url.pathname !== '/v1/messages' || !event.request.headers.has('x-opencode-parent-session-id') || !event.request.body) return;
  const text = await event.request.clone().text();
  if (!text) return;
  const body = JSON.parse(text);
  if (!stripSubagentCacheTtl(body)) return;
  const headers = new Headers(event.request.headers);
  headers.delete('content-length');
  event.request = new Request(event.request.url, {method: event.request.method, headers, body: JSON.stringify(body)});
}

export function providerRecords(connection) {
  const providers = new Map();
  for (const entry of connection.models) {
    const slash = entry.id.indexOf('/');
    if (slash < 1 || !Number.isInteger(entry.max_input_tokens) || entry.max_input_tokens < connection.minimum || !Number.isInteger(entry.max_tokens) || entry.max_tokens <= 0) {
      throw new Error(`Pantogram: invalid context/output limits for ${entry.id}`);
    }
    const providerID = entry.id.slice(0, slash);
    const id = entry.id.slice(slash + 1);
    const gpt = /^(?:policy\/)?gpt-/.test(id);
    const claude = CLAUDE_MODEL.test(id);
    const packageName = gpt ? '@opencode/ai/providers/openai-compatible/responses' : '@opencode/ai/providers/anthropic-compatible';
    if (!providers.has(providerID)) {
      providers.set(providerID, {
        info: {id: providerID, name: providerID, integrationID: 'pantogram', activation: 'enabled', package: packageName,
          settings: {baseURL: connection.base_url + '/v1', apiKey: connection.key, encoding: 'none', transport: 'http'}},
        models: [],
      });
    }
    providers.get(providerID).models.push({
      id, modelID: entry.id, providerID, name: id, package: packageName,
      capabilities: {tools: true, input: ['text', 'image'], output: ['text']},
      // The proxy's protocol bridges translate top-level effort, not per-message updates.
      compatibility: {supportsEffortUpdates: false},
      limit: {context: entry.max_input_tokens, output: entry.max_tokens},
      variants: (entry.supported_reasoning_levels ?? []).map(({effort}) => ({
        id: effort,
        settings: gpt ? {reasoningEffort: effort} : {thinking: {type: 'adaptive'}, effort},
      })),
      ...(claude ? {settings: {cache: {ttl: '1h'}}} : {}),
      time: {released: 0}, cost: [], status: 'active', enabled: true,
      ...(gpt ? {body: {store: false}} : {}),
    });
  }
  return [...providers.values()];
}

export function createCatalogSync({ load, ctx, intervalMs = CATALOG_POLL_MS }) {
  let state = { records: [], signature: '', baseURL: '' };
  let inflight = null;

  async function apply(connection) {
    const records = providerRecords(connection);
    const signature = JSON.stringify(records);
    const changed = signature !== state.signature;
    state = { records, signature, baseURL: connection.base_url };
    process.env.PANTOGRAM_LOCAL_API_KEY = connection.key;
    return changed;
  }

  async function refresh() {
    if (inflight) return inflight;
    inflight = (async () => {
      const connection = await load();
      const changed = await apply(connection);
      if (changed) await ctx.provider.reload();
      return changed;
    })().finally(() => { inflight = null; });
    return inflight;
  }

  return {
    get state() { return state; },
    async init() {
      const connection = await load();
      await apply(connection);
      await ctx.integration.transform(editor => {
        editor.update('pantogram', integration => { integration.name = 'Pantogram'; });
        editor.method.update({integrationID: 'pantogram', method: {type: 'env', names: ['PANTOGRAM_LOCAL_API_KEY']}});
      });
      await ctx.provider.transform(editor => {
        for (const record of state.records) {
          const existing = editor.get(record.info.id);
          if (existing && (existing.sourceConnection || existing.provider.activation !== 'auto')) {
            throw new Error(`Pantogram: provider name already registered: ${record.info.id}`);
          }
          if (existing) editor.remove(record.info.id);
          editor.add(record);
        }
      });
      await ctx.session.hook('http.request', event => prepareHttpRequest(event, state.baseURL));
      const timer = intervalMs > 0 ? setInterval(() => {
        refresh().catch(error => console.error(`Pantogram: catalog refresh failed: ${error?.message ?? error}`));
      }, intervalMs) : null;
      timer?.unref?.();
      return () => { if (timer) clearInterval(timer); };
    },
    refresh,
  };
}

export default {
  id: 'pantogram',
  async setup(ctx) {
    const runtime = resolve(dirname(realpathSync(fileURLToPath(import.meta.url))), '../proxy_runtime.py');
    const load = async () => {
      const { stdout } = await promisify(execFile)('python3', [runtime], {timeout: 45000, maxBuffer: 2 * 1024 * 1024});
      return JSON.parse(stdout);
    };
    const sync = createCatalogSync({ load, ctx });
    return await sync.init();
  },
};
