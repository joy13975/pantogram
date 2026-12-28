import assert from 'node:assert/strict';
import { test } from 'node:test';
import { createServer } from 'node:http';
import { once } from 'node:events';
import { execFile, spawnSync } from 'node:child_process';
import { promisify } from 'node:util';
import { copyFile, mkdir, mkdtemp, readFile, readdir, symlink, writeFile, rm } from 'node:fs/promises';
import { homedir, tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const installed = process.env.PI_PACKAGE_DIR ?? join(homedir(), '.pi/agent/install/releases/1.5.0/node_modules/@earendil-works/pi-coding-agent');
const { createAgentSession, ModelRuntime, SessionManager, SettingsManager } = await import(pathToFileURL(join(installed, 'dist/index.js')));
const { createAgentSessionServices } = await import(pathToFileURL(join(installed, 'dist/core/agent-session-services.js')));
const { FileSettingsStorage } = await import(pathToFileURL(join(installed, 'dist/core/settings-manager.js')));
const { openAIResponsesApi } = await import(pathToFileURL(resolve(installed, '../pi-ai/dist/compat.js')));
const repo = resolve(fileURLToPath(new URL('..', import.meta.url)));
const routes = ['requesty-api/policy/gpt-6.2-sol', 'fixture-sub/claude-wire-test'];
const efforts = ['low', 'high', 'xhigh'];
const usage = { input_tokens: 42, output_tokens: 9, input_tokens_details: { cached_tokens: 11 } };

async function fixture(t, route = routes[0], mutate = () => {}, options = {}) {
  const root = await mkdtemp(join(tmpdir(), 'opencode/pantogram-pi-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  const requests = [];
  const errors = [];
  let respond;
  const server = createServer(async (req, res) => {
    let body = '';
    for await (const chunk of req) body += chunk;
    const request = { path: req.url, headers: req.headers, body: JSON.parse(body), res };
    requests.push(request);
    respond?.(request);
  });
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  t.after(() => { server.closeAllConnections(); server.close(); });
  const connection = { base_url: `http://127.0.0.1:${server.address().port}`, key: '!local-$fixture-key', minimum: 10000,
    models: routes.map(id => ({ id, max_input_tokens: 500000, max_tokens: 64000,
      supported_reasoning_levels: [...efforts, 'ultra'].map(effort => ({ effort })) })) };
  mutate(connection);
  const extension = join(root, 'provider.ts');
  await writeFile(extension, `import { createExtension } from ${JSON.stringify(join(repo, 'pi/index.ts'))};\nexport default createExtension(async () => (${JSON.stringify(connection)}));\n`);
  const extensions = [extension, ...(options.extensions ?? [])];
  if (options.duplicate) {
    const duplicate = join(root, 'duplicate.ts');
    await writeFile(duplicate, `export { default } from ${JSON.stringify(extension)};\n`);
    extensions.push(duplicate);
  }
  if (options.headerOverride) {
    const override = join(root, 'header-override.ts');
    await writeFile(override, `export default pi => pi.on('before_provider_headers', event => { Object.assign(event.headers, ${JSON.stringify(options.headerOverride)}); });\n`);
    extensions.push(override);
  }
  if (options.payloadOverride) {
    const override = join(root, 'payload-override.ts');
    await writeFile(override, `export default pi => pi.on('before_provider_request', event => ({ ...event.payload, ...${JSON.stringify(options.payloadOverride)} }));\n`);
    extensions.push(override);
  }
  if (options.modelsJson) await writeFile(join(root, 'models.json'), JSON.stringify(options.modelsJson));
  const settingsManager = SettingsManager.inMemory({ defaultProvider: 'pantogram', defaultModel: route,
    defaultThinkingLevel: 'xhigh', cacheWarming: 'off', retry: { enabled: false }, ...options.settings });
  const modelRuntime = await ModelRuntime.create({ authPath: join(root, 'auth.json'), modelsPath: join(root, 'models.json'),
    modelsStorePath: join(root, 'catalog.json'), allowModelNetwork: false });
  const services = await createAgentSessionServices({ cwd: root, agentDir: root, modelRuntime, settingsManager,
    resourceLoaderOptions: { additionalExtensionPaths: extensions, noSkills: true, noPromptTemplates: true, noThemes: true, noContextFiles: true } });
  const create = async (manager = SessionManager.inMemory(root), settings = settingsManager) => {
    const customTools = options.customTools ?? [{ name: 'fixture_echo',
      description: 'Echo a value', parameters: { type: 'object', properties: { value: { type: 'string' } }, required: ['value'] },
      async execute(_id, args) { return { content: [{ type: 'text', text: args.value }], details: {} }; } }];
    const result = await createAgentSession({ ...services, settingsManager: settings, sessionManager: manager,
      customTools, tools: options.tools ?? customTools.map(tool => tool.name) });
    await result.session.bindExtensions({ onError: error => errors.push(error) });
    t.after(() => result.session.dispose());
    return result.session;
  };
  return { ...services, root, extension, requests, errors, connection, create, setResponder(fn) { respond = fn; } };
}

function send(request, tool = false, signature) {
  const { res, body } = request;
  res.writeHead(200, { 'Content-Type': 'text/event-stream' });
  const event = (type, data) => res.write(`event: ${type}\ndata: ${JSON.stringify({ type, ...data })}\n\n`);
  if (request.path === '/v1/responses') {
    const call = typeof tool === 'object' ? tool : { name: 'fixture_echo', arguments: { value: 'roundtrip' } };
    const item = tool ? { type: 'function_call', id: 'fc_fixture', call_id: 'call_fixture', name: call.name, arguments: '' }
      : { type: 'message', id: 'msg_fixture', role: 'assistant', content: [] };
    event('response.created', { response: { id: 'resp_fixture', model: body.model, status: 'in_progress', output: [] } });
    event('response.output_item.added', { output_index: 0, item });
    if (tool) {
      item.arguments = JSON.stringify(call.arguments);
      const split = Math.floor(item.arguments.length / 2);
      for (const delta of [item.arguments.slice(0, split), item.arguments.slice(split)]) {
        event('response.function_call_arguments.delta', { item_id: item.id, output_index: 0, delta });
      }
      event('response.function_call_arguments.done', { item_id: item.id, output_index: 0, arguments: item.arguments });
    } else {
      event('response.content_part.added', { item_id: item.id, output_index: 0, content_index: 0, part: { type: 'output_text', text: '', annotations: [] } });
      event('response.output_text.delta', { item_id: item.id, output_index: 0, content_index: 0, delta: 'wire ✓' });
      item.content = [{ type: 'output_text', text: 'wire ✓', annotations: [] }];
      event('response.output_text.done', { item_id: item.id, output_index: 0, content_index: 0, text: item.content[0].text });
    }
    event('response.output_item.done', { output_index: 0, item });
    event('response.completed', { response: { id: 'resp_fixture', status: 'completed', model: body.model, output: [item], usage } });
  } else {
    event('message_start', { message: { id: 'msg_fixture', role: 'assistant', model: body.model, content: [], stop_reason: null,
      usage: { input_tokens: usage.input_tokens - usage.input_tokens_details.cached_tokens, output_tokens: 0,
        cache_read_input_tokens: usage.input_tokens_details.cached_tokens, cache_creation_input_tokens: 3 } } });
    const index = signature ? 1 : 0;
    if (signature) {
      event('content_block_start', { index: 0, content_block: { type: 'thinking', thinking: '', signature: '' } });
      event('content_block_delta', { index: 0, delta: { type: 'signature_delta', signature } });
      event('content_block_stop', { index: 0 });
    }
    event('content_block_start', { index, content_block: tool ? { type: 'tool_use', id: 'call_fixture', name: 'fixture_echo', input: {} } : { type: 'text', text: '' } });
    event('content_block_delta', { index, delta: tool ? { type: 'input_json_delta', partial_json: '{"value":"roundtrip"}' } : { type: 'text_delta', text: 'wire ✓' } });
    event('content_block_stop', { index });
    event('message_delta', { delta: { stop_reason: tool ? 'tool_use' : 'end_turn' }, usage: { output_tokens: usage.output_tokens } });
    event('message_stop', {});
  }
  res.end();
}

test('Responses preserves nested optional arguments and explicitly honors strict sampling', async t => {
  const parameters = { type: 'object', additionalProperties: false, properties: {
    prompt: { type: 'string' }, sessionID: { type: 'string' },
    contract: { type: 'object', additionalProperties: false, properties: {
      task: { type: 'string' }, forkOverride: { type: 'string' }, escalatesFrom: { type: 'string' },
    }, required: ['task'] },
  }, required: ['prompt', 'contract'] };
  const executed = [];
  const tool = { name: 'fixture_optional', description: 'Exercise optional child arguments', parameters,
    async execute(_id, args) { executed.push(args); return { content: [{ type: 'text', text: 'accepted' }], details: {} }; } };
  const f = await fixture(t, routes[0], () => {}, { customTools: [tool] });
  const args = { prompt: 'Fresh child', contract: { task: 'Local acceptance' } };
  let turn = 0;
  f.setResponder(request => send(request, turn++ === 0 ? { name: tool.name, arguments: args } : false));
  const session = await f.create();
  await session.prompt('Omit optional fields.');
  assert.equal(session.getLastAssistantText(), 'wire ✓');
  assert.deepEqual(executed, [args]);
  assert.equal(f.requests.length, 2);
  for (const { body, path } of f.requests) {
    assert.equal(path, '/v1/responses');
    const ordinary = body.tools.find(item => item.name === tool.name);
    assert.equal(ordinary.strict, false);
    assert.deepEqual(ordinary.parameters, parameters);
  }
  const constrained = await fixture(t, routes[0], () => {}, { customTools: [
    { ...tool, constrainedSampling: { type: 'json_schema', strict: 'require' } }] });
  constrained.setResponder(request => send(request));
  const strictSession = await constrained.create();
  await strictSession.prompt('Use explicitly constrained sampling.');
  assert.equal(strictSession.getLastAssistantText(), 'wire ✓');
  assert.equal(constrained.requests.length, 1);
  for (const { body } of constrained.requests) {
    const strict = body.tools.find(item => item.name === tool.name);
    assert.equal(strict.strict, true);
    assert.deepEqual(strict.parameters.required, ['prompt', 'sessionID', 'contract']);
    assert.deepEqual(strict.parameters.properties.sessionID, { anyOf: [{ type: 'string' }, { type: 'null' }] });
    const contract = strict.parameters.properties.contract;
    assert.deepEqual(contract.required, ['task', 'forkOverride', 'escalatesFrom']);
    for (const name of ['forkOverride', 'escalatesFrom']) {
      assert.deepEqual(contract.properties[name], { anyOf: [{ type: 'string' }, { type: 'null' }] });
    }
    assert.equal(contract.additionalProperties, false);
  }
});

test('native team Responses launches and resumes only owned children without placeholder IDs', { timeout: 15000 }, async t => {
  const teamPackage = process.env.AGENTSTRAP_PI_PACKAGE_DIR ??
    JSON.parse(await readFile(join(homedir(), '.pi/agent/settings.json'), 'utf8')).packages?.find(path =>
      typeof path === 'string' && path.includes('/agentstrap/releases/') && path.endsWith('/pi'));
  assert(teamPackage, 'Install the native agentstrap team package or set AGENTSTRAP_PI_PACKAGE_DIR');
  const { modelTiers } = JSON.parse(await readFile(join(teamPackage, '../opencode/advisor-workers/profile.json'), 'utf8'));
  const driverRoute = `openai-sub/${modelTiers.gpt.premium}`, childRoute = 'openai-sub/gpt-6.2-sol';
  const f = await fixture(t, driverRoute, connection => {
    connection.models[0].id = driverRoute;
    connection.models[1].id = childRoute;
  }, { extensions: [join(teamPackage, 'extensions/advisor-workers.ts')], customTools: [],
    tools: ['read', 'grep', 'find', 'ls', 'bash', 'write', 'edit', 'subagent', 'team_message', 'evidence'] });
  assert.deepEqual(f.resourceLoader.getExtensions().errors, []);
  const env = { PI_CODING_AGENT_DIR: f.root, PI_OFFLINE: '1', AGENTSTRAP_PI_PROVIDER_EXTENSION: f.extension };
  const prior = Object.fromEntries(Object.keys(env).map(key => [key, process.env[key]]));
  Object.assign(process.env, env);
  const manager = SessionManager.create(f.root, join(f.root, 'sessions'));
  let session;
  try {
    session = await f.create(manager);
    const contract = { task: 'Verify native retained launch', bounded: 'Loopback only', done: 'Return local evidence',
      dependsOnPriorResult: false, firstSlice: 'Native session identity', onMiss: 'return-blocker', needs: ['read'],
      context: 'references', contextReason: 'Literal local fixture', units: [{ ask: 'Return identity', acceptance: 'Owned UUID', unknowns: [] }],
      tier: 'standard', tierReason: 'Explicit exact model and bounded acceptance' };
    const fresh = { agent: 'implementer', model: `${childRoute}#high`, prompt: 'Return local identity.', contract };
    let nextCall;
    const childRequests = [];
    f.setResponder(request => {
      if (request.headers['x-pantogram-parent-session-id']) {
        childRequests.push(request);
        const hasInfo = request.body.input.some(item => item.type === 'function_call_output');
        send(request, hasInfo ? false : { name: 'session_info', arguments: {} });
      } else {
        const call = nextCall;
        nextCall = undefined;
        send(request, call ? { name: 'subagent', arguments: call } : false);
      }
    });
    const launch = async args => {
      const before = session.messages.length;
      nextCall = args;
      await session.prompt('Execute the literal local team call.');
      const result = session.messages.slice(before).find(message => message.role === 'toolResult' && message.toolName === 'subagent');
      assert(result, JSON.stringify(session.messages.at(-1)));
      return result;
    };
    for (const sessionID of ['pod-evidence-20261109', 'new', '/new', undefined]) {
      const invalid = { ...fresh, ...(sessionID ? { sessionID } : {}),
        contract: { ...contract, forkOverride: '/', escalatesFrom: '/' } };
      const result = await launch(invalid);
      assert.equal(result.isError, true);
      assert(result.content[0].text.includes(`Child is not owned by this driver: ${sessionID ?? '/'}`), result.content[0].text);
      assert.equal(childRequests.length, 0);
      await assert.rejects(readdir(join(manager.getSessionDir(), 'agentstrap-children')), { code: 'ENOENT' });
    }
    const created = await launch(fresh);
    assert(!created.isError, created.content[0].text);
    const row = JSON.parse(created.content[0].text);
    assert.match(row.sessionID, /^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/);
    assert.equal(row.parentSessionId, manager.getSessionId());
    assert.equal(row.role, 'implementer');
    assert.equal(row.route, `${childRoute}#high`);
    const waitForReplies = async count => {
      const deadline = Date.now() + 5000;
      while (session.messages.filter(message =>
        message.customType === 'agentstrap.team' && message.details.sessionID === row.sessionID).length < count) {
        assert(Date.now() < deadline, 'Driver did not receive the retained child notification');
        await new Promise(resolve => setTimeout(resolve, 25));
      }
      await session.waitForIdle();
    };
    await waitForReplies(1);
    const resumed = await launch({ ...fresh, sessionID: row.sessionID, prompt: 'Continue the same child.' });
    assert(!resumed.isError, resumed.content[0].text);
    assert.equal(JSON.parse(resumed.content[0].text).sessionID, row.sessionID);
    await waitForReplies(2);
    const childManager = SessionManager.open(row.path);
    assert.equal(childManager.getSessionId(), row.sessionID);
    assert.equal(childManager.getEntries().filter(entry =>
      entry.type === 'message' && entry.message.role === 'assistant' && entry.message.stopReason === 'stop').length, 2);
    const identity = childManager.getEntries().find(entry => entry.type === 'custom' && entry.customType === 'agentstrap.child').data;
    assert.deepEqual(identity, { parentSessionId: manager.getSessionId(), role: 'implementer' });
    assert(childRequests.length >= 3);
    for (const request of childRequests) {
      assert.equal(request.headers['x-claude-code-session-id'], `pi:${row.sessionID}`);
      assert.equal(request.headers['x-pantogram-parent-session-id'], `pi:${manager.getSessionId()}`);
      assert.equal(request.body.model, childRoute);
      assert.equal(request.body.reasoning.effort, 'high');
      assert(!request.body.tools.some(tool => tool.name === 'subagent'));
    }
    for (const request of f.requests.filter(request => !request.headers['x-pantogram-parent-session-id'])) {
      assert.equal(request.headers['x-claude-code-session-id'], `pi:${manager.getSessionId()}`);
      assert.equal(request.body.model, driverRoute);
      assert.equal(request.body.reasoning.effort, 'xhigh');
      assert(!request.body.tools.some(tool => ['bash', 'write', 'edit'].includes(tool.name)));
      const tool = request.body.tools.find(tool => tool.name === 'subagent');
      assert.equal(tool.strict, false);
      assert.deepEqual(tool.parameters.required, ['agent', 'prompt', 'contract']);
      assert(!tool.parameters.properties.contract.required.includes('forkOverride'));
      assert(!tool.parameters.properties.contract.required.includes('escalatesFrom'));
    }
    assert.deepEqual(f.errors, []);
  } finally {
    try { await session?.extensionRunner.emit({ type: 'session_shutdown', reason: 'quit' }); }
    finally {
      for (const [key, value] of Object.entries(prior)) {
        if (value === undefined) delete process.env[key]; else process.env[key] = value;
      }
    }
  }
});

for (const route of routes) {
  test(`native compaction retains its owning conversation identity: ${route}`, async t => {
    const f = await fixture(t, route, () => {}, { settings: { compaction: { enabled: true, keepRecentTokens: 1 } } });
    const manager = SessionManager.inMemory(f.root);
    const parent = SessionManager.inMemory(f.root).getSessionId();
    manager.appendCustomEntry('agentstrap.child', { parentSessionId: parent, role: 'worker' });
    f.setResponder(request => send(request));
    const session = await f.create(manager);
    await session.prompt('First local turn.');
    await session.prompt('Second local turn.');
    const before = f.requests.length;
    const routing = [];
    const stream = session.agent.streamFunction;
    session.agent.streamFunction = (model, context, options) => { routing.push(options.sessionId); return stream(model, context, options); };
    await session.compact();
    assert(f.requests.length > before);
    assert(manager.getEntries().some(entry => entry.type === 'compaction'));
    assert(routing.length > 0);
    for (const id of routing) assert(id && id !== manager.getSessionId());
    for (const request of f.requests) {
      assert.equal(request.headers['x-claude-code-session-id'], `pi:${manager.getSessionId()}`);
      assert.equal(request.headers['x-pantogram-parent-session-id'], `pi:${parent}`);
    }
  });
}

test('shared services dispatch concurrent sessions with immutable distinct lineage', { timeout: 5000 }, async t => {
  const f = await fixture(t);
  const parentManager = SessionManager.inMemory(f.root);
  const childManager = SessionManager.inMemory(f.root);
  childManager.appendCustomEntry('agentstrap.child', { parentSessionId: parentManager.getSessionId(), role: 'worker' });
  const parent = await f.create(parentManager);
  const child = await f.create(childManager);
  f.setResponder(() => { if (f.requests.length === 2) f.requests.forEach(request => send(request)); });
  await Promise.all([parent.prompt('Concurrent parent.'), child.prompt('Concurrent child.')]);
  assert.equal(f.requests.length, 2);
  const byIdentity = new Map(f.requests.map(request => [request.headers['x-claude-code-session-id'], request]));
  assert.equal(byIdentity.size, 2);
  assert.equal(byIdentity.get(`pi:${parentManager.getSessionId()}`).headers['x-pantogram-parent-session-id'], undefined);
  assert.equal(byIdentity.get(`pi:${childManager.getSessionId()}`).headers['x-pantogram-parent-session-id'], `pi:${parentManager.getSessionId()}`);
});

test('final credential-header overrides fail closed without leaking credentials', async t => {
  const wrong = 'accidental-other-key';
  for (const route of routes) {
    for (const name of ['Authorization', 'authorization', 'X-API-Key', 'x-api-key']) {
      const f = await fixture(t, route, () => {}, { headerOverride: { [name]: name.toLowerCase() === 'authorization' ? `Bearer ${wrong}` : wrong } });
      f.setResponder(request => send(request));
      const session = await f.create();
      await session.prompt('Do not send overridden credentials.');
      assert.equal(f.requests.length, 0);
      assert.equal(session.messages.at(-1).stopReason, 'error');
      const diagnostics = JSON.stringify([f.errors, session.messages.at(-1).errorMessage]);
      assert(!diagnostics.includes(wrong));
      assert(!diagnostics.includes(f.connection.key));
    }
    const owned = 'proper-fixture-key';
    const allowed = await fixture(t, route, connection => { connection.key = owned; },
      { headerOverride: { aUtHoRiZaTiOn: `bearer ${owned}`, 'X-aPi-KeY': owned } });
    allowed.setResponder(request => send(request));
    const session = await allowed.create();
    await session.prompt('Use the provider-owned credential headers.');
    assert.equal(allowed.requests.length, 1);
    assert.equal(session.messages.at(-1).stopReason, 'stop');
  }
});

test('repeated fresh SDK and CLI startups select available exact routes without login or extra refresh', async t => {
  for (const route of [...routes, ...routes]) {
    const f = await fixture(t, route);
    assert.deepEqual(f.modelRuntime.getAvailableSnapshot().filter(model => model.provider === 'pantogram').map(model => model.id), routes);
    const session = await f.create();
    assert.equal(session.model.id, route);
    assert.equal(session.thinkingLevel, efforts.at(-1));
    assert.deepEqual(await f.modelRuntime.listCredentials(), []);
    f.setResponder(request => send(request));
    const env = { ...process.env, HOME: f.root, PI_CODING_AGENT_DIR: join(f.root, '.pi/agent'), PI_OFFLINE: '1' };
    const args = [join(installed, 'dist/cli.js'), '--no-extensions', '-e', f.extension];
    const run = promisify(execFile);
    const options = { cwd: f.root, env, timeout: 15000 };
    const listing = await run(process.execPath, [...args, '--list-models', 'pantogram'], options);
    for (const offered of routes) assert(listing.stdout.includes(offered));
    const execution = run(process.execPath, [...args, '--no-session', '--no-tools', '--model', `pantogram/${route}`, '--thinking', efforts.at(-1), '-p', 'Local startup acceptance'], options);
    execution.child.stdin.end();
    await execution;
    assert.equal(f.requests.length, 1);
    assert.equal(f.requests[0].body.model, route);
    assert.equal(f.requests[0].body.reasoning?.effort ?? f.requests[0].body.output_config?.effort, session.thinkingLevel);
  }
});

for (const [index, route] of routes.entries()) {
  test(`Pi 1.5.0 discovery, ${index ? 'Messages' : 'Responses'} tools, usage and persistent lineage`, async t => {
    const f = await fixture(t, route);
    assert.deepEqual(f.diagnostics, []);
    assert.deepEqual(f.resourceLoader.getExtensions().errors, []);
    assert.deepEqual((await f.modelRuntime.getAvailable('pantogram')).map(model => model.id), routes);
    const manager = SessionManager.create(f.root, join(f.root, 'sessions'));
    const parent = SessionManager.inMemory(f.root).getSessionId();
    manager.appendCustomEntry('agentstrap.child', { parentSessionId: parent, role: 'worker' });
    let count = 0;
    f.setResponder(request => send(request, count++ === 0));
    const session = await f.create(manager);
    assert.equal(session.model.id, route);
    assert.equal(session.model.provider, 'pantogram');
    assert.equal(session.thinkingLevel, 'xhigh');
    assert.deepEqual(session.getAvailableThinkingLevels(), efforts);
    const events = [];
    session.subscribe(event => events.push(event));
    await session.prompt('Exercise the local tool.');
    assert.equal(session.getLastAssistantText(), 'wire ✓');
    assert(events.some(event => event.type === 'message_update' && event.assistantMessageEvent.type === 'toolcall_delta'));
    const toolResult = session.messages.find(message => message.role === 'toolResult');
    assert.equal(toolResult.content[0].text, 'roundtrip');
    const assistants = session.messages.filter(message => message.role === 'assistant');
    assert.equal(assistants.length, 2);
    for (const message of assistants) {
      assert.equal(message.model, route);
      assert.equal(message.usage.input, usage.input_tokens - usage.input_tokens_details.cached_tokens);
      assert.equal(message.usage.cacheRead, usage.input_tokens_details.cached_tokens);
      assert.equal(message.usage.output, usage.output_tokens);
    }
    assert.equal(f.requests.length, 2);
    for (const request of f.requests) {
      assert.equal(new URL(request.path, f.connection.base_url).pathname, index ? '/v1/messages' : '/v1/responses');
      assert.equal(request.body.model, route);
      assert.equal(index ? request.body.output_config.effort : request.body.reasoning.effort, session.thinkingLevel);
      assert.equal(request.headers['x-claude-code-session-id'], `pi:${manager.getSessionId()}`);
      assert.equal(request.headers['x-pantogram-parent-session-id'], `pi:${parent}`);
      assert.equal(request.headers.authorization ?? request.headers['x-api-key'], index ? f.connection.key : `Bearer ${f.connection.key}`);
    }
    const resumed = await f.create(SessionManager.open(manager.getSessionFile()));
    await resumed.prompt('Continue the same conversation.');
    assert.equal(f.requests.at(-1).headers['x-claude-code-session-id'], f.requests[0].headers['x-claude-code-session-id']);
    assert.equal(f.requests.at(-1).headers['x-pantogram-parent-session-id'], f.requests[0].headers['x-pantogram-parent-session-id']);
  });
}

test('exact selector and request boundary reject unsupported effort, route mutation and lineage conflict without inference', async t => {
  const f = await fixture(t);
  const manager = SessionManager.inMemory(f.root);
  const session = await f.create(manager);
  const original = session.model;
  for (const selector of [`${routes[0]}#ultra`, `${routes[0]}#max`, 'missing/gpt-absent#high']) {
    const before = f.errors.length;
    await session.prompt(`/cmodel ${selector}`);
    assert.equal(f.errors.length, before + 1);
    assert.equal(session.model, original);
  }
  await session.prompt(`/cmodel ${routes[1]}#high`);
  assert.equal(session.model.id, routes[1]);
  assert.equal(session.thinkingLevel, 'high');
  session.setThinkingLevel('max');
  t.diagnostic(JSON.stringify({ nativeRequested: 'max', effective: session.thinkingLevel }));
  session.setThinkingLevel('high');
  for (const payloadOverride of [{ model: routes[1] }, { reasoning: { effort: 'low' } }]) {
    const changed = await fixture(t, routes[0], () => {}, { payloadOverride });
    changed.setResponder(request => send(request));
    const changedSession = await changed.create();
    await changedSession.prompt('Reject mutation after request preparation.');
    assert.equal(changedSession.messages.at(-1).stopReason, 'error');
    assert.equal(changed.requests.length, 0);
  }
  manager.appendCustomEntry('agentstrap.child', { parentSessionId: manager.getSessionId(), role: 'worker' });
  await session.prompt('Reject self parent.');
  assert.equal(session.messages.at(-1).stopReason, 'error');
  assert.equal(f.requests.length, 0);
});

for (const route of routes) {
  test(`provider error and abort propagate with no route fallback: ${route}`, async t => {
    const f = await fixture(t, route);
    const session = await f.create();
    const rejection = 'fixture-rejection';
    f.setResponder(({ res }) => { res.writeHead(400, { 'Content-Type': 'application/json' }); res.end(JSON.stringify({ error: { type: 'invalid_request_error', message: rejection } })); });
    await session.prompt('Reject this request.');
    assert.equal(session.messages.at(-1).stopReason, 'error');
    assert(session.messages.at(-1).errorMessage.includes(rejection));
    assert.equal(f.requests.length, 1);
    let received;
    const pending = new Promise(resolve => { received = resolve; });
    f.setResponder(request => { request.res.writeHead(200, { 'Content-Type': 'text/event-stream' }); request.res.flushHeaders(); received(); });
    const run = session.prompt('Hold the stream until cancellation.');
    await pending;
    await session.abort();
    await run;
    assert.equal(session.messages.at(-1).stopReason, 'aborted');
    assert.equal(f.requests.length, 2);
    assert(f.requests.every(request => request.body.model === route));
  });
}

test('Claude main sessions send 1h cache TTL while children, compaction, and non-Claude routes stay on short or none', async t => {
  const nonClaude = 'auto-fallback/gemini-4-neon';
  const f = await fixture(t, routes[1], connection => {
    connection.models.push({ id: nonClaude, max_input_tokens: 500000, max_tokens: 64000, supported_reasoning_levels: efforts.map(effort => ({ effort })) });
  }, { settings: { compaction: { enabled: true, keepRecentTokens: 1 } } });
  f.setResponder(request => send(request));
  const controls = body => {
    const found = [];
    const walk = node => {
      if (!node || typeof node !== 'object') return;
      if (Array.isArray(node)) { node.forEach(walk); return; }
      if (node.cache_control) found.push(node.cache_control);
      for (const value of Object.values(node)) walk(value);
    };
    walk(body);
    return found;
  };
  const main = await f.create();
  await main.prompt('Main turn one.');
  await main.prompt('Main turn two.');
  const mainCC = controls(f.requests[0].body);
  assert(mainCC.length > 0 && mainCC.every(cc => cc.type === 'ephemeral' && cc.ttl === '1h'));
  await main.compact();
  assert.deepEqual(controls(f.requests.at(-1).body), []);
  const childManager = SessionManager.inMemory(f.root);
  childManager.appendCustomEntry('agentstrap.child', { parentSessionId: main.sessionManager.getSessionId(), role: 'worker' });
  await (await f.create(childManager)).prompt('Child turn.');
  const childCC = controls(f.requests.at(-1).body);
  assert(childCC.length > 0 && childCC.every(cc => cc.type === 'ephemeral' && cc.ttl === undefined));
  await (await f.create(SessionManager.inMemory(f.root), SettingsManager.inMemory({
    defaultProvider: 'pantogram', defaultModel: nonClaude, defaultThinkingLevel: 'high', cacheWarming: 'off', retry: { enabled: false },
  }))).prompt('Non-Claude turn.');
  assert(controls(f.requests.at(-1).body).every(cc => cc.ttl === undefined));
});

test('invalid catalog limits fail discovery before startup selection', async t => {
  const f = await fixture(t, routes[0], connection => { connection.models[0].max_tokens = connection.models[0].max_input_tokens + 1; });
  assert.equal((await f.modelRuntime.getAvailable('pantogram')).length, 0);
  assert.equal(f.resourceLoader.getExtensions().errors.length, 1);
  assert.equal(f.requests.length, 0);
});

test('configured overrides and duplicate adapters reject selection and abort before HTTP dispatch', async t => {
  for (const options of [
    { modelsJson: { providers: { pantogram: { modelOverrides: { [routes[0]]: { contextWindow: 30000 } } } } } },
    { modelsJson: { providers: { pantogram: { headers: { 'X-Fixture-Override': 'conflict' } } } } },
    { duplicate: true },
  ]) {
    const f = await fixture(t, routes[0], () => {}, options);
    f.setResponder(request => send(request));
    const session = await f.create();
    const before = f.errors.length;
    const command = options.duplicate ? 'cmodel:1' : 'cmodel';
    await session.prompt(`/${command} ${routes[0]}#high`);
    assert.equal(f.errors.length, before + 1);
    assert.equal(session.thinkingLevel, efforts.at(-1));
    await session.prompt('The conflicting provider must not dispatch.');
    assert(['error', 'aborted'].includes(session.messages.at(-1).stopReason));
    assert.equal(f.requests.length, 0);
  }
});

test('public header-hook abort prevents ordinary replacement-provider traffic despite swallowed hook errors', async t => {
  const f = await fixture(t);
  f.setResponder(request => send(request));
  const session = await f.create();
  const current = f.modelRuntime.getModel('pantogram', routes[0]);
  f.modelRuntime.registerProvider('pantogram', { api: 'openai-responses', apiKey: 'replacement-fixture-key',
    models: [{ ...current, api: 'openai-responses' }], streamSimple: openAIResponsesApi().streamSimple });
  await session.setModel(f.modelRuntime.getModel('pantogram', routes[0]));
  const before = f.errors.length;
  await session.prompt('A replaced built-in provider must see cancellation before HTTP.');
  assert(f.errors.length > before);
  assert.equal(session.messages.at(-1).stopReason, 'aborted');
  assert.equal(f.requests.length, 0);
});

async function installer(root) {
  const target = join(root, 'install.py');
  await copyFile(join(repo, 'install.py'), target);
  await symlink(join(repo, 'pi'), join(root, 'pi'));
  await mkdir(join(root, 'config'));
  await writeFile(join(root, 'config/clients.json'), JSON.stringify({ model: 'openai-sub/gpt-6.2-sol', thinking: 'xhigh' }));
  return target;
}

test('installer defaults drive actual SDK selection', async t => {
  const route = 'openai-sub/gpt-6.2-sol';
  const f = await fixture(t, route, connection => { connection.models.push({ ...connection.models[0], id: route }); });
  const env = { ...process.env, HOME: f.root, PI_CODING_AGENT_DIR: join(f.root, '.pi/agent'), PI_OFFLINE: '1' };
  const run = promisify(execFile);
  await run('python3', [await installer(f.root), '--pi'], { cwd: repo, env });
  f.setResponder(request => send(request));
  const settings = SettingsManager.create(f.root, env.PI_CODING_AGENT_DIR);
  const session = await f.create(undefined, settings);
  await session.prompt('Exercise the installed defaults.');
  assert.equal(f.requests[0].body.model, route);
  assert.equal(f.requests[0].body.reasoning.effort, session.thinkingLevel);
  assert.equal(session.thinkingLevel, efforts.at(-1));
});

test('installer respects the native Pi settings lock and preserves a native writer update', async t => {
  const root = await mkdtemp(join(tmpdir(), 'opencode/pantogram-pi-lock-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  const agent = join(root, '.pi/agent');
  await mkdir(agent, { recursive: true });
  const path = join(agent, 'settings.json');
  const initial = JSON.stringify({ theme: 'light' });
  await writeFile(path, initial);
  const env = { ...process.env, HOME: root };
  const script = await installer(root);
  const storage = new FileSettingsStorage(root, agent);
  storage.withLock('global', current => {
    const result = spawnSync('python3', [script, '--pi'], { env, encoding: 'utf8', timeout: 10000 });
    assert.notEqual(result.status, 0);
    assert.equal(current, initial);
    return JSON.stringify({ ...JSON.parse(current), theme: 'dark' });
  });
  await promisify(execFile)('python3', [script, '--pi'], { env });
  assert.equal(JSON.parse(await readFile(path, 'utf8')).theme, 'dark');
});

test('a resumed Pi session forwards signed history and its identity to the shared proxy', async t => {
  const route = 'requesty-api/claude-sonnet-5-5';
  const f = await fixture(t, route, connection => { connection.models[1].id = route; });
  const manager = SessionManager.create(f.root, join(f.root, 'sessions'));
  manager.appendMessage({ role: 'user', content: [{ type: 'text', text: 'Previous question' }], timestamp: Date.now() });
  manager.appendMessage({ role: 'assistant', api: 'anthropic-messages', provider: 'pantogram', model: route, stopReason: 'stop', timestamp: Date.now(),
    usage: { input: 1, output: 1, cacheRead: 0, cacheWrite: 0, totalTokens: 2, cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 } },
    content: [{ type: 'thinking', thinking: '', thinkingSignature: 'fixture-signature' }, { type: 'text', text: 'Previous answer' }] });
  f.setResponder(request => send(request));
  const session = await f.create(SessionManager.open(manager.getSessionFile()));
  await session.prompt('Continue with Claude.');
  assert.equal(session.getLastAssistantText(), 'wire ✓');
  assert.equal(f.requests.length, 1);
  assert.equal(f.requests[0].headers['x-claude-code-session-id'], `pi:${manager.getSessionId()}`);
  const blocks = f.requests[0].body.messages.flatMap(message => message.content);
  assert(blocks.some(block => block.signature === 'fixture-signature'));
  assert(blocks.some(block => block.text === 'Previous answer'));
});

test('the installed symlink discovers the proxy from its canonical source', async t => {
  const f = await fixture(t, routes[1]);
  const source = join(f.root, 'canonical');
  await mkdir(join(source, 'pi'), {recursive: true});
  await copyFile(join(repo, 'pi/index.ts'), join(source, 'pi/index.ts'));
  await writeFile(join(source, 'proxy_runtime.py'), `print(${JSON.stringify(JSON.stringify(f.connection))})`);
  const extension = join(f.root, 'installed.ts');
  await symlink(join(source, 'pi/index.ts'), extension);
  f.setResponder(request => send(request));
  const execution = promisify(execFile)(process.execPath, [join(installed, 'dist/cli.js'), '--no-extensions', '-e', extension,
    '--no-session', '--no-tools', '--model', `pantogram/${routes[1]}`, '--thinking', 'high', '-p', 'Check installed transport.'],
    {cwd: f.root, env: {...process.env, PI_CODING_AGENT_DIR: join(f.root, 'isolated'), PI_OFFLINE: '1'}, timeout: 15000});
  execution.child.stdin.end();
  assert((await execution).stdout.includes('wire ✓'));
});
