/**
 * Zero-code entry point for ESM and CJS apps: `node --import @flashcat/genai-otel/register app.js`. --import always loads this ESM build.
 *
 * 1. Register the ESM loader hook (`@opentelemetry/instrumentation/hook.mjs`, via import-in-the-middle)
 *       so it can patch model SDK imports. Use --import to run before application code.
 * 2. Call init() using settings from FLASHCAT_* and OTEL_* environment variables.
 * 3. Apply the ESM fallback for OpenInference and built-in MCP instrumentation.
 */

import { realpathSync } from 'node:fs';
import { createRequire } from 'node:module';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { isMainThread } from 'node:worker_threads';
import { resolveEsmEntry } from './loader';
import { log } from './log';
import { boot } from './register-common';
import { localRequire } from './req';
import { state } from './state';

boot();

/**
 * OpenInference instrumentation for openai >=7 and LangChain depends on @opentelemetry/instrumentation 0.46.0.
 * Its import-in-the-middle 1.7 hook is separate from the 0.301 hook above (import-in-the-middle 3.x),
 * so ESM imports miss its hook. Following the OpenInference docs, import the target ESM build and
 * call manuallyInstrument(). The app later imports the same module instance with its prototype methods already wrapped.
 */
const ESM_MANUAL: Array<[lib: string, specifier: string]> = [
  ['openai', 'openai'],
  ['langchain', '@langchain/core/callbacks/manager'],
  // The MCP client uses subpath exports, so the hook can miss internal ESM files. The fallback is a no-op if the hook already patched them.
  ['mcp', '@modelcontextprotocol/sdk/client/index.js'],
  ['google-genai', '@google/genai'],
];
for (const [lib, specifier] of isMainThread ? ESM_MANUAL : []) {
  const rec = state().instances[lib];
  const manual = rec?.source === 'openinference' || rec?.source === 'flashcat';
  if (!rec || !manual || typeof rec.inst?.manuallyInstrument !== 'function') continue;
  try {
    const mod = await import(specifier);
    rec.inst.manuallyInstrument(mod);
    rec.esmMod = mod;
  } catch (e) {
    log.warn(`${lib} 的 ESM 补丁没有打上（OpenInference manuallyInstrument）：${(e as Error)?.message}`);
  }
}

/**
 * Bundled upstream openai-agents instrumentation patches ESM imports through the import-in-the-middle 3.x hook above.
 * OpenInference packages pull @opentelemetry/instrumentation 0.46 and import-in-the-middle 1.7 into the app's top-level node_modules.
 * npm can then give the upstream package its own nested import-in-the-middle 3.x copy, whose hooks the registered loader never calls.
 * ESM imports of @openai/agents then stay unpatched and no agent spans appear (verified Dec 1, 2026 with @openai/agents 0.23,
 * openai 7.66, and @arizeai/openinference-instrumentation-openai 4.4.5). When the hook missed the module, import it and run the
 * instrumentation's own patch. Pass a plain copy of the namespace, because the patch also wraps top-level functions and namespace
 * properties are read-only. Classes and prototypes are shared, so the wrapped Runner.run and model methods reach the app.
 */
function sameFileUrl(a: string, b: string): boolean {
  if (a === b) return true;
  try {
    return pathToFileURL(realpathSync(fileURLToPath(a))).href === pathToFileURL(realpathSync(fileURLToPath(b))).href;
  } catch {
    return false;
  }
}

/**
 * Import a package from the application's dependency tree. Keep the bare specifier when this package resolves the same
 * canonical file so import-in-the-middle still recognizes the package specifier; otherwise use the app's resolved file URL
 * so isolated layouts such as pnpm work without false warnings.
 */
function esmImportTarget(specifier: string): string {
  const appUrl = resolveEsmEntry(specifier);
  if (!appUrl) return specifier;
  try {
    const selfUrl = import.meta.resolve(specifier);
    if (sameFileUrl(selfUrl, appUrl)) return specifier;
  } catch {
    // Fall back to the application's copy when the bare specifier is unreachable from this package.
  }
  return appUrl;
}

/**
 * Check whether bundled @opentelemetry/instrumentation-openai-agents uses the same import-in-the-middle copy as
 * the @opentelemetry/instrumentation/hook.mjs loader registered in boot(). Only when npm/pnpm splits them into
 * two copies does the loader miss ESM imports of @openai/agents.
 */
function hasSharedOpenAIAgentsEsmHook(): boolean {
  try {
    const hookReq = createRequire(realpathSync(fileURLToPath(import.meta.resolve('@opentelemetry/instrumentation/hook.mjs'))));
    const hookIitm = realpathSync(hookReq.resolve('import-in-the-middle'));
    const agentsInstReq = createRequire(realpathSync(localRequire.resolve('@opentelemetry/instrumentation-openai-agents')));
    const agentsOtelReq = createRequire(realpathSync(agentsInstReq.resolve('@opentelemetry/instrumentation')));
    const agentsIitm = realpathSync(agentsOtelReq.resolve('import-in-the-middle'));
    return hookIitm === agentsIitm;
  } catch {
    return false;
  }
}

if (isMainThread) {
  const rec = state().instances['openai-agents'];
  if (rec?.source === 'upstream' && typeof rec.inst?.getModuleDefinitions === 'function' && !hasSharedOpenAIAgentsEsmHook()) {
    const specifier = '@openai/agents';
    const beforeSigterm = new Set(process.listeners('SIGTERM'));
    try {
      const mod: any = await import(esmImportTarget(specifier));
      if (!mod?.Runner?.prototype?.run?.__wrapped) {
        for (const def of rec.inst.getModuleDefinitions()) {
          if (def?.name === '@openai/agents' && typeof def.patch === 'function') def.patch({ ...mod });
        }
      }
    } catch (e) {
      log.warn(`openai-agents 的 ESM 补丁没有打上：${(e as Error)?.message}`);
    } finally {
      // @openai/agents installs its own SIGTERM listener that yields when another listener is present;
      // mark it so Flashcat's exit hook still shuts down and terminates when no user listener exists.
      for (const fn of process.listeners('SIGTERM')) {
        if (!beforeSigterm.has(fn)) state().ignoredSigtermListeners.add(fn);
      }
    }
  }
}
