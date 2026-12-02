/**
 * Put OpenAI Agents SDK model calls under the agent span that made them.
 *
 * Upstream `@opentelemetry/instrumentation-openai-agents` 0.2.0 builds the run, agent, and function tool spans from the
 * Agents SDK trace processor callbacks and records the OTel context of each span, but never makes that context active.
 * Model calls therefore run in whatever context the caller had, and the openai instrumentation (upstream for openai <7,
 * OpenInference for openai 7) starts each model span as a new trace unless the application wraps the run in its own span
 * (verified Dec 1, 2026 with @openai/agents 0.23 and openai 7.66).
 *
 * Wrap getResponse and getStreamedResponse on the Agents SDK's OpenAI model classes so each call runs with the
 * processor's current Agents span attached to the active context. The model span then becomes a child of invoke_agent
 * without discarding session, baggage, or tracing suppression from the caller's context.
 * Hook in through `_patchRunner`, which upstream calls with the Agents module when it loads, so the wrap also covers ESM imports.
 * The processor and its record maps are private. Names were verified against 0.2.0 (^0.2.0 resolves to 0.2.x).
 * Missing fields leave the call unchanged, and instrumentation errors never reach the application.
 */

import { context as otelContext, trace, type Context, type Span } from '@opentelemetry/api';
import { isWrapped } from '@opentelemetry/instrumentation';

const MODEL_CLASSES = ['OpenAIChatCompletionsModel', 'OpenAIResponsesModel'];

/** The OTel span recorded for the current Agents span, or for the current trace when the span has no record yet. */
function recordedSpan(processor: any, agents: any): Span | undefined {
  try {
    const span = agents.getCurrentSpan?.();
    const rec = span ? processor?._spanRecords?.get?.(span) : undefined;
    const fromSpan = rec?.span ?? (rec?.context ? trace.getSpan(rec.context) : undefined);
    if (fromSpan) return fromSpan;
    const tr = agents.getCurrentTrace?.();
    const trec = tr ? processor?._traceRecords?.get?.(tr) : undefined;
    return trec?.span ?? (trec?.context ? trace.getSpan(trec.context) : undefined);
  } catch {
    return undefined;
  }
}

/** Attach the recorded agent span to the active context so session, baggage, and tracing suppression stay intact. */
function withRecordedSpan(processor: any, agents: any): Context | undefined {
  const span = recordedSpan(processor, agents);
  return span ? trace.setSpan(otelContext.active(), span) : undefined;
}

/** Run every step of an async iterator in ctx. The generator body runs during next(), where the model request starts. */
function bindIterator<T>(ctx: Context, it: AsyncIterator<T> & Partial<AsyncIterable<T>>): AsyncIterator<T> & AsyncIterable<T> {
  const bound: AsyncIterator<T> & AsyncIterable<T> = {
    next: (...a: [] | [any]) => otelContext.with(ctx, () => it.next(...a)),
    return: (v?: any) => otelContext.with(ctx, () => (it.return ? it.return(v) : Promise.resolve({ done: true as const, value: v }))),
    throw: (e?: any) => otelContext.with(ctx, () => (it.throw ? it.throw(e) : Promise.reject(e))),
    [Symbol.asyncIterator]: () => bound,
  };
  return bound;
}

export function patchAgentModels(inst: any, agents: any): void {
  const processor = () => inst._getProcessor?.() ?? inst._processor;
  for (const name of MODEL_CLASSES) {
    const proto = agents?.[name]?.prototype;
    if (!proto) continue;
    if (typeof proto.getResponse === 'function' && !isWrapped(proto.getResponse)) {
      inst._wrap(proto, 'getResponse', (original: (...a: any[]) => any) =>
        function patchedGetResponse(this: unknown, ...args: any[]) {
          const ctx = withRecordedSpan(processor(), agents);
          return ctx ? otelContext.with(ctx, () => original.apply(this, args)) : original.apply(this, args);
        },
      );
    }
    if (typeof proto.getStreamedResponse === 'function' && !isWrapped(proto.getStreamedResponse)) {
      inst._wrap(proto, 'getStreamedResponse', (original: (...a: any[]) => any) =>
        function patchedGetStreamedResponse(this: unknown, ...args: any[]) {
          const ctx = withRecordedSpan(processor(), agents);
          const res = ctx ? otelContext.with(ctx, () => original.apply(this, args)) : original.apply(this, args);
          return ctx && typeof res?.next === 'function' ? bindIterator(ctx, res) : res;
        },
      );
    }
  }
}

export function augmentOpenAIAgents(inst: any): boolean {
  const patchRunner = inst?._patchRunner;
  if (typeof patchRunner !== 'function' || typeof inst._wrap !== 'function') return false;
  inst._patchRunner = function (this: any, agents: any) {
    patchRunner.call(this, agents);
    try {
      patchAgentModels(this, agents);
    } catch {
      // Keep the upstream spans if the model wrap fails.
    }
  };
  // Also cover callers that pass an already-enabled instrumentation whose module was patched earlier.
  if (inst._module) {
    try {
      patchAgentModels(inst, inst._module);
    } catch {
      // Keep the upstream spans if the model wrap fails.
    }
  }
  return true;
}
