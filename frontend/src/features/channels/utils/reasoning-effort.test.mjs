import assert from 'node:assert/strict';
import test from 'node:test';
import { hasUnresolvedLegacyBody, inspectAdaptiveThinking, inspectReasoningEffort, reasoningEffortPatch } from './reasoning-effort.ts';

const chat = { path: 'reasoning_effort', levels: ['low', 'medium', 'high'] };
const responses = { ...chat, path: 'reasoning.effort' };
const messages = { ...chat, path: 'output_config.effort' };
const gemini = { ...chat, path: 'generationConfig.thinkingConfig.thinkingLevel', levels: ['minimal', ...chat.levels] };
const unknown = { path: null, levels: [] };
const guardTag = '{{/* axonhub:channel-editor:fixed-thinking-level */}}true';
const body = (...ops) => Object.freeze({ bodyOverrideOperations: Object.freeze(ops.map(Object.freeze)) });
const set = (path, value = 'high', operands) => ({ op: 'set', path, value, ...operands });
const change = ({ path }, previous, next) => ({ path, previous, next });
const fixed = (level, index, budgetGuard = false, mapped = false) => ({ kind: 'fixed', level, index, budgetGuard, mapped });

const cases = [
  { capability: responses, budget: 'reasoning.max_tokens', sibling: 'reasoning.summary' },
  { capability: gemini, budget: 'generationConfig.thinkingConfig.thinkingBudget', sibling: 'generationConfig.thinkingConfig.includeThoughts' },
];

for (const { capability, budget, sibling } of cases) {
  const { path } = capability;
  const managedDelete = { op: 'delete', path: budget, condition: guardTag };

  test(`${path}: a new selection appends exactly delete then unconditional set; edits keep their position`, () => {
    const insert = { op: 'array_insert', path: 'messages', index: 0, splat: false, value: ' [ {"role":"user","content":"a"} ] ' };
    const append = { op: 'array_append', path: 'messages', value: '[{"role":"user","content":"b"}]' };
    const original = body(insert, append);
    assert.deepEqual(inspectReasoningEffort(original, capability), { kind: 'inherit' });
    assert.deepEqual(reasoningEffortPatch(original, capability, change(capability, null, null)), {});

    const added = reasoningEffortPatch(original, capability, change(capability, null, 'high'));
    assert.deepEqual(added, { bodyOverrideOperations: [insert, append, managedDelete, set(path)] });
    for (const [i, op] of original.bodyOverrideOperations.entries()) assert.strictEqual(added.bodyOverrideOperations[i], op);
    assert.deepEqual(original.bodyOverrideOperations, [insert, append]);

    // The matched pair can be in the middle of the ordered list, including before writes to siblings.
    const later = set(sibling, '  {{.ReasoningEffort}}  ');
    const remove = { op: 'array_remove', path: 'messages', match: Object.freeze({ path: 'reasoning.effort', eq: 'low' }) };
    const guarded = body(insert, ...added.bodyOverrideOperations.slice(2), later, append, remove);
    assert.deepEqual(inspectReasoningEffort(guarded, capability), fixed('high', 2, true));
    assert.deepEqual(reasoningEffortPatch(guarded, capability), {});
    assert.deepEqual(reasoningEffortPatch(guarded, capability, change(capability, 'high', 'high')), {});
    const updated = reasoningEffortPatch(guarded, capability, change(capability, 'high', 'low'));
    assert.deepEqual(updated, { bodyOverrideOperations: [insert, managedDelete, set(path, 'low'), later, append, remove] });
    assert.equal(guarded.bodyOverrideOperations[2].value, 'high');
    for (const i of [0, 1, 3, 4, 5]) assert.strictEqual(updated.bodyOverrideOperations[i], guarded.bodyOverrideOperations[i]);
    assert.deepEqual(reasoningEffortPatch(guarded, capability, change(capability, 'high', null)), {
      bodyOverrideOperations: [insert, later, append, remove],
    });
    assert.deepEqual(reasoningEffortPatch(body(managedDelete, set(path)), capability, change(capability, 'high', null)), {
      bodyOverrideOperations: [],
    });
  });

  test(`${path}: legacy single set updates only the value and never retrofits a delete`, () => {
    const leading = set('metadata.exact', '   {"x": 10, "s": "null"}  ');
    const existing = set(path, 'high', { from: '', to: '', condition: '', match: null, index: null, splat: null });
    const trailing = set(sibling, 'false');
    const snapshot = body(leading, existing, trailing);
    assert.deepEqual(inspectReasoningEffort(snapshot, capability), fixed('high', 1));
    assert.deepEqual(reasoningEffortPatch(snapshot, capability), {});
    assert.deepEqual(reasoningEffortPatch(snapshot, capability, change(capability, 'high', 'high')), {});
    assert.deepEqual(reasoningEffortPatch(snapshot, capability, change(capability, 'high', 'medium')), {
      bodyOverrideOperations: [leading, { ...existing, value: 'medium' }, trailing],
    });
    assert.deepEqual(reasoningEffortPatch(snapshot, capability, change(capability, 'high', null)), { bodyOverrideOperations: [leading, trailing] });
    assert.equal(existing.value, 'high');
  });

  test(`${path}: only the exact tagged, immediately preceding budget delete belongs to a pair`, () => {
    const rule = set(path);
    for (const ops of [
      [managedDelete], [rule, managedDelete], [managedDelete, set(sibling), rule],
      [managedDelete, managedDelete, rule], [managedDelete, rule, rule],
      [managedDelete, set(path, 'high', { condition: 'true' })], [managedDelete, set(path, '{{.ReasoningEffort}}')],
      [managedDelete, rule, { op: 'delete', path: budget }],
      [{ op: 'delete', path: budget }], [{ op: 'delete', path: budget }, rule],
      [{ ...managedDelete, condition: 'true' }, rule], [{ ...managedDelete, condition: `${guardTag} ` }, rule],
      [{ ...managedDelete, path: budget.toUpperCase() }, rule], [{ ...managedDelete, path: `:${budget}` }, rule],
      [managedDelete, rule, { op: 'delete', path: budget.slice(0, budget.lastIndexOf('.')) }],
      [set(budget, '0'), rule], [rule, set(budget, '1234')],
      [{ op: 'copy', from: budget, to: 'metadata.clientBudget' }, rule],
      [{ op: 'rename', from: 'metadata.clientBudget', to: budget }, rule],
    ]) {
      const snapshot = body(...ops);
      const label = JSON.stringify(ops);
      assert.deepEqual(inspectReasoningEffort(snapshot, capability), { kind: 'custom' }, label);
      assert.equal(reasoningEffortPatch(snapshot, capability, change(capability, 'high', null)), null, label);
      assert.equal(reasoningEffortPatch(snapshot, capability, change(capability, null, 'high')), null, label);
      assert.deepEqual(reasoningEffortPatch(snapshot, capability), {}, label);
    }

    const userDelete = { op: 'delete', path: sibling };
    const misplacedTag = { ...managedDelete, path: 'metadata.unrelated' };
    assert.deepEqual(reasoningEffortPatch(body(userDelete, misplacedTag, managedDelete, rule), capability, change(capability, 'high', null)), {
      bodyOverrideOperations: [userDelete, misplacedTag],
    });

    // Empty Go string fields and nullish nullable GraphQL operands aren't extra operands.
    const roundTripped = { ...managedDelete, value: '', from: '', to: '', match: null, index: null, splat: null };
    assert.deepEqual(inspectReasoningEffort(body(roundTripped, rule), capability), fixed('high', 1, true));
  });
}

const extraOperands = [
  { from: 'metadata.effort' }, { to: 'metadata.effort' }, { match: { path: 'key', eq: 'value' } }, { index: 0 }, { splat: false },
];

test('plain set and tagged delete both reject extra operands, even zero/false', () => {
  for (const { capability, budget } of cases) {
    const rule = set(capability.path);
    const managedDelete = { op: 'delete', path: budget, condition: guardTag };
    for (const operand of extraOperands) {
      assert.deepEqual(inspectReasoningEffort(body({ ...rule, ...operand }), capability), { kind: 'custom' });
      assert.deepEqual(inspectReasoningEffort(body({ ...managedDelete, ...operand }, rule), capability), { kind: 'custom' });
    }
    for (const value of ['0', ' ', 0, false, { invalid: true }]) {
      const snapshot = body({ ...managedDelete, value }, rule);
      assert.deepEqual(inspectReasoningEffort(snapshot, capability), { kind: 'custom' });
      assert.equal(reasoningEffortPatch(snapshot, capability, change(capability, 'high', null)), null);
    }
  }
});

test('Chat and Messages add only the literal set, and may precede unrelated writes', () => {
  for (const [capability, sibling] of [[chat, 'reasoning_effort_hint'], [messages, 'output_config.format']]) {
    const trailing = set(sibling, ' {"type":"json_schema"} ');
    const added = reasoningEffortPatch(body(trailing), capability, change(capability, null, 'medium'));
    assert.deepEqual(added, { bodyOverrideOperations: [trailing, set(capability.path, 'medium')] });
    assert.deepEqual(inspectReasoningEffort(body(set(capability.path), trailing), capability), fixed('high', 0));
  }
});

test('any competing operation on the effort is custom in either order, not just the last writer', () => {
  const { path } = responses;
  const rule = set(path);
  for (const advanced of [
    set(path), set(path, 'low'), set(path, '{{.ReasoningEffort}}'), set(path, '__AXONHUB_CLEAR__'),
    set(path, 'high', { condition: 'true' }), set(path, 'high', { condition: '{{if .ReasoningEffort}}true{{end}}' }),
    { op: 'set_if_absent', path, value: 'low' }, { op: 'delete', path },
    { op: 'rename', from: path, to: 'tmp.effort' }, { op: 'rename', from: 'tmp.effort', to: path },
    { op: 'copy', from: path, to: 'tmp.effort' }, { op: 'copy', from: 'tmp.effort', to: path },
    { op: 'copy', from: 'reasoning', to: 'tmp' }, { op: 'copy', from: 'tmp', to: 'reasoning' },
    { op: 'array_append', path, value: '["high"]' },
    set('reasoning', '{"effort":"high"}'), set('reasoning.effort.detail'), set('reasoning_effort'),
  ]) {
    for (const snapshot of [body(advanced, rule), body(rule, advanced)]) {
      const label = JSON.stringify(snapshot);
      assert.deepEqual(inspectReasoningEffort(snapshot, responses), { kind: 'custom' }, label);
      assert.equal(reasoningEffortPatch(snapshot, responses, change(responses, 'high', 'low')), null, label);
      assert.equal(reasoningEffortPatch(snapshot, responses, change(responses, 'high', null)), null, label);
    }
  }
});

test('literal sibling paths and unrelated copy/rename endpoints are not dependencies', () => {
  const ops = [
    { op: 'copy', from: 'reasoning.summary', to: 'metadata.savedSummary' },
    { op: 'rename', from: 'metadata.requestedSummary', to: 'reasoning.summary' },
    { op: 'copy', from: 'chat_template_kwargs.other', to: 'reasoning.context' },
    set('reasoning.effort_extra'), set('model_version'), set('request.contents.0.text'),
    set('messages.#(role=="user").content'), set('metadata.escaped\\.key'), set('metadata.:123'),
    set('reasoning.summary.*'), set('generationConfig.temperature', '0.5'),
  ];
  const rule = set(responses.path);
  const snapshot = body(rule, ...ops);
  assert.deepEqual(inspectReasoningEffort(snapshot, responses), fixed('high', 0));
  assert.deepEqual(reasoningEffortPatch(snapshot, responses, change(responses, 'high', null)), { bodyOverrideOperations: ops });
  assert.equal(snapshot.bodyOverrideOperations.length, ops.length + 1);
});

test('ambiguous sjson paths are protected, including model and transfer aliases', () => {
  for (const op of [
    set('reaso\\ning.effort'), set('reasoning\\.effort'), set('reasoning.eff\\ort'), set(':reasoning.effort'),
    set('reasoning.:effort'), set('reasoning.eff*'), set('reasoning.?ffort'), set('reasoning.@keys'),
    set('reasoning|@this.effort'), set('reasoning..effort'), set('reasoning.#(effort=="low")'),
    set('*.effort'), set('..0.effort'), set('@this.reasoning.effort'), set('{e:reasoning.effort}.e'),
    set('reasoning.0.effort'), set('reasoning.-1'), set('generationConfig.thinkingConfig.1'),
    set('REASONING.summary'), set('generationconfig.temperature'), set('generationConfig.ThinkingConfig.includeThoughts'),
    set('Reasoning.Effort'), set('model'), set(':model'), set('mo\\del'), set('mo?el'), set('MODEL'),
    { op: 'copy', from: 'm*', to: 'metadata.originalModel' }, { op: 'rename', from: 'metadata.newModel', to: ':model' },
  ]) {
    const snapshot = body(op);
    assert.deepEqual(inspectReasoningEffort(snapshot, responses), { kind: 'custom' }, op.path ?? op.op);
    assert.equal(reasoningEffortPatch(snapshot, responses, change(responses, null, 'low')), null);
  }
});

test('old thinking controls, including a wrapped Gemini request, are protected across provider switches', () => {
  for (const path of [
    'request', 'request.model', 'request.generationConfig', 'request.generationConfig.thinkingConfig',
    `request.${gemini.path}`, 'request.generationConfig.thinkingConfig.thinkingBudget',
    'request.generation_config.thinking_config.thinking_level', 'request.generationConfig.thinking_config.thinkingBudget',
    'generationConfig.thinkingConfig.thinking_level', 'generationConfig.thinkingConfig.thinking_budget',
    'generation_config.thinking_config.thinking_budget', 'generationConfig.thinking_config',
    'thinking.type', 'thinking.budget_tokens', 'thinking.enabled', 'think', 'enable_thinking', 'thinking_enabled',
    'chat_template_kwargs', 'chat_template_kwargs.enable_thinking', 'chat_template_kwargs.thinking_budget',
    'reasoning.enabled', 'reasoning_enabled', 'reasoning_budget', 'thinking_budget', 'extra_body.google.thinking_config',
  ]) {
    const snapshot = body(set(path));
    for (const capability of [chat, responses, gemini, unknown]) {
      assert.deepEqual(inspectReasoningEffort(snapshot, capability), { kind: 'custom' }, path);
      assert.equal(reasoningEffortPatch(snapshot, capability, change(capability, null, 'low')), null);
    }
  }
  const oldGeminiSet = set(`request.${gemini.path}`, 'high');
  const switched = body(oldGeminiSet, set(responses.path));
  assert.deepEqual(inspectReasoningEffort(switched, responses), { kind: 'custom' });
  assert.equal(reasoningEffortPatch(switched, responses, change(responses, 'high', null)), null);
  for (const { capability, budget } of cases) {
    const saved = body({ op: 'delete', path: budget, condition: guardTag }, set(capability.path));
    for (const other of [chat, unknown]) assert.deepEqual(inspectReasoningEffort(saved, other), { kind: 'custom' });
  }
});

test('saved fixed provenance is independent of which levels can currently be selected', () => {
  for (const [capability, level] of [[responses, 'xhigh'], [gemini, 'MINIMAL']]) {
    const snapshot = body(set(capability.path, level));
    const noChoices = { ...capability, levels: [] };
    assert.deepEqual(inspectReasoningEffort(snapshot, noChoices), fixed(level, 0));
    assert.deepEqual(reasoningEffortPatch(snapshot, noChoices, change(noChoices, level, level)), {});
    assert.deepEqual(reasoningEffortPatch(snapshot, noChoices, change(noChoices, level, null)), { bodyOverrideOperations: [] });
    assert.equal(reasoningEffortPatch(snapshot, noChoices, change(noChoices, level, 'low')), null);
    assert.deepEqual(reasoningEffortPatch(snapshot, capability, change(capability, level, 'low')), {
      bodyOverrideOperations: [set(capability.path, 'low')],
    });
    assert.equal(reasoningEffortPatch(undefined, capability, change(capability, null, level)), null);
  }
  for (const value of ['HIGH', ' high ', 'extreme', '"high"', true, 20, null]) {
    assert.deepEqual(inspectReasoningEffort(body(set(responses.path, value)), responses), { kind: 'custom' });
  }
  for (const capability of [unknown, { path: 'metadata.effort', levels: ['high'] }]) {
    assert.deepEqual(inspectReasoningEffort(body(), capability), { kind: 'unsupported' });
    assert.equal(reasoningEffortPatch(body(), capability, change(capability, null, 'high')), null);
    assert.deepEqual(inspectReasoningEffort(body(set(responses.path)), capability), { kind: 'custom' });
  }
});

test('mapping precedes body overrides: detect mapping alone, keep it under a fixed rule, reveal it on removal', () => {
  const mapping = Object.freeze([Object.freeze({ from: 'high', to: 'medium' })]);
  const transformOptions = Object.freeze({ reasoningEffortMapping: mapping });
  const managedDelete = { op: 'delete', path: 'reasoning.max_tokens', condition: guardTag };
  const snapshot = Object.freeze({ ...body(managedDelete, set(responses.path)), transformOptions });
  const mappedOnly = { ...snapshot, bodyOverrideOperations: [] };
  assert.deepEqual(inspectReasoningEffort(mappedOnly, responses), { kind: 'custom' });
  assert.deepEqual(reasoningEffortPatch(mappedOnly, responses), {});
  assert.equal(reasoningEffortPatch(mappedOnly, responses, change(responses, null, 'low')), null);
  assert.deepEqual(inspectReasoningEffort(snapshot, responses), fixed('high', 1, true, true));
  const patch = reasoningEffortPatch(snapshot, responses, change(responses, 'high', null));
  assert.deepEqual(patch, { bodyOverrideOperations: [] });
  assert.deepEqual(inspectReasoningEffort({ ...snapshot, ...patch }, responses), { kind: 'custom' });
  assert.strictEqual(snapshot.transformOptions.reasoningEffortMapping, mapping);
});

test('save applies an intent to the latest snapshot or rejects stale/advanced changes', () => {
  const intent = change(responses, 'high', 'low');
  const guard = { op: 'delete', path: 'reasoning.max_tokens', condition: guardTag };
  const later = set('reasoning.summary', 'new');
  const head = { op: 'delete', path: 'metadata.obsolete' };
  const rule = set(responses.path);
  const tail = { op: 'array_append', path: 'tools', value: '[{"type":"example"}]' };
  const latest = body(head, guard, rule, later, tail);
  assert.deepEqual(reasoningEffortPatch(latest, responses, intent), {
    bodyOverrideOperations: [head, guard, set(responses.path, 'low'), later, tail],
  });
  for (const concurrent of [
    body(head, guard, set(responses.path, 'medium'), tail), body(head, tail),
    body(guard, rule, set(responses.path, '{{.ReasoningEffort}}')),
    body(guard, rule, { op: 'set_if_absent', path: responses.path, value: 'high' }),
    body({ op: 'delete', path: guard.path }, rule), body(guard, head, rule),
  ]) {
    assert.equal(reasoningEffortPatch(concurrent, responses, intent), null);
    assert.deepEqual(reasoningEffortPatch(concurrent, responses), {});
  }
  assert.equal(reasoningEffortPatch(latest, responses, change(responses, null, 'low')), null);
  assert.equal(reasoningEffortPatch(latest, responses, change(responses, 'medium', 'medium')), null);
  assert.equal(reasoningEffortPatch(latest, chat, intent), null);
  assert.equal(reasoningEffortPatch(latest, { ...responses, levels: ['high'] }, intent), null);

  const newIntent = change(responses, null, 'high');
  assert.equal(reasoningEffortPatch(latest, responses, newIntent), null);
  assert.deepEqual(reasoningEffortPatch(body(head, later, tail), responses, newIntent), {
    bodyOverrideOperations: [head, later, tail, guard, rule],
  });
  assert.equal(reasoningEffortPatch({ ...body(head, later, tail), transformOptions: { reasoningEffortMapping: [{ from: 'high', to: 'low' }] } }, responses, newIntent), null);
});

test('effective operations take precedence, even [], while raw-only meaningful or malformed legacy settings fail closed', () => {
  for (const overrideParameters of ['{"reasoning.effort":"high"}', '{"temperature":"0.5"}', '[{"op":"set"}]', 'null', 'false', '{bad json']) {
    const raw = Object.freeze({ overrideParameters });
    assert.equal(hasUnresolvedLegacyBody(raw), true);
    assert.deepEqual(inspectReasoningEffort(raw, responses), { kind: 'custom' });
    assert.deepEqual(reasoningEffortPatch(raw, responses), {});
    assert.equal(reasoningEffortPatch(raw, responses, change(responses, null, 'high')), null);
    const emptyEffective = { ...raw, ...body() };
    assert.equal(hasUnresolvedLegacyBody(emptyEffective), false);
    assert.deepEqual(inspectReasoningEffort(emptyEffective, responses), { kind: 'inherit' });
    assert.deepEqual(reasoningEffortPatch(emptyEffective, responses, change(responses, null, 'high')), {
      bodyOverrideOperations: [{ op: 'delete', path: 'reasoning.max_tokens', condition: guardTag }, set(responses.path)],
    });
    assert.equal(emptyEffective.overrideParameters, overrideParameters);
  }
  const effectiveFixed = Object.freeze({ overrideParameters: '{"temperature":"0.5"}', ...body(set(responses.path)) });
  assert.deepEqual(inspectReasoningEffort(effectiveFixed, responses), fixed('high', 0));
  const removed = reasoningEffortPatch(effectiveFixed, responses, change(responses, 'high', null));
  assert.deepEqual(removed, { bodyOverrideOperations: [] });
  assert.deepEqual(inspectReasoningEffort({ ...effectiveFixed, ...removed }, responses), { kind: 'inherit' });
  for (const overrideParameters of ['', '  ', '{}', ' [] ']) {
    const snapshot = { overrideParameters };
    assert.equal(hasUnresolvedLegacyBody(snapshot), false);
    assert.deepEqual(inspectReasoningEffort(snapshot, responses), { kind: 'inherit' });
  }
});

const opus = { path: 'output_config.effort', levels: ['low', 'medium', 'high', 'xhigh', 'max'] };
const adaptiveThinking = set('thinking', '{"type":"adaptive"}');
const adaptive = (previous, next) => ({ previous, next });

test('Messages: one literal adaptive thinking set is a switch next to the effort, in any position', () => {
  const max = set(opus.path, 'max');
  for (const [snapshot, effort] of [
    [body(max, adaptiveThinking), fixed('max', 0)], [body(adaptiveThinking, max), fixed('max', 1)],
    [body(adaptiveThinking), { kind: 'inherit' }],
    [body(set('metadata.note', 'x'), adaptiveThinking, set('output_config.format', '{"type":"json_schema"}')), { kind: 'inherit' }],
    [body({ ...adaptiveThinking, from: '', to: '', condition: '', match: null, index: null, splat: null }), { kind: 'inherit' }],
  ]) {
    const label = JSON.stringify(snapshot);
    assert.deepEqual(inspectReasoningEffort(snapshot, opus), effort, label);
    assert.deepEqual(inspectAdaptiveThinking(snapshot, opus), { kind: 'on' }, label);
  }
  for (const snapshot of [undefined, null, {}, body(), body(max), { overrideParameters: ' {} ' }]) {
    assert.deepEqual(inspectAdaptiveThinking(snapshot, opus), { kind: 'off' });
  }
});

test('other wires keep any thinking write custom and have no adaptive switch', () => {
  for (const capability of [chat, responses, gemini, unknown]) {
    for (const snapshot of [body(adaptiveThinking), body(set('metadata.note', 'x'), adaptiveThinking)]) {
      assert.deepEqual(inspectReasoningEffort(snapshot, capability), { kind: 'custom' });
      assert.deepEqual(inspectAdaptiveThinking(snapshot, capability), { kind: 'unsupported' });
      for (const intent of [adaptive(true, false), adaptive(false, true)]) {
        assert.equal(reasoningEffortPatch(snapshot, capability, undefined, intent), null);
      }
      assert.deepEqual(reasoningEffortPatch(snapshot, capability), {});
    }
    assert.deepEqual(inspectAdaptiveThinking(body(), capability), { kind: 'unsupported' });
    assert.equal(reasoningEffortPatch(body(), capability, undefined, adaptive(false, true)), null);
  }
});

test('Messages: any other thinking write, transfer, condition or a second copy protects both controls', () => {
  const max = set(opus.path, 'max');
  for (const ops of [
    [adaptiveThinking, adaptiveThinking], [adaptiveThinking, max, adaptiveThinking],
    [set('thinking', '{"type":"adaptive"}', { condition: 'true' })], [set('thinking', '{{.Thinking}}')],
    [set('thinking', '{"type": "adaptive"}')], [set('thinking', '{"type":"enabled","budget_tokens":1024}')],
    [set('thinking', { type: 'adaptive' })], [set('Thinking', '{"type":"adaptive"}')],
    [{ op: 'set_if_absent', path: 'thinking', value: '{"type":"adaptive"}' }],
    [{ op: 'delete', path: 'thinking' }], [adaptiveThinking, { op: 'delete', path: 'thinking.budget_tokens' }],
    [set('thinking.type', 'adaptive')], [adaptiveThinking, set('thinking.type', 'enabled')],
    [{ op: 'copy', from: 'thinking', to: 'metadata.thinking' }, adaptiveThinking],
    [{ op: 'rename', from: 'metadata.thinking', to: 'thinking' }],
    ...extraOperands.map((operand) => [{ ...adaptiveThinking, ...operand }]),
  ]) {
    for (const snapshot of [body(...ops), body(max, ...ops)]) {
      const label = JSON.stringify(snapshot);
      assert.deepEqual(inspectReasoningEffort(snapshot, opus), { kind: 'custom' }, label);
      assert.deepEqual(inspectAdaptiveThinking(snapshot, opus), { kind: 'custom' }, label);
      for (const intent of [adaptive(true, false), adaptive(false, true)]) {
        assert.equal(reasoningEffortPatch(snapshot, opus, undefined, intent), null, label);
      }
      assert.deepEqual(reasoningEffortPatch(snapshot, opus), {}, label);
    }
  }
  const legacy = Object.freeze({ overrideParameters: '{"thinking":{"type":"adaptive"}}' });
  assert.equal(hasUnresolvedLegacyBody(legacy), true);
  assert.deepEqual(inspectAdaptiveThinking(legacy, opus), { kind: 'custom' });
  assert.equal(reasoningEffortPatch(legacy, opus, undefined, adaptive(false, true)), null);
  // An effort mapping alone already makes the effort custom, so the switch is protected too.
  const transformOptions = { reasoningEffortMapping: [{ from: 'high', to: 'max' }] };
  assert.deepEqual(inspectAdaptiveThinking({ ...body(adaptiveThinking), transformOptions }, opus), { kind: 'custom' });
  assert.deepEqual(inspectAdaptiveThinking({ ...body(max, adaptiveThinking), transformOptions }, opus), { kind: 'on' });
});

test('Messages: the switch appends or removes only its own set, after any effort change on the latest rules', () => {
  const max = set(opus.path, 'max');
  const head = { op: 'delete', path: 'metadata.obsolete' };
  const tail = { op: 'array_append', path: 'tools', value: '[{"type":"example"}]' };
  for (const snapshot of [body(head, tail), body(head, max, tail)]) {
    const on = reasoningEffortPatch(snapshot, opus, undefined, adaptive(false, true));
    assert.deepEqual(on, { bodyOverrideOperations: [...snapshot.bodyOverrideOperations, adaptiveThinking] });
    for (const [i, op] of snapshot.bodyOverrideOperations.entries()) assert.strictEqual(on.bodyOverrideOperations[i], op);
    assert.deepEqual(inspectReasoningEffort(on, opus), inspectReasoningEffort(snapshot, opus));
    assert.deepEqual(inspectAdaptiveThinking(on, opus), { kind: 'on' });
    assert.deepEqual(reasoningEffortPatch(on, opus, undefined, adaptive(true, false)), { bodyOverrideOperations: snapshot.bodyOverrideOperations });
  }

  const saved = body(head, adaptiveThinking, max, tail);
  assert.deepEqual(reasoningEffortPatch(saved, opus, undefined, adaptive(true, false)), { bodyOverrideOperations: [head, max, tail] });
  assert.deepEqual(reasoningEffortPatch(saved, opus, change(opus, 'max', null)), { bodyOverrideOperations: [head, adaptiveThinking, tail] });
  assert.deepEqual(reasoningEffortPatch(saved, opus, change(opus, 'max', 'high')), {
    bodyOverrideOperations: [head, adaptiveThinking, set(opus.path, 'high'), tail],
  });
  // One save can change both. The effort goes first, so the switch must find its set again, not reuse an index.
  const later = body(head, max, tail, adaptiveThinking);
  assert.deepEqual(reasoningEffortPatch(later, opus, change(opus, 'max', null), adaptive(true, false)), { bodyOverrideOperations: [head, tail] });
  assert.deepEqual(reasoningEffortPatch(later, opus, change(opus, 'max', 'low'), adaptive(true, false)), {
    bodyOverrideOperations: [head, set(opus.path, 'low'), tail],
  });
  assert.deepEqual(reasoningEffortPatch(body(head), opus, change(opus, null, 'max'), adaptive(false, true)), {
    bodyOverrideOperations: [head, max, adaptiveThinking],
  });
  // Unchanged intents leave the rules exactly alone.
  assert.deepEqual(reasoningEffortPatch(saved, opus), {});
  assert.deepEqual(reasoningEffortPatch(saved, opus, change(opus, 'max', 'max'), adaptive(true, true)), {});
  assert.deepEqual(reasoningEffortPatch(body(head), opus, undefined, adaptive(false, false)), {});
});

test('Messages: a stale switch or effort intent aborts the whole save', () => {
  const max = set(opus.path, 'max');
  const on = body(max, adaptiveThinking);
  const off = body(max);
  assert.equal(reasoningEffortPatch(on, opus, undefined, adaptive(false, true)), null);
  assert.equal(reasoningEffortPatch(off, opus, undefined, adaptive(true, false)), null);
  assert.equal(reasoningEffortPatch(on, opus, undefined, adaptive(false, false)), null);
  // A still-valid effort change does not rescue a stale switch, nor the reverse.
  assert.equal(reasoningEffortPatch(on, opus, change(opus, 'max', 'high'), adaptive(false, true)), null);
  assert.equal(reasoningEffortPatch(off, opus, change(opus, 'max', null), adaptive(true, false)), null);
  assert.equal(reasoningEffortPatch(on, opus, change(opus, 'high', 'low'), adaptive(true, false)), null);
  assert.equal(reasoningEffortPatch(on, opus, change(opus, 'max', 'extreme'), adaptive(true, false)), null);
});
