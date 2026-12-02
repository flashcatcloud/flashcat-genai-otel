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

import { createRequire } from 'node:module';
import * as path from 'node:path';
import { context as otelContext } from '@opentelemetry/api';
import { suppressTracing } from '@opentelemetry/core';
import { InstrumentationBase, InstrumentationNodeModuleDefinition, isWrapped } from '@opentelemetry/instrumentation';
import { localRequire } from './req';
import { state } from './state';
import { VERSION } from './version';

export const LANGCHAIN_OPENAI_SCOPE = 'flashcat.instrumentation.langchain-openai';
const METHOD = 'completionWithRetry';
const LC_OPENAI_PKG = '@langchain/openai';
const LC_MANAGER_SPECIFIER = '@langchain/core/callbacks/manager';

function isCallbackManagerPatched(cmMod: any): boolean {
  const cm = cmMod?.CallbackManager;
  if (!cm) return false;
  return (typeof cm._configureSync === 'function' && isWrapped(cm._configureSync)) || (typeof cm.configure === 'function' && isWrapped(cm.configure));
}

function resolveFrom(specifier: string, bases: string[]): string | undefined {
  for (const base of bases) {
    try {
      return createRequire(path.join(base, '__flashcat_genai_otel__.js')).resolve(specifier);
    } catch {
      // Keep searching.
    }
  }
  return undefined;
}

function cjsExports(resolved: string | undefined): any | undefined {
  if (!resolved) return undefined;
  const m = localRequire.cache[resolved];
  return m && m.loaded ? m.exports : undefined;
}

function exportsContainProto(mod: any, proto: unknown): boolean {
  for (const key of Object.keys(mod ?? {})) {
    try {
      if (mod[key]?.prototype === proto) return true;
    } catch {
      // Ignore throwing getters on unrelated exports.
    }
  }
  return false;
}

function isLangChainOpenAICacheFile(filename: string): boolean {
  return filename.replace(/\\/g, '/').includes('/@langchain/openai/');
}

export class LangChainOpenAIDedupe extends InstrumentationBase {
  private readonly patched = new Set<any>();
  private readonly shouldSuppress: (proto: any) => boolean;

  constructor(shouldSuppress: (proto: any) => boolean = () => true, config: Record<string, unknown> = {}) {
    // Pass enabled: false so super() cannot synchronously replay import-in-the-middle hooks before ES2022 class fields initialize.
    super(LANGCHAIN_OPENAI_SCOPE, VERSION, { ...config, enabled: false });
    this.shouldSuppress = shouldSuppress;
    if (config.enabled !== false) this.enable();
  }

  protected init() {
    return [
      new InstrumentationNodeModuleDefinition(
        LC_OPENAI_PKG,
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
      const self = this;
      this._wrap(proto, METHOD, (original: (...a: any[]) => any) =>
        function suppressedCompletion(this: unknown, ...args: any[]) {
          let suppress = false;
          try {
            suppress = self.shouldSuppress(proto);
          } catch {
            suppress = false;
          }
          if (!suppress) return original.apply(this, args);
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
 * Verify the CallbackManager belonging to the same module format (CJS vs ESM) as the calling `@langchain/openai`
 * class: OpenInference's `mod.isPatched()` is a process-wide boolean that ESM `manuallyInstrument()` can flip
 * even when the CJS CallbackManager was pre-loaded and never patched.
 */
export function augmentLangChain(_inst?: unknown, loaded = false, mod?: any, bases: string[] = [process.cwd()]): boolean {
  const globalIsPatched =
    typeof mod?.isPatched === 'function'
      ? () => {
          try {
            return Boolean(mod.isPatched());
          } catch {
            return false;
          }
        }
      : undefined;
  if (loaded && !globalIsPatched) return false;

  const cjsOpenAiPathCache = new WeakMap<object, string | null>();
  const findCjsOpenAiPath = (proto: any): string | undefined => {
    if (!proto || typeof proto !== 'object') return undefined;
    const cached = cjsOpenAiPathCache.get(proto);
    if (cached !== undefined) return cached ?? undefined;
    const direct = resolveFrom(LC_OPENAI_PKG, bases);
    if (direct && exportsContainProto(cjsExports(direct), proto)) {
      cjsOpenAiPathCache.set(proto, direct);
      return direct;
    }
    for (const m of Object.values(localRequire.cache)) {
      if (!m?.loaded || !isLangChainOpenAICacheFile(m.filename)) continue;
      if (exportsContainProto(m.exports, proto)) {
        cjsOpenAiPathCache.set(proto, m.filename);
        return m.filename;
      }
    }
    cjsOpenAiPathCache.set(proto, null);
    return undefined;
  };

  const shouldSuppress = (proto: any): boolean => {
    const cjsOpenAiPath = findCjsOpenAiPath(proto);
    if (cjsOpenAiPath) {
      let cmPath: string | undefined;
      try {
        cmPath = createRequire(cjsOpenAiPath).resolve(LC_MANAGER_SPECIFIER);
      } catch {
        // Fall back to resolving from application bases.
      }
      cmPath ??= resolveFrom(LC_MANAGER_SPECIFIER, bases);
      return isCallbackManagerPatched(cjsExports(cmPath));
    }
    const esmMod = state().instances['langchain']?.esmMod;
    if (esmMod) return isCallbackManagerPatched(esmMod);
    const cjsCm = cjsExports(resolveFrom(LC_MANAGER_SPECIFIER, bases));
    if (!cjsCm && globalIsPatched) return globalIsPatched();
    return false;
  };

  state().instances['langchain-openai'] = { source: 'flashcat', inst: new LangChainOpenAIDedupe(shouldSuppress) };
  return true;
}
