/**
 * Keep LangChain.js model calls from being counted twice.
 *
 * OpenInference LangChain instrumentation records each chat model and LLM call, with model, usage, and messages, inside the
 * LangChain run tree. `@langchain/openai` calls the openai SDK underneath, so openai instrumentation (upstream for openai <7,
 * OpenInference for openai 7) records the same call again as a separate model span outside that tree, and its usage is counted
 * twice (verified Dec 1, 2026 with @langchain/openai 1.8 and openai 7.66).
 *
 * While LangChain instrumentation is installed, run the openai SDK request that `@langchain/openai` makes under suppressed tracing.
 * The OTel SDK returns a non-recording span for anything started in that scope, so the openai span disappears and the LangChain
 * span remains. LangChain starts its spans in callbacks before and after the request, outside the scope. Direct openai calls
 * elsewhere in the application keep their spans.
 *
 * Wrap `completionWithRetry` on every exported class that defines its own (ChatOpenAICompletions, ChatOpenAIResponses, and the
 * OpenAI LLM in 1.x; ChatOpenAI in 0.x). Leave `embeddingWithRetry` alone: LangChain.js embeddings emit no callbacks, so the
 * openai span is their only record.
 */

import { context as otelContext } from '@opentelemetry/api';
import { suppressTracing } from '@opentelemetry/core';
import { InstrumentationBase, InstrumentationNodeModuleDefinition, isWrapped } from '@opentelemetry/instrumentation';
import { state } from './state';
import { VERSION } from './version';

export const LANGCHAIN_OPENAI_SCOPE = 'flashcat.instrumentation.langchain-openai';
const METHOD = 'completionWithRetry';

export class LangChainOpenAIDedupe extends InstrumentationBase {
  private readonly patched = new Set<any>();
  private readonly shouldSuppress: () => boolean;

  constructor(shouldSuppress: () => boolean = () => true, config: Record<string, unknown> = {}) {
    super(LANGCHAIN_OPENAI_SCOPE, VERSION, config);
    this.shouldSuppress = shouldSuppress;
  }

  protected init() {
    return [
      new InstrumentationNodeModuleDefinition(
        '@langchain/openai',
        ['*'],
        (mod: any) => {
          this.manuallyInstrument(mod);
          return mod;
        },
        () => this.unpatchAll(),
      ),
    ];
  }

  /** Patch a loaded `@langchain/openai` module (CJS or ESM). Safe to call repeatedly. */
  manuallyInstrument(mod: any): void {
    for (const key of Object.keys(mod ?? {})) {
      let proto: any;
      try {
        proto = mod[key]?.prototype;
      } catch {
        continue;
      }
      if (!proto || !Object.prototype.hasOwnProperty.call(proto, METHOD)) continue;
      if (typeof proto[METHOD] !== 'function' || isWrapped(proto[METHOD])) continue;
      const shouldSuppress = this.shouldSuppress;
      this._wrap(proto, METHOD, (original: (...a: any[]) => any) =>
        function suppressedCompletion(this: unknown, ...args: any[]) {
          if (!shouldSuppress()) return original.apply(this, args);
          return otelContext.with(suppressTracing(otelContext.active()), () => original.apply(this, args));
        },
      );
      this.patched.add(proto);
    }
  }

  private unpatchAll(): void {
    for (const proto of this.patched) if (isWrapped(proto[METHOD])) this._unwrap(proto, METHOD);
    this.patched.clear();
  }

  override disable(): void {
    super.disable();
    this.unpatchAll();
  }
}

/**
 * Install the dedupe next to LangChain instrumentation.
 * Only suppress openai spans when OpenInference LangChain instrumentation has actually patched CallbackManager.
 * When `@langchain/core` was loaded before init and `isPatched` is unavailable, skip installing the dedupe so
 * fallback openai spans are never suppressed.
 */
export function augmentLangChain(_inst?: unknown, loaded = false, mod?: any): boolean {
  const isPatched =
    typeof mod?.isPatched === 'function'
      ? () => {
          try {
            return Boolean(mod.isPatched());
          } catch {
            return false;
          }
        }
      : undefined;
  if (loaded && !isPatched) return false;
  state().instances['langchain-openai'] = { source: 'flashcat', inst: new LangChainOpenAIDedupe(isPatched) };
  return true;
}
