import assert from 'node:assert/strict';
import { test } from 'node:test';
import { createCatalogSync, prepareHttpRequest, providerRecords } from '../opencode/index.mjs';
import { resolveRoute } from '../opencode/composer/model-route.mjs';

test('proxy effort choices become native variants with protocol-specific controls', () => {
  const responses = ['requesty-api/gpt-6.1-sol', 'requesty-api/gpt-6.1-terra', 'requesty-api/policy/gpt-6.2-sol'];
  const claude = ['auto-fallback/claude-sonnet-5-5', 'requesty-api/policy/claude-haiku-5-5'];
  const other = ['auto-fallback/gemini-4-neon', 'requesty-api/glm-5.3-flash'];
  const models = [...claude, ...other, ...responses].map(id => ({
    id, max_input_tokens: 500000, max_tokens: 64000,
    supported_reasoning_levels: [{effort: 'low'}, {effort: 'high'}],
  }));
  const records = providerRecords({models, minimum: 500000, base_url: 'http://localhost:8318', key: 'fixture'});
  for (const model of records.flatMap(record => record.models)) {
    assert.deepEqual(model.variants.map(variant => variant.id), ['low', 'high']);
    const high = model.variants.find(variant => variant.id === 'high');
    assert.deepEqual(high.settings, responses.includes(model.modelID)
      ? {reasoningEffort: 'high'}
      : {thinking: {type: 'adaptive'}, effort: 'high'});
    assert.deepEqual(model.settings?.cache, claude.includes(model.modelID) ? {ttl: '1h'} : undefined);
  }
});

test('http request hook keeps 1h cache ttl on main sessions and drops ttl on subagent messages', async () => {
  const baseURL = 'http://127.0.0.1:8318';
  const cc = {type: 'ephemeral', ttl: '1h'};
  const bodyText = JSON.stringify({
    model: 'auto-fallback/claude-sonnet-5-5', cache_control: cc,
    tools: [{name: 'read', input_schema: {type: 'object'}, cache_control: cc}],
    system: [{type: 'text', text: 'sys', cache_control: cc}],
    messages: [{role: 'user', content: [{type: 'text', text: 'hi', cache_control: cc}]}],
  });
  const make = (sessionID, extra = {}) => ({
    sessionID,
    request: new Request(`${baseURL}/v1/messages`, {
      method: 'POST', body: bodyText,
      headers: {'content-type': 'application/json', 'content-length': String(Buffer.byteLength(bodyText)), ...extra},
    }),
  });
  const main = make('ses_main');
  await prepareHttpRequest(main, baseURL);
  assert.equal(main.request.headers.get('x-opencode-session-id'), 'ses_main');
  const mainBody = await main.request.json();
  for (const node of [mainBody, mainBody.tools[0], mainBody.system[0], mainBody.messages[0].content[0]]) {
    assert.deepEqual(node.cache_control, cc);
  }
  const child = make('ses_child', {'x-opencode-parent-session-id': 'ses_main'});
  await prepareHttpRequest(child, baseURL);
  assert.equal(child.request.headers.get('x-opencode-session-id'), 'ses_child');
  assert.equal(child.request.headers.get('content-length'), null);
  const childBody = await child.request.json();
  for (const node of [childBody, childBody.tools[0], childBody.system[0], childBody.messages[0].content[0]]) {
    assert.deepEqual(node.cache_control, {type: 'ephemeral'});
  }
});

test('model route resolves an exact enabled model and effort, and rejects anything else', () => {
  const models = [
    {providerID: 'auto-fallback', id: 'claude-test', enabled: true, variants: [{id: 'high'}]},
    {providerID: 'auto-fallback', id: 'disabled', enabled: false, variants: []},
    {providerID: 'requesty-api', id: 'policy/claude-test', enabled: true, variants: []},
  ];
  assert.deepEqual(resolveRoute('auto-fallback/claude-test#high', models), {providerID: 'auto-fallback', id: 'claude-test', variant: 'high'});
  assert.deepEqual(resolveRoute('requesty-api/policy/claude-test', models), {providerID: 'requesty-api', id: 'policy/claude-test'});
  for (const text of ['auto-fallback/disabled', 'claude-test', 'auto-fallback/claude-test extra', 'auto-fallback/claude-test#low', 'auto-fallback/claude-test#high#x']) {
    assert.throws(() => resolveRoute(text, models));
  }
});

test('catalog sync refreshes OpenCode providers live when Pantogram models change', async () => {
  const snapshots = [
    {
      base_url: 'http://127.0.0.1:8318', key: 'k1', minimum: 500000,
      models: [{id: 'auto-fallback/claude-sonnet-5-6', max_input_tokens: 1000000, max_tokens: 64000, supported_reasoning_levels: [{effort: 'high'}]}],
    },
    {
      base_url: 'http://127.0.0.1:8318', key: 'k1', minimum: 500000,
      models: [
        {id: 'auto-fallback/claude-sonnet-5-6', max_input_tokens: 1000000, max_tokens: 64000, supported_reasoning_levels: [{effort: 'high'}]},
        {id: 'auto-fallback/gemini-5-nova', max_input_tokens: 1000000, max_tokens: 64000, supported_reasoning_levels: [{effort: 'high'}]},
      ],
    },
  ];
  let index = 0;
  let providerTransform = null;
  let reloads = 0;
  let activeModels = [];
  const replayProviders = () => {
    const map = new Map();
    providerTransform({
      get: id => map.get(id),
      remove: id => map.delete(id),
      add: rec => map.set(rec.info.id, rec),
    });
    activeModels = [...map.values()].flatMap(r => r.models);
  };
  const ctx = {
    integration: {transform: async fn => fn({update() {}, method: {update() {}}})},
    provider: {
      transform: async fn => { providerTransform = fn; replayProviders(); },
      reload: async () => { reloads++; replayProviders(); },
    },
    session: {hook: async () => {}},
  };
  const sync = createCatalogSync({ load: async () => snapshots[index], ctx, intervalMs: 0 });
  const stop = await sync.init();
  try {
    assert.deepEqual(activeModels.map(m => `${m.providerID}/${m.id}`), ['auto-fallback/claude-sonnet-5-6']);
    assert.equal(await sync.refresh(), false);
    assert.equal(reloads, 0);
    index = 1;
    assert.equal(await sync.refresh(), true);
    assert.equal(reloads, 1);
    assert.deepEqual(activeModels.map(m => `${m.providerID}/${m.id}`), ['auto-fallback/claude-sonnet-5-6', 'auto-fallback/gemini-5-nova']);
  } finally { stop(); }
});
