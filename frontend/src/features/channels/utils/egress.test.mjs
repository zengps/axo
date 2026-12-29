import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { createInstance } from 'i18next';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { I18nextProvider } from 'react-i18next';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createServer } from 'vite';
import ts from 'typescript';

async function load(relativePath) {
  const source = readFileSync(join(import.meta.dirname, relativePath), 'utf8');
  const { outputText } = ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2022 } });
  return import(`data:text/javascript;base64,${Buffer.from(outputText).toString('base64')}`);
}

const { channelConfigFromGraphQL, channelConfigToGraphQL, channelEgressForSave, channelOverrideCounts, describeCredentialProxy, hasHeaderOperations } = await load('egress.ts');
const { mergeChannelSettingsForUpdate, mergeOverrideHeaders } = await load('merge.ts');

const zh = JSON.parse(readFileSync(join(import.meta.dirname, '../../../locales/zh-CN/axoEgress.json'), 'utf8'));

test('direct, including an environment bypass, is distinct from a missing exit', () => {
  const t = (id) => zh[id];
  for (const proxy_source of ['direct', 'environment']) {
    assert.deepEqual(describeCredentialProxy({ effective_proxy: 'direct', proxy_source }, t), { label: '直连' });
  }
  for (const effective_proxy of ['unconfigured', undefined, 'user:password@not-a-url']) {
    assert.deepEqual(describeCredentialProxy({ effective_proxy }, t), { label: '出口未配置' });
  }
});

test('an account exit identifies the proxy source and port without exposing authentication', () => {
  const route = describeCredentialProxy({ effective_proxy: 'http://user:secret@127.0.0.1:7897/?token=private', proxy_source: 'account' }, (id) => zh[id]);
  assert.deepEqual(route, { label: '127.0.0.1:7897', detail: '账号代理 · http://127.0.0.1:7897' });
});

const config = {
  persona: 'headers', profile_id: '', gate: 'any', auth: 'bearer', instructions: 'fold', isolation: 'standard',
  omp_history_compatibility: true, omp_tool_name_rewrite: false, header_template_id: 'template-1',
  gemini_tool_call_compatibility: false,
  native_turn_recovery: false,
};

test('Gemini compatibility defaults off and survives edit, duplicate, and unrelated settings changes', () => {
  assert.equal(channelConfigFromGraphQL().gemini_tool_call_compatibility, false);
  for (const enabled of [false, true]) {
    const selected = { ...config, gemini_tool_call_compatibility: enabled };
    const loaded = channelConfigFromGraphQL(channelConfigToGraphQL(selected));
    assert.deepEqual(loaded, selected);
    for (const isEdit of [false, true]) {
      const saved = channelEgressForSave(loaded, 0, false, isEdit);
      assert.equal(saved.config.geminiToolCallCompatibility, enabled);
      assert.deepEqual(channelConfigFromGraphQL(saved.config), selected);
      const merged = mergeChannelSettingsForUpdate({ axoEgress: saved }, { passThroughBody: true });
      assert.equal(merged.axoEgress.config.geminiToolCallCompatibility, enabled);
    }
  }
});

test('a pre-recovery GraphQL config stays off; an explicit choice survives copy, unrelated edits and disabling', () => {
  const { nativeTurnRecovery: _, ...legacy } = channelConfigToGraphQL(config);
  assert.equal(channelConfigFromGraphQL(legacy).native_turn_recovery, false);
  for (const enabled of [true, false]) {
    const selected = { ...config, native_turn_recovery: enabled };
    for (const isEdit of [true, false]) {
      const input = channelEgressForSave(selected, 0, false, isEdit);
      assert.equal(input.config.nativeTurnRecovery, enabled);
      const settings = mergeChannelSettingsForUpdate({ axoEgress: input }, { passThroughBody: true });
      assert.deepEqual(channelConfigFromGraphQL(settings.axoEgress.config), selected);
    }
  }
});


test('ordinary settings edits and egress edits preserve independent config and credential bindings', () => {
  const existing = {
    axoEgress: { config: channelConfigToGraphQL(config), bindings: [{ credentialID: 'key-a', accountID: 2 }, { credentialID: 'key-b', accountID: 3 }], defaultAccountID: 2 },
    bodyOverrideOperations: [{ op: 'set', path: 'max_tokens', value: '32000' }],
    headerOverrideOperations: [{ op: 'set', path: 'X-Business', value: 'original' }],
    providerQuota: { commandCode: { authCookie: 'saved-cookie' } },
    proxy: { type: 'url', url: 'http://localhost:7890' },
    axoExcludedRoutingGroups: ['any'],
  };
  const ordinary = mergeChannelSettingsForUpdate(existing, { passThroughBody: true });
  assert.deepEqual(ordinary.axoEgress, existing.axoEgress);
  assert.equal(Object.hasOwn(JSON.parse(JSON.stringify(ordinary)), 'axoExcludedRoutingGroups'), false);
  assert.deepEqual(mergeChannelSettingsForUpdate(existing, { axoExcludedRoutingGroups: [] }).axoExcludedRoutingGroups, []);
  const changed = channelEgressForSave({ ...config, omp_tool_name_rewrite: true }, 2, false, true);
  const saved = mergeChannelSettingsForUpdate(existing, { axoEgress: changed });
  assert.equal(Object.hasOwn(JSON.parse(JSON.stringify(changed)), 'bindings'), false);
  assert.deepEqual(saved.bodyOverrideOperations, existing.bodyOverrideOperations);
  assert.deepEqual(saved.headerOverrideOperations, existing.headerOverrideOperations);
  assert.deepEqual(saved.providerQuota, existing.providerQuota);
  assert.deepEqual(saved.proxy, existing.proxy);
  assert.equal(Object.hasOwn(JSON.parse(JSON.stringify(saved)), 'axoExcludedRoutingGroups'), false);
});


test('header template merging cannot change body operations or unrelated settings', () => {
  const existing = {
    headerOverrideOperations: [{ op: 'set', path: 'X-Business', value: 'keep' }, { op: 'set', path: 'User-Agent', value: 'old' }],
    bodyOverrideOperations: [{ op: 'set', path: 'temperature', value: '0.5' }],
    retryableStatusCodes: [418],
  };
  const template = { headerOverrideOperations: [{ op: 'set', path: 'user-agent', value: 'new' }], bodyOverrideOperations: [{ op: 'delete', path: 'temperature' }] };
  const merged = mergeChannelSettingsForUpdate(existing, {
    axoEgress: { config: channelConfigToGraphQL(config), bindings: [] },
    headerOverrideOperations: mergeOverrideHeaders(existing.headerOverrideOperations, template.headerOverrideOperations),
  });
  assert.deepEqual(merged.bodyOverrideOperations, existing.bodyOverrideOperations);
  assert.deepEqual(merged.retryableStatusCodes, [418]);
  assert.deepEqual(merged.headerOverrideOperations, [existing.headerOverrideOperations[0], template.headerOverrideOperations[0]]);
  assert.equal(hasHeaderOperations(template), true);
  assert.equal(hasHeaderOperations({ headerOverrideOperations: [], bodyOverrideOperations: template.bodyOverrideOperations }), false);
});

test('override counts prefer effective operations, including explicit empty arrays, over legacy data', () => {
  assert.deepEqual(channelOverrideCounts({ overrideHeaders: [{ key: 'UA', value: 'old' }], overrideParameters: '{"temperature":0.5}' }), { headerOverrideCount: 1, bodyOverrideCount: 1 });
  assert.deepEqual(channelOverrideCounts({ headerOverrideOperations: [], bodyOverrideOperations: [], overrideHeaders: [{ key: 'UA', value: 'old' }], overrideParameters: '{"temperature":0.5}' }), { headerOverrideCount: 0, bodyOverrideCount: 0 });
});

test('leaving header-only mode preserves the saved header and body snapshot', () => {
  const original = { headerOverrideOperations: [{ op: 'set', path: 'User-Agent', value: 'template-ua' }], bodyOverrideOperations: [{ op: 'set', path: 'temperature', value: '0.5' }] };
  const switched = mergeChannelSettingsForUpdate(original, { axoEgress: channelEgressForSave({ ...config, persona: 'none' }, 0, false, false) });
  assert.deepEqual(switched.headerOverrideOperations, original.headerOverrideOperations);
  assert.deepEqual(switched.bodyOverrideOperations, original.bodyOverrideOperations);
  assert.equal(switched.axoEgress.config.headerTemplateID, 'template-1');
});

test('only mutation input schemas retain an exact fixed-exit command; reading a channel cannot replay it', async (t) => {
  const server = await createServer({ configFile: false, root: fileURLToPath(new URL('../../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } },
    optimizeDeps: { noDiscovery: true, include: [] }, server: { middlewareMode: true, hmr: false, watch: null }, appType: 'custom' });
  t.after(() => server.close());
  const { createChannelInputSchema, updateChannelInputSchema, channelSchema } = await server.ssrLoadModule('/src/features/channels/data/schema.ts');
  const ref = 'socks5h://same-host.invalid:8801/';
  const strict = { ...config, persona: 'none', isolation: 'strict' };
  const input = { type: 'openai', name: 'Fixture', baseURL: 'https://upstream.invalid/v1', credentials: { apiKeys: ['fixture'] },
    supportedModels: ['m'], defaultTestModel: 'm', settings: { axoEgress: channelEgressForSave(strict, 0, false, false, ref) } };
  assert.equal(createChannelInputSchema.parse(input).settings.axoEgress.accountExitPresetURL, ref);
  assert.equal(updateChannelInputSchema.parse({ settings: input.settings }).settings.axoEgress.accountExitPresetURL, ref);
  const row = channelSchema.parse({ ...input, id: 'gid://axonhub/Channel/8', createdAt: '', updatedAt: '', status: 'disabled' });
  assert.equal(Object.hasOwn(row.settings.axoEgress, 'accountExitPresetURL'), false);
  assert.equal(Object.hasOwn(channelEgressForSave({ ...strict, isolation: 'standard' }, 0, false, false, ref), 'accountExitPresetURL'), false);
  assert.equal(Object.hasOwn(channelEgressForSave(strict, 9, true, true, ref), 'accountExitPresetURL'), false);
});

test('behavior badges keep IP and client fingerprint configuration independent in both locales', async () => {
  const server = await createServer({ configFile: false, root: fileURLToPath(new URL('../../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } }, esbuild: { jsx: 'automatic' },
    ssr: { noExternal: [/^@lobehub\//] },
    optimizeDeps: { noDiscovery: true, include: [] }, server: { middlewareMode: true, hmr: false, watch: null }, appType: 'custom' });
  try {
    const { BehaviorBadges } = await server.ssrLoadModule('/src/features/axo-egress/components/channel-behavior-badges.tsx');
    const { ChannelEgressFields } = await server.ssrLoadModule('/src/features/channels/components/channel-egress-fields.tsx');
    const combinations = [
      ['none', 'standard', false, false],
      ['headers', 'standard', false, false],
      ['none', 'strict', true, false],
      ['headers', 'strict', true, false],
      ['claude-code', 'standard', false, true],
      ['codex-cli', 'standard', false, true],
      ['claude-code', 'strict', true, true],
      ['codex-cli', 'strict', true, true],
    ];
    for (const lng of ['en', 'zh-CN']) {
      const translation = JSON.parse(readFileSync(new URL(`../../../locales/${lng}/axoEgress.json`, import.meta.url), 'utf8'));
      const i18n = createInstance();
      await i18n.init({ lng, keySeparator: false, resources: { [lng]: { translation } } });
      for (const [persona, isolation, ipOn, fingerprintOn] of combinations) {
        // A stored profile alone must not turn none/header-only modes into a full persona.
        const html = renderToStaticMarkup(createElement(I18nextProvider, { i18n }, createElement(BehaviorBadges, {
          config: { ...config, persona, isolation, profile_id: 'saved-profile' },
        })));
        const visible = (key) => html.split(`>${translation[key]}<`).length - 1;
        assert.equal(visible('axoEgress.isolationLabel.strict'), Number(ipOn));
        assert.equal(visible('axoEgress.isolationLabel.standard'), Number(!ipOn));
        assert.equal(visible('axoEgress.behavior.antiLink'), Number(fingerprintOn));
        assert.equal(visible('axoEgress.behavior.antiLinkOff'), Number(!fingerprintOn));
        assert.equal(visible(`axoEgress.mode.${persona}`), 1, 'preserve the concrete client shape alongside both states');
        assert.equal(visible('axoEgress.behavior.geminiToolsOff'), 1);
        assert.equal(visible('axoEgress.behavior.geminiToolsOn'), 0);
      }
      for (const supported of [false, true]) {
        for (const saved of [false, true]) {
          const summary = renderToStaticMarkup(createElement(I18nextProvider, { i18n }, createElement(BehaviorBadges, {
            config: { ...config, persona: 'none', isolation: 'standard', native_turn_recovery: saved }, nativeTurnRecoveryAvailable: supported,
          })));
          for (const active of [true, false]) {
            assert.equal(summary.includes(translation[`axoEgress.behavior.nativeTurnRecovery${active ? 'Configured' : 'Inactive'}`]), saved && active === supported);
          }
          const html = renderToStaticMarkup(createElement(QueryClientProvider, { client: new QueryClient() },
            createElement(I18nextProvider, { i18n }, createElement(ChannelEgressFields, {
              config: { ...config, persona: 'none', native_turn_recovery: saved }, nativeTurnRecoverySupported: supported,
              nativeGeminiPrimary: false, profiles: [], onChange: () => {}, onTemplateSelect: () => {},
            }))));
          const control = html.match(/<button[^>]*data-testid="channel-egress-native-turn-recovery"[^>]*>/)?.[0];
          assert.ok(control, 'the channel switch remains discoverable');
          assert.equal(/\sdisabled(?:=|\s|>)/.test(control), !supported && !saved);
          const id = control.match(/\sid="([^"]+)"/)[1], hint = control.match(/aria-describedby="([^"]+)"/)[1];
          assert.ok(html.includes(`for="${id}"`) && html.includes(`>${translation['axoEgress.channel.nativeTurnRecovery']}<`));
          assert.ok(html.includes(`id="${hint}"`) && html.includes(translation[`axoEgress.channel.nativeTurnRecovery${supported ? 'Hint' : 'Inactive'}`]));
          assert.ok(control.includes(`aria-checked="${saved}"`));
        }
      }
      for (const enabled of [false, true]) {
        const selected = { ...config, persona: 'none', gemini_tool_call_compatibility: enabled };
        const badges = renderToStaticMarkup(createElement(I18nextProvider, { i18n }, createElement(BehaviorBadges, { config: selected })));
        assert.ok(badges.includes(translation[`axoEgress.behavior.geminiTools${enabled ? 'On' : 'Off'}`]));
        for (const nativeGeminiPrimary of [false, true]) {
          const html = renderToStaticMarkup(createElement(QueryClientProvider, { client: new QueryClient() },
            createElement(I18nextProvider, { i18n }, createElement(ChannelEgressFields, {
              config: selected, nativeGeminiPrimary, profiles: [], onChange: () => {}, onTemplateSelect: () => {},
            }))));
          const control = html.match(/<button[^>]*data-testid="channel-egress-gemini-tools"[^>]*>/)?.[0];
          assert.ok(control, 'channel-local switch is rendered');
          assert.ok(control.includes(`aria-checked="${enabled}"`));
          assert.ok(!/\sdisabled(?:=|\s|>)/.test(control), 'another protocol must not silently clear or lock the saved choice');
          assert.equal(html.includes('data-testid="channel-egress-gemini-tools-inactive"'), !nativeGeminiPrimary);
          assert.ok(html.includes(translation['axoEgress.channel.geminiTools']));
        }
      }
    }
  } finally { await server.close(); }
});

