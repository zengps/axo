import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import ts from 'typescript';

const { outputText } = ts.transpileModule(readFileSync(new URL('./channel-user-agent.ts', import.meta.url), 'utf8'), {
  compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2022 },
});
const { channelUserAgentLabel, channelUserAgentPatch, readChannelUserAgent } = await import(`data:text/javascript;base64,${Buffer.from(outputText).toString('base64')}`);

const ua = (value) => ({ op: 'set', path: 'User-Agent', value });

test('shows inherited, client and explicit gateway defaults without silently changing their modes', () => {
  assert.equal(readChannelUserAgent().mode, 'inherit');
  assert.equal(readChannelUserAgent({ passThroughUserAgent: null }).mode, 'inherit');
  assert.equal(readChannelUserAgent({ passThroughUserAgent: true }).mode, 'client');
  assert.deepEqual(readChannelUserAgent({ passThroughUserAgent: false }), { mode: 'gateway-default', value: 'axonhub/1.0', rules: [] });
});

test('only literal unconditional UA settings are treated as custom or explicitly suppressed', () => {
  assert.equal(readChannelUserAgent({ headerOverrideOperations: [ua('client/1.0')] }).mode, 'custom');
  assert.equal(readChannelUserAgent({ headerOverrideOperations: [ua('')] }).mode, 'removed');
  for (const rules of [
    [{ op: 'delete', path: 'USER-AGENT' }],
    [{ op: 'rename', from: 'user-agent', to: 'X-Original-UA' }],
    [ua('__AXONHUB_CLEAR__')],
    [ua('{{.RequestHeader}}')],
    [{ ...ua('client/1.0'), condition: 'HasHeader("X-UA")' }],
    [ua('client/1.0'), ua('client/2.0')],
    [{ op: 'copy', from: 'X-UA', to: 'User-Agent' }],
  ]) {
    assert.equal(readChannelUserAgent({ headerOverrideOperations: rules }).mode, 'rules');
  }
});

test('changing UA replaces only UA-changing rules and preserves unrelated headers and source-UA copies', () => {
  const retained = [
    { op: 'set', path: 'X-Keep', value: 'kept' },
    { op: 'delete', path: 'X-Remove' },
    { op: 'copy', from: 'User-Agent', to: 'X-Original-UA' },
    { op: 'rename', from: 'X-Old', to: 'X-New' },
  ];
  const settings = {
    passThroughUserAgent: false,
    headerOverrideOperations: [
      retained[0], ua('old'), retained[1],
      { op: 'delete', path: ' user-agent ' },
      { op: 'rename', from: 'USER-AGENT', to: 'X-UA' },
      retained[2],
      { op: 'rename', from: 'X-UA', to: 'User-Agent' },
      { op: 'copy', from: 'X-UA', to: 'User-Agent' },
      retained[3],
    ],
    axoEgress: { config: { persona: 'headers', profileID: 'keep' }, bindings: [{ credentialID: 'keep-key', accountID: 1 }] },
  };
  const before = structuredClone(settings);
  const patch = channelUserAgentPatch(settings, 'client', 'unused');
  assert.deepEqual(patch, { passThroughUserAgent: true, headerOverrideOperations: retained });
  assert.deepEqual(settings, before, 'snapshot must not be mutated');
  assert.deepEqual({ ...settings, ...patch }.axoEgress, before.axoEgress);
  assert.deepEqual(channelUserAgentPatch(settings, 'inherit', ''), { passThroughUserAgent: null, headerOverrideOperations: retained });
});

test('custom and no-UA options round-trip through explicit final set rules', () => {
  const existing = { headerOverrideOperations: [{ op: 'set', path: 'X-Keep', value: 'keep' }, ua('old')] };
  const custom = channelUserAgentPatch(existing, 'custom', ' custom/1.0 ');
  assert.equal(custom.passThroughUserAgent, false);
  assert.deepEqual(custom.headerOverrideOperations, [existing.headerOverrideOperations[0], ua('custom/1.0')]);
  assert.equal(readChannelUserAgent(custom).mode, 'custom');
  const suppressed = channelUserAgentPatch(existing, 'removed', 'ignored');
  assert.equal(suppressed.passThroughUserAgent, false);
  assert.deepEqual(suppressed.headerOverrideOperations, [existing.headerOverrideOperations[0], ua('')]);
  assert.equal(readChannelUserAgent(suppressed).mode, 'removed');
});

test('state labels keep each channel full UA distinct even when it shares an account', () => {
  const t = (key) => key;
  const longUA = `custom-client/1.0 ${'very-long-identifier'.repeat(40)}`;
  const account_id = 7;
  const any = { id: 1, name: 'Any', credentials: [{ account_id }], user_agent_source: 'custom', user_agent: longUA };
  const astra = { id: 2, name: 'any-astra', credentials: [{ account_id }], user_agent_source: 'custom', user_agent: 'astra/2.0' };
  assert.equal(channelUserAgentLabel(any, t), longUA);
  assert.equal(channelUserAgentLabel(astra, t), 'astra/2.0');
  assert.equal(channelUserAgentLabel({ user_agent_source: 'client', user_agent: 'ignored' }, t), 'axoEgress.agent.mode.client');
  assert.equal(channelUserAgentLabel({ user_agent_source: 'removed', user_agent: 'ignored' }, t), 'axoEgress.agent.mode.removed');
  assert.equal(channelUserAgentLabel({ user_agent_source: 'custom' }, t), 'axoEgress.agent.mode.rules');
  assert.equal(channelUserAgentLabel({ user_agent_source: 'profile' }, t), 'axoEgress.agent.templateControlled');
  assert.equal(channelUserAgentLabel({}, t), 'axoEgress.agent.default');
});
