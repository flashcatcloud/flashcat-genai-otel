// The catalog selects instrumentation by installed version. Cover conflicts, preloaded libraries, missing packages, and disabled entries.
// Point all model SDKs at local test servers.
import { test, before, after } from 'node:test';
import assert from 'node:assert/strict';
import { randomUUID } from 'node:crypto';
import { mkdirSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';
import { appDir, runScript, startCollector, startFakeAnthropic, startFakeOpenAI } from './helpers.mjs';

let openai;
let anthropic;
before(async () => {
  openai = await startFakeOpenAI();
  anthropic = await startFakeAnthropic();
});
after(async () => {
  await openai.close();
  await anthropic.close();
});

const inst = (d, lib) => d.instrumentations.find((i) => i.lib === lib);

async function withCollector(fn) {
  const c = await startCollector();
  try {
    return await fn(c, { FLASHCAT_ENDPOINT: c.url + '/v1/traces', FLASHCAT_API_KEY: 'k:s', FAKE_OPENAI: openai.url, FAKE_ANTHROPIC: anthropic.url });
  } finally {
    await c.close();
  }
}

test('Anthropic 1.8.0 uses native instrumentation in metadata_only mode and emits a child of the agent with session attributes', () =>
  withCollector(async (c, env) => {
    const code = `
import * as otel from '@flashcat/genai-otel';
const d = otel.init({ serviceName: 'x', metrics: false });
const { default: Anthropic } = await import('@anthropic-ai/sdk');
const client = new Anthropic({ baseURL: process.env.FAKE_ANTHROPIC, apiKey: 'sk-ant-test' });   // Construct the client after init.
const answer = otel.agent('kefu', async (q) => (await client.messages.create({ model: 'claude-test-1', max_tokens: 64, messages: [{ role: 'user', content: q }] })).content[0].text);
const out = await otel.session({ conversationId: 'c-an', userId: 'u-an' }, () => answer('手机13812345678'));
await otel.flush();
console.log('RESULT:' + JSON.stringify({ out, d }));
`;
    const { result } = await runScript('main', code, { env });
    assert.equal(result.out, '您的订单已发货');
    assert.deepEqual(inst(result.d, 'anthropic'), { lib: 'anthropic', source: 'native', status: 'installed', lib_version: '1.8.0' });
    assert.equal(result.d.content.anthropic, 'metadata_only');
    const spans = c.spans();
    const ag = spans.find((s) => s.attrs['gen_ai.operation.name'] === 'invoke_agent');
    const sdkSpan = spans.find((s) => s.scope !== 'flashcat.genai');
    assert.ok(sdkSpan, spans.map((s) => s.scope + ':' + s.name).join(','));
    assert.equal(sdkSpan.parent, ag.spanId);
    assert.equal(sdkSpan.attrs['gen_ai.conversation.id'], 'c-an', 'Every span in the session scope gets session attributes even without gen_ai.operation.name at start');
    assert.equal(sdkSpan.attrs['user.id'], 'u-an');
    assert.equal(sdkSpan.attrs['gen_ai.usage.input_tokens'], 40);
    assert.ok(!JSON.stringify(sdkSpan.attrs).includes('13812345678'), 'metadata_only omits content');
  }));

test('Anthropic 0.133.0 uses upstream instrumentation and emits a child of the agent with usage added by the SDK and no content', () =>
  withCollector(async (c, env) => {
    const code = `
const otel = require('@flashcat/genai-otel');
const d = otel.init({ serviceName: 'x', metrics: false, captureContent: 'span' });
const { Anthropic } = require('@anthropic-ai/sdk');
(async () => {
  const client = new Anthropic({ baseURL: process.env.FAKE_ANTHROPIC, apiKey: 'sk-ant-test' });
  const answer = otel.agent('kefu', async (q) => (await client.messages.create({ model: 'claude-test-1', max_tokens: 64, messages: [{ role: 'user', content: q }] })).content[0].text);
  const out = await otel.session({ conversationId: 'c-old' }, () => answer('hi'));
  await otel.flush();
  console.log('RESULT:' + JSON.stringify({ out, d }));
})();
`;
    const { result } = await runScript('anth', code, { ext: 'cjs', env });
    assert.equal(result.out, '您的订单已发货');
    assert.deepEqual(inst(result.d, 'anthropic'), { lib: 'anthropic', source: 'upstream', status: 'installed', lib_version: '0.133.0' });
    assert.ok(result.d.notes.some((n) => n.includes('instrumentation-anthropic')), 'With capture on, diagnostics explain that this source omits content');
    const spans = c.spans();
    const ag = spans.find((s) => s.attrs['gen_ai.operation.name'] === 'invoke_agent');
    const chat = spans.find((s) => s.scope === '@opentelemetry/instrumentation-anthropic');
    assert.ok(chat, spans.map((s) => s.scope + ':' + s.name).join(','));
    assert.equal(chat.attrs['gen_ai.operation.name'], 'chat');
    assert.equal(chat.parent, ag.spanId);
    assert.equal(chat.attrs['gen_ai.conversation.id'], 'c-old');
    assert.equal(chat.attrs['gen_ai.usage.input_tokens'], 40);
    assert.equal(chat.attrs['gen_ai.usage.output_tokens'], 7);
    assert.equal(chat.attrs['gen_ai.response.model'], 'claude-test-1');
    assert.equal(chat.attrs['gen_ai.response.id'], 'msg_test');
    assert.deepEqual(chat.attrs['gen_ai.response.finish_reasons'], ['end_turn']);
    assert.equal(chat.attrs['gen_ai.usage.cache_read.input_tokens'], undefined, 'Omit cache usage when there are no cache hits');
    assert.equal(chat.attrs['gen_ai.input.messages'], undefined, 'This source omits content');
  }));

test('Anthropic 0.133.0 records usage for cache hits, streaming, messages.stream(), and early cancellation', () =>
  withCollector(async (c, env) => {
    const code = `
const otel = require('@flashcat/genai-otel');
otel.init({ serviceName: 'x', metrics: false });
const { Anthropic } = require('@anthropic-ai/sdk');
(async () => {
  const client = new Anthropic({ baseURL: process.env.FAKE_ANTHROPIC, apiKey: 'sk-ant-test' });
  const req = (model, extra = {}) => ({ model, max_tokens: 64, messages: [{ role: 'user', content: 'hi' }], ...extra });
  const out = {};
  await otel.trace('cache', () => client.messages.create(req('claude-cache-1')));
  await otel.trace('stream', async () => {
    let text = '';
    for await (const ev of await client.messages.create(req('claude-cache-1', { stream: true }))) {
      if (ev.type === 'content_block_delta') text += ev.delta.text;
    }
    out.streamText = text;
  });
  await otel.trace('helper', async () => {
    const final = await client.messages.stream(req('claude-test-1')).finalMessage();
    out.helperText = final.content[0].text;
  });
  await otel.trace('early', async () => {
    for await (const ev of await client.messages.create(req('claude-test-1', { stream: true }))) {
      if (ev.type === 'message_start') break;
    }
  });
  await otel.flush();
  console.log('RESULT:' + JSON.stringify(out));
})();
`;
    const { result } = await runScript('anth', code, { ext: 'cjs', env });
    assert.deepEqual(result, { streamText: '您的订单已发货', helperText: '您的订单已发货' });
    const spans = c.spans();
    const chatUnder = (root) => {
      const r = spans.find((s) => s.name === root);
      const found = spans.filter((s) => s.parent === r.spanId && s.scope === '@opentelemetry/instrumentation-anthropic');
      assert.equal(found.length, 1, root + ': ' + spans.map((s) => s.scope + ':' + s.name).join(','));
      return found[0].attrs;
    };
    const cache = chatUnder('cache');
    assert.equal(cache['gen_ai.usage.input_tokens'], 160, 'input_tokens includes cached input: 40 + 100 + 20');
    assert.equal(cache['gen_ai.usage.cache_read.input_tokens'], 100);
    assert.equal(cache['gen_ai.usage.cache_creation.input_tokens'], 20);
    assert.equal(cache['gen_ai.usage.output_tokens'], 7);
    assert.equal(cache['gen_ai.response.model'], 'claude-cache-1-20261101');
    const stream = chatUnder('stream');
    assert.equal(stream['gen_ai.usage.input_tokens'], 160);
    assert.equal(stream['gen_ai.usage.output_tokens'], 7, 'Cumulative message_delta usage replaces the value of 1 from message_start');
    assert.deepEqual(stream['gen_ai.response.finish_reasons'], ['end_turn']);
    assert.equal(stream['gen_ai.response.id'], 'msg_stream');
    const helper = chatUnder('helper');
    assert.equal(helper['gen_ai.usage.input_tokens'], 40);
    assert.equal(helper['gen_ai.usage.output_tokens'], 7);
    const early = chatUnder('early');
    assert.equal(early['gen_ai.usage.input_tokens'], 40, 'Input usage from message_start is recorded before early cancellation');
  }));

for (const mode of ['cjs', 'esm']) {
  test(`openai 7.55.0 uses OpenInference (${mode === 'cjs' ? 'CommonJS' : 'ESM with the register manuallyInstrument fallback'})`, () =>
    withCollector(async (c, env) => {
      const body = `
const client = new OpenAI({ baseURL: process.env.FAKE_OPENAI, apiKey: 'sk-test' });
const answer = otel.agent('kefu', async (q) => (await client.chat.completions.create({ model: 'gpt-4o', messages: [{ role: 'user', content: q }] })).choices[0].message.content);
const out = await otel.session({ conversationId: 'c-oi' }, () => answer('手机13812345678'));
await otel.flush();
console.log('RESULT:' + JSON.stringify({ out, d: otel.diagnostics() }));
`;
      const code =
        mode === 'cjs'
          ? `const otel = require('@flashcat/genai-otel');\notel.init({ serviceName: 'x', metrics: false });\nconst { OpenAI } = require('openai');\n(async () => {${body}})();`
          : `import * as otel from '@flashcat/genai-otel';\nimport OpenAI from 'openai';\n${body}`;
      const { result } = await runScript('oi', code, {
        ext: mode === 'cjs' ? 'cjs' : 'mjs',
        nodeArgs: mode === 'esm' ? ['--import', '@flashcat/genai-otel/register'] : [],
        env: { ...env, OTEL_SERVICE_NAME: 'x' },
      });
      assert.equal(result.out, '您的订单已发货');
      assert.deepEqual(inst(result.d, 'openai'), { lib: 'openai', source: 'openinference', status: 'installed', lib_version: '7.55.0' });
      const spans = c.spans();
      const ag = spans.find((s) => s.attrs['gen_ai.operation.name'] === 'invoke_agent');
      const llm = spans.find((s) => s.attrs['openinference.span.kind'] === 'LLM');
      assert.ok(llm, spans.map((s) => s.scope + ':' + s.name).join(','));
      assert.equal(llm.scope, '@arizeai/openinference-instrumentation-openai');
      assert.equal(llm.parent, ag.spanId);
      assert.equal(ag.attrs['flashcat.genai.root'], true);
      assert.equal(llm.attrs['flashcat.genai.root'], false);
      assert.equal(llm.attrs['gen_ai.conversation.id'], 'c-oi');
      assert.equal(llm.attrs['llm.token_count.prompt'], 120);
      assert.equal(llm.attrs['input.value'], '__REDACTED__', 'OPENINFERENCE_HIDE_INPUTS=true is honored');
    }));
}

for (const mode of ['cjs', 'esm']) {
  test(`OpenAI 7 streams (${mode}) record TTFT on the single OpenInference span and use its cache token key`, () =>
    withCollector(async (c, env) => {
      const body = `
const client = new OpenAI({ baseURL: process.env.FAKE_OPENAI, apiKey: 'sk-test' });
let text = '';
for await (const chunk of await client.chat.completions.create({ model: 'gpt-4o', messages: [{ role: 'user', content: 'x' }], stream: true, stream_options: { include_usage: true } })) {
  text += chunk.choices[0]?.delta?.content ?? '';
}
const plain = await client.chat.completions.create({ model: 'gpt-4o', messages: [{ role: 'user', content: 'x' }] });
await otel.shutdown();
console.log('RESULT:' + JSON.stringify({ text, plain: plain.choices[0].message.content }));
`;
      const code =
        mode === 'cjs'
          ? `const otel = require('@flashcat/genai-otel');\notel.init({ serviceName: 'x', metrics: false });\nconst { OpenAI } = require('openai');\n(async () => {${body}})();`
          : `import * as otel from '@flashcat/genai-otel';\nimport OpenAI from 'openai';\n${body}`;
      const { result } = await runScript('oi', code, {
        ext: mode === 'cjs' ? 'cjs' : 'mjs',
        nodeArgs: mode === 'esm' ? ['--import', '@flashcat/genai-otel/register'] : [],
        env: { ...env, OTEL_SERVICE_NAME: 'x', OTEL_METRICS_EXPORTER: 'none' },
      });
      assert.deepEqual(result, { text: '已发货', plain: '您的订单已发货' });
      const llm = c.spans().filter((s) => s.attrs['openinference.span.kind'] === 'LLM');
      assert.equal(llm.length, 2, llm.map((s) => s.name).join(','));
      // The mock server reports prompt_tokens=20 for streaming and 120 for non-streaming.
      const [streamed, plain] = [20, 120].map((n) => llm.find((s) => s.attrs['llm.token_count.prompt'] === n));
      assert.ok(streamed && plain, JSON.stringify(llm.map((s) => s.attrs)));
      const ttft = streamed.attrs['gen_ai.response.time_to_first_chunk'];
      assert.ok(typeof ttft === 'number' && ttft >= 0.025 && ttft < 2, `Time to first token: ${ttft} s`);
      assert.equal(streamed.attrs['llm.token_count.prompt_details.cache_read'], 8);
      assert.equal(streamed.attrs['gen_ai.usage.cache_read.input_tokens'], undefined, 'OpenInference already records cache tokens under its own key');
      assert.equal(plain.attrs['gen_ai.response.time_to_first_chunk'], undefined);
      assert.equal(plain.attrs['llm.token_count.prompt_details.cache_read'], 64);
    }));
}

const NOT_INSTALLED_PROBLEM =
  '检测到 openai 7.55.0，但没装对应的插桩包，这部分调用不会产生 span；请执行 npm install @arizeai/openinference-instrumentation-openai';

test('OpenAI 7 without OpenInference is instrumentation_not_installed, reports the install command, and warns once (contract §8)', async () => {
  const { result, stderr } = await runScript(
    'o7bare',
    `import * as otel from '@flashcat/genai-otel';\nconsole.log('RESULT:' + JSON.stringify(otel.init({ serviceName: 'x', exporter: 'none', metrics: false })));\notel.init();`,
  );
  assert.deepEqual(inst(result, 'openai'), {
    lib: 'openai',
    source: 'openinference',
    status: 'instrumentation_not_installed',
    lib_version: '7.55.0',
    hint: 'npm install @arizeai/openinference-instrumentation-openai',
  });
  assert.deepEqual(result.problems, [NOT_INSTALLED_PROBLEM]);
  const warns = stderr.split('\n').filter((l) => l.startsWith('[flashcat-genai-otel] WARN') && l.includes('openinference-instrumentation-openai'));
  assert.deepEqual(warns, [`[flashcat-genai-otel] WARN ${NOT_INSTALLED_PROBLEM}`], stderr);
  assert.match(stderr, /INFO .*"problems":\["检测到 openai 7\.55\.0/, 'The startup summary contains a nonempty problems array');
});

test('Zero-code --import reports the install command and warns once across ESM registration and the CJS application', async () => {
  const { result, stderr } = await runScript(
    'o7bare',
    `const otel = require('@flashcat/genai-otel');\notel.init();\nconsole.log('RESULT:' + JSON.stringify(otel.diagnostics()));`,
    { ext: 'cjs', nodeArgs: ['--import', '@flashcat/genai-otel/register'], env: { OTEL_SERVICE_NAME: 'x', OTEL_METRICS_EXPORTER: 'none' } },
  );
  assert.ok(result.problems.includes(NOT_INSTALLED_PROBLEM), result.problems.join('\n'));
  assert.equal(stderr.split('\n').filter((l) => l.includes('WARN') && l.includes('openinference-instrumentation-openai')).length, 1, stderr);
});

test('OpenAI Agents 0.21.0 uses upstream instrumentation and applies session attributes to agent runs (ESM via --import)', () =>
  withCollector(async (c, env) => {
    const code = `
// Intercept the Agents SDK's trace export to api.openai.com so the test stays local.
const realFetch = globalThis.fetch; const blocked = [];
globalThis.fetch = (u, o) => { const url = String(u?.url ?? u); if (!url.startsWith('http://127.0.0.1')) { blocked.push(url); return Promise.resolve(new Response('{}')); } return realFetch(u, o); };
const otel = await import('@flashcat/genai-otel');
const { Agent, run } = await import('@openai/agents');
const agent = new Agent({ name: 'kefu', instructions: '你是客服', model: 'gpt-4o' });
const r = await otel.session({ conversationId: 'c-ag' }, () => run(agent, '我的订单到哪了'));
await otel.flush();
console.log('RESULT:' + JSON.stringify({ out: r.finalOutput, d: otel.diagnostics() }));
`;
    const { result } = await runScript('main', code, {
      nodeArgs: ['--import', '@flashcat/genai-otel/register'],
      env: { ...env, OTEL_SERVICE_NAME: 'x', OPENAI_BASE_URL: openai.url, OPENAI_API_KEY: 'sk-test', OPENAI_AGENTS_DISABLE_TRACING: '0' },
    });
    assert.equal(result.out, '您的订单已发货');
    assert.deepEqual(inst(result.d, 'openai-agents'), { lib: 'openai-agents', source: 'upstream', status: 'installed', lib_version: '0.21.0' });
    const spans = c.spans().filter((s) => s.scope === '@opentelemetry/instrumentation-openai-agents');
    const ag = spans.find((s) => s.name === 'invoke_agent kefu');
    assert.ok(ag, c.spans().map((s) => s.scope + ':' + s.name).join(','));
    assert.equal(ag.attrs['gen_ai.agent.name'], 'kefu');
    assert.equal(ag.attrs['gen_ai.conversation.id'], 'c-ag');
  }));

// Upstream never activates the agent span's context, so model spans used to start new traces. agents-extras.ts puts them under invoke_agent.
for (const [label, api, ext] of [
  ['Responses, ESM via --import', 'responses', 'mjs'],
  ['streamed Chat Completions, CommonJS', 'chat_completions', 'cjs'],
]) {
  test(`OpenAI Agents model calls are children of invoke_agent without an outer span (${label})`, () =>
    withCollector(async (c, env) => {
      const stream = api === 'chat_completions';
      const body = `
  setOpenAIAPI('${api}');
  const agent = new Agent({ name: 'kefu', instructions: '你是客服', model: 'gpt-4o' });
  const r = await run(agent, '我的订单到哪了'${stream ? ', { stream: true }' : ''});
  ${stream ? 'for await (const _ of r) {}\n  await r.completed;' : ''}
  await otel.flush();
  console.log('RESULT:' + JSON.stringify({ out: r.finalOutput }));`;
      const block = `globalThis.fetch = ((f) => (u, o) => (String(u?.url ?? u).startsWith('http://127.0.0.1') ? f(u, o) : Promise.resolve(new Response('{}'))))(globalThis.fetch);`;
      const code =
        ext === 'mjs'
          ? `${block}\nconst otel = await import('@flashcat/genai-otel');\nconst { Agent, run, setOpenAIAPI } = await import('@openai/agents');\n${body}`
          : `${block}\nconst otel = require('@flashcat/genai-otel');\notel.init({ serviceName: 'x', metrics: false });\nconst { Agent, run, setOpenAIAPI } = require('@openai/agents');\n(async () => {${body}\n})();`;
      const { result } = await runScript('agents7', code, {
        ext,
        nodeArgs: ext === 'mjs' ? ['--import', '@flashcat/genai-otel/register'] : [],
        env: { ...env, OTEL_SERVICE_NAME: 'x', OPENAI_BASE_URL: openai.url, OPENAI_API_KEY: 'sk-test', OPENAI_AGENTS_DISABLE_TRACING: '0' },
      });
      assert.ok(result.out, 'The run produces output');
      const spans = c.spans();
      const names = spans.map((s) => s.scope + ':' + s.name).join(',');
      const ag = spans.find((s) => s.name === 'invoke_agent kefu');
      const models = spans.filter((s) => s.scope.includes('openinference-instrumentation-openai'));
      assert.ok(ag, names);
      assert.equal(models.length, 1, names);
      assert.equal(models[0].traceId, ag.traceId);
      assert.equal(models[0].parent, ag.spanId);
    }));
}

test('OpenAI Agents model calls preserve active session and tracing suppression added inside withTrace', () =>
  withCollector(async (c, env) => {
    const code = `
globalThis.fetch = ((f) => (u, o) => (String(u?.url ?? u).startsWith('http://127.0.0.1') ? f(u, o) : Promise.resolve(new Response('{}'))))(globalThis.fetch);
const otel = require('@flashcat/genai-otel');
otel.init({ serviceName: 'x', metrics: false });
const { context } = require('@opentelemetry/api');
const { suppressTracing } = require('@opentelemetry/core');
const { Agent, run, setOpenAIAPI, withTrace } = require('@openai/agents');
(async () => {
  setOpenAIAPI('responses');
  const agent = new Agent({ name: 'kefu', instructions: '你是客服', model: 'gpt-4o' });
  const r1 = await withTrace('order-flow', () =>
    otel.session({ conversationId: 'c-inner', userId: 'u-inner' }, () => run(agent, '我的订单到哪了')),
  );
  const r2 = await withTrace('suppressed-flow', () =>
    context.with(suppressTracing(context.active()), () => run(agent, '静默调用')),
  );
  await otel.flush();
  console.log('RESULT:' + JSON.stringify({ out1: r1.finalOutput, out2: r2.finalOutput }));
})();`;
    const { result } = await runScript('agents7', code, {
      ext: 'cjs',
      env: { ...env, OTEL_SERVICE_NAME: 'x', OPENAI_BASE_URL: openai.url, OPENAI_API_KEY: 'sk-test', OPENAI_AGENTS_DISABLE_TRACING: '0' },
    });
    assert.ok(result.out1 && result.out2);
    const spans = c.spans();
    const names = spans.map((s) => s.scope + ':' + s.name).join(',');
    const models = spans.filter((s) => s.scope.includes('openinference-instrumentation-openai'));
    assert.equal(models.length, 1, 'The suppressed run produces no OpenAI model span: ' + names);
    const ag = spans.find((s) => s.name === 'invoke_agent kefu' && s.traceId === models[0].traceId);
    assert.ok(ag, names);
    assert.equal(models[0].parent, ag.spanId);
    assert.equal(models[0].attrs['gen_ai.conversation.id'], 'c-inner');
    assert.equal(models[0].attrs['user.id'], 'u-inner');
  }));

test('OpenAI Agents ESM fallback resolves @openai/agents from the app directory when register has split import-in-the-middle copies', () =>
  withCollector(async (c, env) => {
    const directUrl = pathToFileURL(join(appDir('main'), 'node_modules', '@openai', 'agents', 'dist', 'index.mjs')).href;
    const code = `
globalThis.fetch = ((f) => (u, o) => (String(u?.url ?? u).startsWith('http://127.0.0.1') ? f(u, o) : Promise.resolve(new Response('{}'))))(globalThis.fetch);
const otel = await import('@flashcat/genai-otel');
// Load the direct ESM entry URL first so import-in-the-middle does not intercept it; the wrappers must already come from register.mjs.
const direct = await import(${JSON.stringify(directUrl)});
const { Agent, run } = await import('@openai/agents');
const agent = new Agent({ name: 'kefu', instructions: '你是客服', model: 'gpt-4o' });
const r = await run(agent, '我的订单到哪了');
await otel.flush();
console.log('RESULT:' + JSON.stringify({
  out: r.finalOutput,
  runWrapped: Boolean(direct.Runner?.prototype?.run?.__wrapped),
  modelWrapped: Boolean(direct.OpenAIResponsesModel?.prototype?.getResponse?.__wrapped),
}));`;
    // Import register.mjs from agents7 (where import-in-the-middle is split and @openai/agents resolves to a different copy than main).
    const splitRegister = pathToFileURL(join(appDir('agents7'), 'node_modules', '@flashcat', 'genai-otel', 'dist', 'register.mjs')).href;
    const { result, stderr } = await runScript('main', code, {
      ext: 'mjs',
      nodeArgs: ['--import', splitRegister],
      env: { ...env, OTEL_SERVICE_NAME: 'x', OPENAI_BASE_URL: openai.url, OPENAI_API_KEY: 'sk-test', OPENAI_AGENTS_DISABLE_TRACING: '0' },
    });
    assert.ok(result.out);
    assert.equal(result.runWrapped, true, 'register.mjs patched the app copy of @openai/agents directly');
    assert.equal(result.modelWrapped, true, 'agents-extras patched OpenAIResponsesModel on the app copy');
    assert.ok(!stderr.includes('openai-agents 的 ESM 补丁没有打上'), stderr);
    const agSpans = c.spans().filter((s) => s.name === 'invoke_agent kefu');
    assert.equal(agSpans.length, 1, c.spans().map((s) => s.scope + ':' + s.name).join(','));
  }));

test('OpenAI Agents is not eagerly imported under --import when import-in-the-middle is shared', () =>
  withCollector(async (c, env) => {
    const code = `
globalThis.fetch = ((f) => (u, o) => (String(u?.url ?? u).startsWith('http://127.0.0.1') ? f(u, o) : Promise.resolve(new Response('{}'))))(globalThis.fetch);
const otel = await import('@flashcat/genai-otel');
const traceProviderBefore = globalThis[Symbol.for('openai.agents.core.traceProvider')] !== undefined;
const sigtermCountBefore = process.listenerCount('SIGTERM');
// Setting OPENAI_AGENTS_DISABLE_TRACING in app code before importing @openai/agents still takes effect.
process.env.OPENAI_AGENTS_DISABLE_TRACING = '1';
const agents = await import('@openai/agents');
const agent = new agents.Agent({ name: 'kefu', instructions: '你是客服', model: 'gpt-4o' });
const r = await agents.run(agent, '我的订单到哪了');
await otel.flush();
console.log('RESULT:' + JSON.stringify({
  out: r.finalOutput,
  traceProviderBefore,
  sigtermCountBefore,
  runWrapped: Boolean(agents.Runner?.prototype?.run?.__wrapped),
  modelWrapped: Boolean(agents.OpenAIResponsesModel?.prototype?.getResponse?.__wrapped),
}));`;
    const { result } = await runScript('main', code, {
      ext: 'mjs',
      nodeArgs: ['--import', '@flashcat/genai-otel/register'],
      env: { ...env, OTEL_SERVICE_NAME: 'x', OTEL_METRICS_EXPORTER: 'none', OPENAI_BASE_URL: openai.url, OPENAI_API_KEY: 'sk-test', OPENAI_AGENTS_DISABLE_TRACING: '0' },
    });
    assert.ok(result.out);
    assert.equal(result.traceProviderBefore, false, 'register.mjs did not eagerly construct @openai/agents TraceProvider');
    assert.equal(result.sigtermCountBefore, 1, 'Only Flashcat SIGTERM listener is installed before @openai/agents is imported');
    assert.equal(result.runWrapped, true, 'import-in-the-middle still wrapped Runner.run on demand');
    assert.equal(result.modelWrapped, true, 'agents-extras still wrapped OpenAIResponsesModel on demand');
    const agSpans = c.spans().filter((s) => s.name === 'invoke_agent kefu');
    assert.equal(agSpans.length, 0, 'OPENAI_AGENTS_DISABLE_TRACING=1 set in app code took effect');
  }));

test('OpenAI Agents model calls still nest under invoke_agent when @openai/agents was imported under an ESM hook before init', () =>
  withCollector(async (c, env) => {
    const code = `
import { register } from 'node:module';
globalThis.fetch = ((f) => (u, o) => (String(u?.url ?? u).startsWith('http://127.0.0.1') ? f(u, o) : Promise.resolve(new Response('{}'))))(globalThis.fetch);
register('@opentelemetry/instrumentation/hook.mjs', import.meta.url);
const agents = await import('@openai/agents');
const { default: OpenAI } = await import('openai');
const otel = await import('@flashcat/genai-otel');
otel.init({ serviceName: 'x', metrics: false });
// Use main's openai 6 client (upstream instrumentation) so the model span is emitted under main's shared-hook layout.
agents.setDefaultOpenAIClient(new OpenAI({ apiKey: 'sk-test', baseURL: process.env.OPENAI_BASE_URL }));
const agent = new agents.Agent({ name: 'kefu', instructions: '你是客服', model: 'gpt-4o' });
const r = await agents.run(agent, '我的订单到哪了');
await otel.flush();
console.log('RESULT:' + JSON.stringify({
  out: r.finalOutput,
  runWrapped: Boolean(agents.Runner?.prototype?.run?.__wrapped),
  modelWrapped: Boolean(agents.OpenAIResponsesModel?.prototype?.getResponse?.__wrapped),
}));`;
    const { result } = await runScript('main', code, {
      ext: 'mjs',
      env: { ...env, OPENAI_BASE_URL: openai.url, OPENAI_API_KEY: 'sk-test', OPENAI_AGENTS_DISABLE_TRACING: '0' },
    });
    assert.ok(result.out);
    assert.equal(result.runWrapped, true);
    assert.equal(result.modelWrapped, true);
    const spans = c.spans();
    const names = spans.map((s) => s.scope + ':' + s.name).join(',');
    const ag = spans.find((s) => s.name === 'invoke_agent kefu');
    const models = spans.filter((s) => s.scope === '@opentelemetry/instrumentation-openai');
    assert.ok(ag, names);
    assert.equal(models.length, 1, names);
    assert.equal(models[0].traceId, ag.traceId);
    assert.equal(models[0].parent, ag.spanId);
  }));

for (const content of [false, 'span']) {
  test(`AI SDK 7 registers a native OpenTelemetry integration: ${content === false ? 'capture off forces recordInputs and recordOutputs to false' : 'capture on records and masks content'}`, () =>
    withCollector(async (c, env) => {
      const code = `
import * as otel from '@flashcat/genai-otel';
const d = otel.init({ serviceName: 'x', metrics: false, captureContent: ${JSON.stringify(content)} });
const { generateText } = await import('ai');
const { MockLanguageModelV4 } = await import('ai/test');
const model = new MockLanguageModelV4({ doGenerate: async () => ({
  content: [{ type: 'text', text: '订单已发货，邮箱 a@b.com' }],
  finishReason: { unified: 'stop', raw: 'stop' },
  usage: { inputTokens: { total: 10, noCache: 10, cacheRead: 0, cacheWrite: 0 }, outputTokens: { total: 5, text: 5, reasoning: 0 } },
  warnings: [],
}) });
const r = await otel.session({ conversationId: 'c-ai' }, () => otel.agent('kefu', () => generateText({ model, prompt: '我的手机13812345678' }))());
await otel.flush();
console.log('RESULT:' + JSON.stringify({ text: r.text, d }));
`;
      const { result } = await runScript('main', code, { env });
      assert.equal(result.text, '订单已发货，邮箱 a@b.com');
      assert.deepEqual(inst(result.d, 'ai'), { lib: 'ai', source: 'native', status: 'installed', lib_version: '7.0.170' });
      const spans = c.spans();
      const ag = spans.find((s) => s.scope === 'flashcat.genai');
      const aiSpans = spans.filter((s) => s.scope === 'gen_ai');
      assert.ok(aiSpans.length >= 1, spans.map((s) => s.scope + ':' + s.name).join(','));
      const root = aiSpans.find((s) => s.parent === ag.spanId);
      assert.ok(root, 'The AI SDK span is a child of the agent');
      for (const s of aiSpans) assert.equal(s.attrs['gen_ai.conversation.id'], 'c-ai');
      const all = JSON.stringify(aiSpans.map((s) => s.attrs));
      assert.ok(!all.includes('13812345678'), 'The phone number is absent');
      if (content === false) {
        assert.ok(!all.includes('订单已发货'), 'Capture off omits output content');
        for (const s of aiSpans) {
          assert.equal(s.attrs['gen_ai.input.messages'], undefined);
          assert.equal(s.attrs['gen_ai.output.messages'], undefined);
        }
      } else {
        assert.ok(aiSpans.some((s) => s.attrs['gen_ai.input.messages']?.includes('[REDACTED:phone]')), all);
        assert.ok(aiSpans.some((s) => s.attrs['gen_ai.output.messages']?.includes('[REDACTED:email]')), all);
      }
    }));
}

test('LangChain (@langchain/core 1.4.0) emits OpenInference spans in CommonJS', () =>
  withCollector(async (c, env) => {
    const code = `
const otel = require('@flashcat/genai-otel');
const d = otel.init({ serviceName: 'x', metrics: false });
const { FakeListChatModel } = require('@langchain/core/utils/testing');
(async () => {
  const model = new FakeListChatModel({ responses: ['您的订单已发货'] });
  const out = await otel.session({ conversationId: 'c-lc' }, () => otel.agent('kefu', async (q) => (await model.invoke(q)).content)('hi'));
  await otel.flush();
  console.log('RESULT:' + JSON.stringify({ out, d }));
})();
`;
    const { result } = await runScript('oi', code, { ext: 'cjs', env });
    assert.equal(result.out, '您的订单已发货');
    assert.deepEqual(inst(result.d, 'langchain'), { lib: 'langchain', source: 'openinference', status: 'installed', lib_version: '1.4.0' });
    const spans = c.spans();
    const ag = spans.find((s) => s.scope === 'flashcat.genai');
    const lc = spans.find((s) => s.scope.includes('openinference-instrumentation-langchain'));
    assert.ok(lc, spans.map((s) => s.scope + ':' + s.name).join(','));
    assert.equal(lc.parent, ag.spanId);
    assert.equal(lc.attrs['gen_ai.conversation.id'], 'c-lc');
  }));

// @langchain/openai calls openai 7 underneath. Without langchain-extras.ts the same call also gets an OpenInference openai span.
for (const mode of ['esm', 'cjs']) {
  test(`LangChain and openai instrumentation record a @langchain/openai call once and still record direct openai calls (${mode === 'esm' ? 'ESM via --import' : 'CommonJS'})`, () =>
    withCollector(async (c, env) => {
      const body = `
  const model = new ChatOpenAI({ model: 'gpt-4o', apiKey: 'sk-test', maxRetries: 0, configuration: { baseURL: process.env.OPENAI_BASE_URL } });
  const client = new OpenAI({ apiKey: 'sk-test', maxRetries: 0, baseURL: process.env.OPENAI_BASE_URL });
  const out = (await model.invoke('我的订单到哪了')).content;
  await client.chat.completions.create({ model: 'gpt-4o', messages: [{ role: 'user', content: '直接调用' }] });
  await otel.flush();
  console.log('RESULT:' + JSON.stringify({ out, d: otel.diagnostics() }));`;
      const code =
        mode === 'esm'
          ? `import * as otel from '@flashcat/genai-otel';\nimport OpenAI from 'openai';\nimport { ChatOpenAI } from '@langchain/openai';\n${body}`
          : `const otel = require('@flashcat/genai-otel');\notel.init({ serviceName: 'x', metrics: false });\nconst { OpenAI } = require('openai');\nconst { ChatOpenAI } = require('@langchain/openai');\n(async () => {${body}\n})();`;
      const { result } = await runScript('lcoai', code, {
        ext: mode === 'esm' ? 'mjs' : 'cjs',
        nodeArgs: mode === 'esm' ? ['--import', '@flashcat/genai-otel/register'] : [],
        env: { ...env, OTEL_SERVICE_NAME: 'x', OPENAI_BASE_URL: openai.url },
      });
      assert.equal(result.out, '您的订单已发货');
      assert.equal(inst(result.d, 'langchain').status, 'installed');
      assert.equal(inst(result.d, 'openai').status, 'installed');
      const spans = c.spans();
      const names = spans.map((s) => s.scope + ':' + s.name).join(',');
      const lc = spans.filter((s) => s.scope.includes('openinference-instrumentation-langchain') && s.attrs['openinference.span.kind'] === 'LLM');
      const oai = spans.filter((s) => s.scope.includes('openinference-instrumentation-openai'));
      // Without the dedupe there would be two OpenInference openai spans: the LangChain call and the direct call.
      assert.equal(lc.length, 1, names);
      assert.equal(oai.length, 1, names);
    }));
}

test('With LangChain instrumentation, the openai 7 install hint says LangChain calls are already recorded', async () => {
  const { result } = await runScript(
    'lcbare',
    `import * as otel from '@flashcat/genai-otel';\nconsole.log('RESULT:' + JSON.stringify(otel.init({ serviceName: 'x', exporter: 'none', metrics: false })));`,
  );
  assert.equal(inst(result, 'langchain').status, 'installed');
  assert.equal(inst(result, 'openai').status, 'instrumentation_not_installed');
  assert.deepEqual(result.problems, [
    '检测到 openai 7.55.0，但没装对应的插桩包：经 LangChain 发起的模型调用已由 LangChain 插桩记录，应用直接调用 openai 的部分不会产生 span；需要时执行 npm install @arizeai/openinference-instrumentation-openai，LangChain 的调用不会因此重复计数',
  ]);
});

test('When @langchain/core is loaded before init, dedupe follows actual patch state and openai 7 keeps the standard missing-package problem', () =>
  withCollector(async (c, env) => {
    // 1. Pre-load the @langchain/core entry points used by @langchain/openai so callbacks/manager is never re-required after init:
    // OpenInference cannot patch CallbackManager, so dedupe must NOT suppress the fallback openai span.
    const unpatchedCode = `
for (const m of [
  '@langchain/core/language_models/chat_models',
  '@langchain/core/language_models/llms',
  '@langchain/core/runnables',
  '@langchain/core/output_parsers',
  '@langchain/core/tools',
  '@langchain/core/embeddings',
]) require(m);
const otel = require('@flashcat/genai-otel');
otel.init({ serviceName: 'x', metrics: false });
const { ChatOpenAI } = require('@langchain/openai');
(async () => {
  const model = new ChatOpenAI({ model: 'gpt-4o', apiKey: 'sk-test', maxRetries: 0, configuration: { baseURL: process.env.OPENAI_BASE_URL } });
  const out = (await model.invoke('我的订单到哪了')).content;
  await otel.flush();
  console.log('RESULT:' + JSON.stringify({ out, d: otel.diagnostics() }));
})();`;
    const { result } = await runScript('lcoai', unpatchedCode, {
      ext: 'cjs',
      env: { ...env, OPENAI_BASE_URL: openai.url },
    });
    assert.equal(result.out, '您的订单已发货');
    assert.equal(inst(result.d, 'langchain').status, 'loaded_before_init');
    assert.equal(inst(result.d, 'openai').status, 'installed');
    const spans1 = c.spans();
    const names1 = spans1.map((s) => s.scope + ':' + s.name).join(',');
    const lc1 = spans1.filter((s) => s.scope.includes('openinference-instrumentation-langchain') && s.attrs['openinference.span.kind'] === 'LLM');
    const oai1 = spans1.filter((s) => s.scope.includes('openinference-instrumentation-openai'));
    assert.equal(lc1.length, 0, names1);
    assert.equal(oai1.length, 1, names1);

    // 2. When only callbacks/manager was pre-loaded, requiring @langchain/openai later still triggers require-in-the-middle
    // via @langchain/core/language_models/chat_models. Since LangChain did patch, dedupe still prevents double counting.
    const countBefore = c.spans().length;
    const patchedLaterCode = `
require('@langchain/core/callbacks/manager');
const otel = require('@flashcat/genai-otel');
otel.init({ serviceName: 'x', metrics: false });
const { ChatOpenAI } = require('@langchain/openai');
(async () => {
  const model = new ChatOpenAI({ model: 'gpt-4o', apiKey: 'sk-test', maxRetries: 0, configuration: { baseURL: process.env.OPENAI_BASE_URL } });
  const out = (await model.invoke('我的订单到哪了')).content;
  await otel.flush();
  console.log('RESULT:' + JSON.stringify({ out, d: otel.diagnostics() }));
})();`;
    const { result: res2 } = await runScript('lcoai', patchedLaterCode, {
      ext: 'cjs',
      env: { ...env, OPENAI_BASE_URL: openai.url },
    });
    assert.equal(res2.out, '您的订单已发货');
    assert.equal(inst(res2.d, 'langchain').status, 'loaded_before_init');
    const spans2 = c.spans().slice(countBefore);
    const names2 = spans2.map((s) => s.scope + ':' + s.name).join(',');
    const lc2 = spans2.filter((s) => s.scope.includes('openinference-instrumentation-langchain') && s.attrs['openinference.span.kind'] === 'LLM');
    const oai2 = spans2.filter((s) => s.scope.includes('openinference-instrumentation-openai'));
    assert.equal(lc2.length, 1, names2);
    assert.equal(oai2.length, 0, names2);

    // 3. Without OpenInference openai instrumentation, loaded_before_init LangChain should not claim LangChain already records calls.
    const { result: bare } = await runScript(
      'lcbare',
      `require('@langchain/core/callbacks/manager');\nconst otel = require('@flashcat/genai-otel');\nconsole.log('RESULT:' + JSON.stringify(otel.init({ serviceName: 'x', exporter: 'none', metrics: false })));`,
      { ext: 'cjs' },
    );
    assert.equal(inst(bare, 'langchain').status, 'loaded_before_init');
    assert.equal(inst(bare, 'openai').status, 'instrumentation_not_installed');
    assert.deepEqual(bare.problems, [
      '检测到 openai 7.55.0，但没装对应的插桩包，这部分调用不会产生 span；请执行 npm install @arizeai/openinference-instrumentation-openai',
    ]);
  }));

test('When CJS @langchain/core is preloaded via --require before --import, dedupe does not suppress fallback openai spans', () =>
  withCollector(async (c, env) => {
    const scriptsDir = join(appDir('lcoai'), 'scripts');
    mkdirSync(scriptsDir, { recursive: true });
    const preload = join(scriptsDir, `preload-lc-${randomUUID()}.cjs`);
    writeFileSync(
      preload,
      `for (const m of [
  '@langchain/core/language_models/chat_models',
  '@langchain/core/language_models/llms',
  '@langchain/core/runnables',
  '@langchain/core/output_parsers',
  '@langchain/core/tools',
  '@langchain/core/embeddings',
]) require(m);\n`,
    );

    // 1. Pre-loaded CJS @langchain/core before --import: register.mjs patches ESM callbacks/manager (flipping
    // OpenInference's global isPatched() to true), but CJS CallbackManager is still unpatched, so fallback openai span stays.
    const cjsCode = `
const otel = require('@flashcat/genai-otel');
const { ChatOpenAI } = require('@langchain/openai');
(async () => {
  const model = new ChatOpenAI({ model: 'gpt-4o', apiKey: 'sk-test', maxRetries: 0, configuration: { baseURL: process.env.OPENAI_BASE_URL } });
  const out = (await model.invoke('我的订单到哪了')).content;
  await otel.flush();
  console.log('RESULT:' + JSON.stringify({ out, d: otel.diagnostics() }));
})();`;
    const { result: preloaded } = await runScript('lcoai', cjsCode, {
      ext: 'cjs',
      nodeArgs: ['--require', preload, '--import', '@flashcat/genai-otel/register'],
      env: { ...env, OTEL_SERVICE_NAME: 'x', OTEL_METRICS_EXPORTER: 'none', OPENAI_BASE_URL: openai.url },
    });
    assert.equal(preloaded.out, '您的订单已发货');
    assert.equal(inst(preloaded.d, 'langchain').status, 'loaded_before_init');
    const spans1 = c.spans();
    const names1 = spans1.map((s) => s.scope + ':' + s.name).join(',');
    const lc1 = spans1.filter((s) => s.scope.includes('openinference-instrumentation-langchain') && s.attrs['openinference.span.kind'] === 'LLM');
    const oai1 = spans1.filter((s) => s.scope.includes('openinference-instrumentation-openai'));
    assert.equal(lc1.length, 0, names1);
    assert.equal(oai1.length, 1, 'Fallback openai span must not be suppressed by ESM isPatched(): ' + names1);

    // 2. Without preloading, a CJS app started with --import patches CJS CallbackManager and still deduplicates.
    const countBefore = c.spans().length;
    const { result: normal } = await runScript('lcoai', cjsCode, {
      ext: 'cjs',
      nodeArgs: ['--import', '@flashcat/genai-otel/register'],
      env: { ...env, OTEL_SERVICE_NAME: 'x', OTEL_METRICS_EXPORTER: 'none', OPENAI_BASE_URL: openai.url },
    });
    assert.equal(normal.out, '您的订单已发货');
    assert.equal(inst(normal.d, 'langchain').status, 'installed');
    const spans2 = c.spans().slice(countBefore);
    const names2 = spans2.map((s) => s.scope + ':' + s.name).join(',');
    const lc2 = spans2.filter((s) => s.scope.includes('openinference-instrumentation-langchain') && s.attrs['openinference.span.kind'] === 'LLM');
    const oai2 = spans2.filter((s) => s.scope.includes('openinference-instrumentation-openai'));
    assert.equal(lc2.length, 1, names2);
    assert.equal(oai2.length, 0, names2);
  }));

test('When @langchain/openai is imported under an ESM hook before init, LangChainOpenAIDedupe initializes safely without crashing model calls', () =>
  withCollector(async (c, env) => {
    const hookParent = pathToFileURL(join(appDir('lcoai'), 'node_modules', '@flashcat', 'genai-otel', 'dist', 'index.mjs')).href;
    const code = `
import { register } from 'node:module';
register('@opentelemetry/instrumentation/hook.mjs', ${JSON.stringify(hookParent)}, { data: { exclude: [/\\/node_modules\\/langsmith\\//] } });
const lcoai = await import('@langchain/openai');
const otel = await import('@flashcat/genai-otel');
otel.init({ serviceName: 'x', metrics: false });
const model = new lcoai.ChatOpenAI({ model: 'gpt-4o', apiKey: 'sk-test', maxRetries: 0, configuration: { baseURL: process.env.OPENAI_BASE_URL } });
const out = (await model.invoke('我的订单到哪了')).content;
await otel.flush();
console.log('RESULT:' + JSON.stringify({
  out,
  completionsWrapped: Boolean(lcoai.ChatOpenAICompletions?.prototype?.completionWithRetry?.__wrapped),
  responsesWrapped: Boolean(lcoai.ChatOpenAIResponses?.prototype?.completionWithRetry?.__wrapped),
}));`;
    const { result } = await runScript('lcoai', code, {
      ext: 'mjs',
      env: { ...env, OPENAI_BASE_URL: openai.url },
    });
    assert.equal(result.out, '您的订单已发货');
    assert.equal(result.completionsWrapped, true);
    assert.equal(result.responsesWrapped, true);
  }));

test('When CJS @langchain/openai is loaded outside app bases, dedupe still resolves its CallbackManager and prevents double counting', () =>
  withCollector(async (c, env) => {
    const subEntry = join(appDir('lcoai'), 'index.cjs');
    const code = `
const { createRequire } = require('node:module');
const otel = require('@flashcat/genai-otel');
otel.init({ serviceName: 'x', metrics: false });
// Load the app's own CJS CallbackManager as well so the fallback !cjsCm branch cannot mask misclassification.
require('@langchain/core/callbacks/manager');
const subReq = createRequire(${JSON.stringify(subEntry)});
const { ChatOpenAI } = subReq('@langchain/openai');
(async () => {
  const model = new ChatOpenAI({ model: 'gpt-4o', apiKey: 'sk-test', maxRetries: 0, configuration: { baseURL: process.env.OPENAI_BASE_URL } });
  const out = (await model.invoke('我的订单到哪了')).content;
  await otel.flush();
  console.log('RESULT:' + JSON.stringify({ out }));
})();`;
    const { result } = await runScript('oi', code, {
      ext: 'cjs',
      env: { ...env, OPENAI_BASE_URL: openai.url },
    });
    assert.equal(result.out, '您的订单已发货');
    const spans = c.spans();
    const names = spans.map((s) => s.scope + ':' + s.name).join(',');
    const lc = spans.filter((s) => s.scope.includes('openinference-instrumentation-langchain') && s.attrs['openinference.span.kind'] === 'LLM');
    const oai = spans.filter((s) => s.scope.includes('openinference-instrumentation-openai'));
    assert.equal(lc.length, 1, names);
    assert.equal(oai.length, 0, names);
  }));

test('A foreign shimmer wrapper reports skipped_conflict by default, and prefer=flashcat installs instrumentation anyway', async () => {
  const pre = `
const otel = require('@flashcat/genai-otel');
const { OpenAI } = require('openai');
const proto = OpenAI.Chat.Completions.prototype;
const orig = proto.create;
const wrapped = function (...a) { return orig.apply(this, a); };
Object.defineProperty(wrapped, '__wrapped', { value: true });
proto.create = wrapped;
`;
  let { result } = await runScript('main', pre + `console.log('RESULT:' + JSON.stringify(otel.init({ serviceName: 'x', exporter: 'none', metrics: false })));`, { ext: 'cjs' });
  assert.equal(inst(result, 'openai').status, 'skipped_conflict');
  assert.deepEqual(inst(result, 'openai').foreign, ['OpenAI.Chat.Completions.prototype.create.__wrapped']);
  ({ result } = await runScript('main', pre + `console.log('RESULT:' + JSON.stringify(otel.init({ serviceName: 'x', exporter: 'none', metrics: false, prefer: 'flashcat' })));`, { ext: 'cjs' }));
  assert.equal(inst(result, 'openai').status, 'loaded_before_init');
});

test('A CommonJS target required before init reports loaded_before_init and suggests --import', async () => {
  const code = `
const { OpenAI } = require('openai');
const otel = require('@flashcat/genai-otel');
console.log('RESULT:' + JSON.stringify(otel.init({ serviceName: 'x', exporter: 'none', metrics: false })));
`;
  const { result } = await runScript('main', code, { ext: 'cjs' });
  const i = inst(result, 'openai');
  assert.equal(i.status, 'loaded_before_init');
  assert.match(i.hint, /--import @flashcat\/genai-otel\/register/);
});

test('instrumentations / disabledInstrumentations / OTEL_NODE_DISABLED_INSTRUMENTATIONS', async () => {
  let { result } = await runScript('main', `import * as otel from '@flashcat/genai-otel';\nconsole.log('RESULT:' + JSON.stringify(otel.init({ serviceName: 'x', exporter: 'none', metrics: false, disabledInstrumentations: ['openai'] })));`, {
    env: { OTEL_NODE_DISABLED_INSTRUMENTATIONS: 'anthropic' },
  });
  assert.equal(inst(result, 'openai').status, 'disabled');
  assert.equal(inst(result, 'anthropic').status, 'disabled');
  assert.equal(inst(result, 'ai').status, 'installed');
  assert.equal(inst(result, 'bedrock').status, 'not_present');
  ({ result } = await runScript('main', `import * as otel from '@flashcat/genai-otel';\nconsole.log('RESULT:' + JSON.stringify(otel.init({ serviceName: 'x', exporter: 'none', metrics: false, instrumentations: ['openai'] })));`));
  assert.deepEqual(result.instrumentations.map((i) => i.lib), ['openai']);
});

test('Zero-code --import leaves langsmith unwrapped, so an ESM app with langsmith 0.16.2 starts', async () => {
  const code = `
import * as langsmith from 'langsmith';
import { CallbackManager } from '@langchain/core/callbacks/manager';
console.log('RESULT:' + JSON.stringify({ client: typeof langsmith.Client, manager: typeof CallbackManager }));
`;
  const { result, stderr } = await runScript('oi', code, {
    nodeArgs: ['--import', '@flashcat/genai-otel/register'],
    env: { OTEL_SERVICE_NAME: 'x', OTEL_TRACES_EXPORTER: 'none', OTEL_METRICS_EXPORTER: 'none' },
  });
  assert.deepEqual(result, { client: 'function', manager: 'function' });
  assert.doesNotMatch(stderr, /ESM 补丁没有打上/);
});

test('LangChain in ESM uses the register manuallyInstrument fallback', () =>
  withCollector(async (c, env) => {
    const code = `
import * as otel from '@flashcat/genai-otel';
import { FakeListChatModel } from '@langchain/core/utils/testing';
const model = new FakeListChatModel({ responses: ['您的订单已发货'] });
const out = await otel.session({ conversationId: 'c-lc-esm' }, () => otel.agent('kefu', async (q) => (await model.invoke(q)).content)('hi'));
await otel.flush();
console.log('RESULT:' + JSON.stringify({ out, d: otel.diagnostics() }));
`;
    const { result } = await runScript('oi', code, { nodeArgs: ['--import', '@flashcat/genai-otel/register'], env: { ...env, OTEL_SERVICE_NAME: 'x' } });
    assert.equal(result.out, '您的订单已发货');
    assert.equal(inst(result.d, 'langchain').status, 'installed');
    const spans = c.spans();
    const ag = spans.find((s) => s.scope === 'flashcat.genai');
    const lc = spans.find((s) => s.scope.includes('openinference-instrumentation-langchain'));
    assert.ok(lc, spans.map((s) => s.scope + ':' + s.name).join(','));
    assert.equal(lc.parent, ag.spanId);
    assert.equal(lc.attrs['gen_ai.conversation.id'], 'c-lc-esm');
  }));

test('Bedrock ConverseCommand emits a chat span (client 3.1167.0 and instrumentation 0.80.0)', () =>
  withCollector(async (c, env) => {
    // Mock the Bedrock Runtime Converse endpoint.
    const { createServer } = await import('node:http');
    const srv = createServer((req, res) => {
      req.resume();
      req.on('end', () => {
        res.writeHead(200, { 'Content-Type': 'application/json' });
        res.end(JSON.stringify({
          output: { message: { role: 'assistant', content: [{ text: '您的订单已发货' }] } },
          stopReason: 'end_turn',
          usage: { inputTokens: 33, outputTokens: 7, totalTokens: 40 },
          metrics: { latencyMs: 5 },
        }));
      });
    });
    await new Promise((r) => srv.listen(0, '127.0.0.1', r));
    try {
      const code = `
const otel = require('@flashcat/genai-otel');
const d = otel.init({ serviceName: 'x', metrics: false });
const { BedrockRuntimeClient, ConverseCommand } = require('@aws-sdk/client-bedrock-runtime');
const { NodeHttpHandler } = require('@smithy/node-http-handler');   // The mock server speaks HTTP/1.1 only. The Bedrock Runtime client defaults to HTTP/2.
(async () => {
  const client = new BedrockRuntimeClient({ region: 'us-east-1', endpoint: process.env.FAKE_BEDROCK, requestHandler: new NodeHttpHandler(),
    credentials: { accessKeyId: 'AKIDTEST', secretAccessKey: 'secret' } });
  const answer = otel.agent('kefu', async (q) => (await client.send(new ConverseCommand({ modelId: 'anthropic.claude-test', messages: [{ role: 'user', content: [{ text: q }] }] }))).output.message.content[0].text);
  const out = await otel.session({ conversationId: 'c-br' }, () => answer('hi'));
  await otel.flush();
  console.log('RESULT:' + JSON.stringify({ out, d }));
})();
`;
      const { result } = await runScript('bedrock', code, { ext: 'cjs', env: { ...env, FAKE_BEDROCK: `http://127.0.0.1:${srv.address().port}` } });
      assert.equal(result.out, '您的订单已发货');
      assert.equal(inst(result.d, 'bedrock').status, 'installed');
      assert.equal(inst(result.d, 'bedrock').source, 'upstream');
      const spans = c.spans();
      const ag = spans.find((s) => s.scope === 'flashcat.genai');
      const chat = spans.find((s) => s.attrs['gen_ai.operation.name'] === 'chat');
      assert.ok(chat, spans.map((s) => s.scope + ':' + s.name).join(','));
      assert.equal(chat.parent, ag.spanId);
      assert.equal(chat.attrs['gen_ai.usage.input_tokens'], 33);
      assert.equal(chat.attrs['gen_ai.conversation.id'], 'c-br');
    } finally {
      await new Promise((r) => srv.close(r));
    }
  }));

test('Bedrock reports not_present when the client is absent', async () => {
  const { result } = await runScript('main', `import * as otel from '@flashcat/genai-otel';\nconsole.log('RESULT:' + JSON.stringify(otel.init({ serviceName: 'x', exporter: 'none', metrics: false })));`);
  assert.equal(inst(result, 'bedrock').status, 'not_present');
  assert.equal(inst(result, 'bedrock').source, 'upstream');
});
