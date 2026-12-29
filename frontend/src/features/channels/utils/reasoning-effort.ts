import type { ChannelSettings, OverrideOperation } from '../data/schema';
import type { ReasoningEffortCapability } from './reasoning-effort-capability';

type Snapshot = (Pick<ChannelSettings, 'bodyOverrideOperations' | 'transformOptions'> & { overrideParameters?: string }) | null | undefined;
export type EffortSetting =
  | { kind: 'inherit' | 'unsupported' | 'custom' }
  | { kind: 'fixed'; level: string; index: number; budgetGuard: boolean; mapped: boolean };
export type AdaptiveSetting = { kind: 'unsupported' | 'custom' | 'on' | 'off' };

/** An intent, not a cached operations array. Recheck it on the latest settings before writing. */
export type EffortChange = { path: string; previous: string | null; next: string | null };

/** An intent like EffortChange: `previous` is the switch state the user saw, rechecked before writing. */
export type AdaptiveChange = { previous: boolean; next: boolean };

const responsesLevel = 'reasoning.effort';
const responsesBudget = 'reasoning.max_tokens';
const messagesLevel = 'output_config.effort';
const geminiThinking = 'generationConfig.thinkingConfig';
const geminiLevel = `${geminiThinking}.thinkingLevel`;
const geminiBudget = `${geminiThinking}.thinkingBudget`;
// A numeric budget and a named level are alternatives. Keep the original,
// always-true Go template as an ownership tag. An ordinary user delete at
// the same path must never be adopted and removed by "use client setting".
const budgetGuardCondition = '{{/* axonhub:channel-editor:fixed-thinking-level */}}true';
const budgetPaths: ReadonlyMap<string, string> = new Map<string, string>([
  [responsesLevel, responsesBudget],
  [geminiLevel, geminiBudget],
]);

// Opus 4.7+ reject thinking.type=enabled with budget_tokens on the Messages wire. One
// literal set of the whole object is a separate channel switch, not an effort rule.
const adaptiveThinking = '{"type":"adaptive"}';

// Saved wire literals are not the same as levels selectable for today's models.
const existingLevels: ReadonlyMap<string, readonly string[]> = new Map([
  ['reasoning_effort', ['none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max']],
  [responsesLevel, ['none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max']],
  [messagesLevel, ['low', 'medium', 'high', 'xhigh', 'max']],
  [geminiLevel, ['minimal', 'low', 'medium', 'high', 'MINIMAL', 'LOW', 'MEDIUM', 'HIGH']],
]);

// The snake_case containers themselves can compete, even without an effort leaf.
const geminiAlternatePaths = [
  geminiBudget, `${geminiThinking}.thinking_level`, `${geminiThinking}.thinking_budget`,
  'generation_config', 'generationConfig.thinking_config',
];

// Other wire shapes matter too: a provider/type switch must not relabel an existing
// Chat rule as Responses, or append a second incompatible override. A rule that
// rewrites `model` can also invalidate every catalog-derived choice.
const effortPaths = [
  ...existingLevels.keys(), ...geminiAlternatePaths, responsesBudget,
  // Antigravity wraps the Gemini payload; old rules can survive a type switch.
  ...[geminiLevel, ...geminiAlternatePaths].map((path) => `request.${path}`), 'request.model', 'model',
  'think', 'thinking.type', 'thinking.budget_tokens', 'thinking.enabled', 'enable_thinking', 'thinking_enabled',
  'reasoning.enabled', 'reasoning_enabled', 'reasoning_budget', 'thinking_budget',
  'chat_template_kwargs.enable_thinking', 'chat_template_kwargs.thinking_budget',
  'extra_body.google.thinking_config',
].map((path) => path.split('.'));

function touchesEffort(path: string | undefined): boolean {
  // Keep only the literal object-key prefix. Escapes, forced keys, wildcards,
  // queries, modifiers, etc. are opaque. Array indices can create an array at
  // a missing parent, so even `reasoning.0` may conflict with `reasoning.effort`.
  const segments = (path ?? '').split('.');
  let literalLength = 0;
  for (const segment of segments) {
    if (!segment || /[^a-zA-Z0-9_-]/.test(segment) || /^\d+$/.test(segment) || segment === '-1') break;
    literalLength++;
  }
  return effortPaths.some((protectedPath) => {
    for (let i = 0; i < Math.min(literalLength, protectedPath.length); i++) {
      if (segments[i] === protectedPath[i]) continue;
      // A case variant can shadow the whole containing object in typed decoders.
      return segments[i].toLowerCase() === protectedPath[i].toLowerCase();
    }
    return true;
  });
}

function isEmptyStringOperand(value: unknown): boolean {
  return value == null || value === '';
}

function hasNoExtraOperands(op: OverrideOperation): boolean {
  return isEmptyStringOperand(op.from) && isEmptyStringOperand(op.to) && op.match == null && op.index == null && op.splat == null;
}

function isBudgetGuard(op: OverrideOperation, budgetPath: string): boolean {
  return op.op === 'delete' && op.path === budgetPath && op.condition === budgetGuardCondition &&
    isEmptyStringOperand(op.value) && hasNoExtraOperands(op);
}

function isAdaptiveThinking(op: OverrideOperation): boolean {
  return op.op === 'set' && op.path === 'thinking' && op.value === adaptiveThinking &&
    isEmptyStringOperand(op.condition) && hasNoExtraOperands(op);
}

export function hasUnresolvedLegacyBody(settings: Snapshot): boolean {
  // ChannelSettings.bodyOverrideOperations in GraphQL is the *effective* list: even
  // [] wins over deprecated overrideParameters. Raw pre-migration snapshots are not
  // valid ChannelSettingsInput. Never invent an order for a Go map or send [] for it.
  if (settings?.bodyOverrideOperations != null || !settings?.overrideParameters?.trim()) return false;
  try {
    const parsed: unknown = JSON.parse(settings.overrideParameters);
    return parsed === null || typeof parsed !== 'object' || Object.keys(parsed).length > 0;
  } catch {
    return true;
  }
}

export function inspectReasoningEffort(settings: Snapshot, { path }: ReasoningEffortCapability): EffortSetting {
  if (hasUnresolvedLegacyBody(settings)) return { kind: 'custom' };
  const ops = settings?.bodyOverrideOperations ?? [];
  const mapped = Boolean(settings?.transformOptions?.reasoningEffortMapping?.length);
  const levels = path === null ? undefined : existingLevels.get(path);
  const budgetPath = path === null ? undefined : budgetPaths.get(path);
  let fixed: Extract<EffortSetting, { kind: 'fixed' }> | undefined;
  let guard = -1;
  // Only the Messages wire has the adaptive switch; a second copy is still custom.
  let skipAdaptive = path === messagesLevel;
  for (const [index, op] of ops.entries()) {
    if (budgetPath && guard < 0 && isBudgetGuard(op, budgetPath)) {
      guard = index;
      continue;
    }
    if (skipAdaptive && isAdaptiveThinking(op)) {
      skipAdaptive = false;
      continue;
    }
    const transfer = op.op === 'copy' || op.op === 'rename';
    if (transfer ? !touchesEffort(op.from) && !touchesEffort(op.to) : !touchesEffort(op.path)) continue;
    // A unique literal set can be managed in place. Multiple relevant operations,
    // parents/children, fallback, templates, conditional writes, deletes, and reads
    // by copy/rename are advanced rules, even if one branch ends in a constant.
    if (fixed || !path || op.op !== 'set' || op.path !== path || !isEmptyStringOperand(op.condition) ||
      !hasNoExtraOperands(op) || typeof op.value !== 'string' || !levels?.includes(op.value)) return { kind: 'custom' };
    fixed = { kind: 'fixed', level: op.value, index, budgetGuard: guard >= 0, mapped };
  }
  if (guard >= 0 && fixed?.index !== guard + 1) return { kind: 'custom' };
  // The mapping runs BEFORE transformation, body passthrough and final body ops. It
  // isn't a lock. Removing a later fixed set reveals the mapping; never clear it.
  return fixed ?? { kind: mapped ? 'custom' : levels ? 'inherit' : 'unsupported' };
}

export function inspectAdaptiveThinking(settings: Snapshot, capability: ReasoningEffortCapability): AdaptiveSetting {
  if (capability.path !== messagesLevel) return { kind: 'unsupported' };
  // This is also custom for an unresolved legacy body. Otherwise at most one managed set exists.
  if (inspectReasoningEffort(settings, capability).kind === 'custom') return { kind: 'custom' };
  return { kind: settings?.bodyOverrideOperations?.some(isAdaptiveThinking) ? 'on' : 'off' };
}

/** null = stale/ambiguous selection (abort save); {} = leave rules exactly alone. */
export function reasoningEffortPatch(
  settings: Snapshot, capability: ReasoningEffortCapability, change?: EffortChange, adaptive?: AdaptiveChange
): Pick<ChannelSettings, 'bodyOverrideOperations'> | null {
  if (adaptive) {
    const { kind } = inspectAdaptiveThinking(settings, capability);
    if ((kind !== 'on' && kind !== 'off') || adaptive.previous !== (kind === 'on')) return null;
  }
  let ops: OverrideOperation[] | undefined;
  if (change) {
    const { path, previous, next } = change;
    const state = inspectReasoningEffort(settings, capability);
    if (path !== capability.path || (state.kind !== 'inherit' && state.kind !== 'fixed') ||
      previous !== (state.kind === 'fixed' ? state.level : null)) return null;
    if (next !== previous) {
      if (next !== null && !capability.levels.includes(next)) return null;
      ops = [...(settings?.bodyOverrideOperations ?? [])];
      if (next === null) {
        if (state.kind === 'fixed') {
          const { index, budgetGuard } = state;
          ops.splice(budgetGuard ? index - 1 : index, budgetGuard ? 2 : 1);
        }
      } else if (state.kind === 'fixed') {
        // Don't retrofit a delete to a legacy single set just to change its value.
        ops[state.index] = { ...ops[state.index], value: next };
      } else {
        const budgetPath = budgetPaths.get(path);
        if (budgetPath) ops.push({ op: 'delete', path: budgetPath, condition: budgetGuardCondition });
        ops.push({ op: 'set', path, value: next });
      }
    }
  }
  if (adaptive && adaptive.next !== adaptive.previous) {
    ops ??= [...(settings?.bodyOverrideOperations ?? [])];
    // Look it up again: removing the effort set above can shift its index.
    const index = ops.findIndex(isAdaptiveThinking);
    if (adaptive.next && index < 0) ops.push({ op: 'set', path: 'thinking', value: adaptiveThinking });
    if (!adaptive.next && index >= 0) ops.splice(index, 1);
  }
  return ops ? { bodyOverrideOperations: ops } : {};
}
