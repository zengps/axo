import assert from 'node:assert/strict';
import test, { after, before } from 'node:test';
import { fileURLToPath } from 'node:url';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { createInstance } from 'i18next';
import { I18nextProvider } from 'react-i18next';
import { createServer } from 'vite';

let server, targetKey, buildTargetGroups, filterAndPartitionTargetGroups, reorderTargets, TargetPicker, targetLabel;

before(async () => {
  server = await createServer({
    configFile: false,
    root: fileURLToPath(new URL('../../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } },
    esbuild: { jsx: 'automatic' },
    optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, watch: null },
    appType: 'custom',
  });
  ({ targetKey } = await server.ssrLoadModule('/src/features/axo-monitor/data/monitor.ts'));
  ({ buildTargetGroups, filterAndPartitionTargetGroups, reorderTargets } = await server.ssrLoadModule(
    '/src/features/axo-monitor/lib/target-picker.ts'
  ));
  ({ TargetPicker } = await server.ssrLoadModule(
    '/src/features/axo-monitor/components/monitor-picker.tsx'
  ));
  ({ targetLabel } = await server.ssrLoadModule(
    '/src/features/axo-monitor/components/shared.tsx'
  ));
});

after(() => server?.close());

const cred = (id, enabled = true) => [{ id, label: 'Key 1', enabled }];

// Already in backend canonical natural family order.
const sampleChannels = [
  { id: 35, name: '1', type: 'codex', enabled: false, models: ['gpt-6.2-astra'], credentials: cred('c35', false) },
  { id: 5, name: 'Ag', type: 'openai_responses', enabled: true, models: ['gpt-6.2-astra', 'gpt-6.2-sol'], credentials: cred('c5') },
  { id: 6, name: 'Ag 2', type: 'openai_responses', enabled: true, models: ['gpt-6.2-astra', 'gpt-6.2-sol'], credentials: cred('c6') },
  { id: 80, name: 'Ag-ds', type: 'anthropic', enabled: false, models: ['deepseek-v4.1-flash'], credentials: cred('c80') },
  { id: 22, name: 'HappyCoding  ', type: 'deepseek_anthropic', enabled: true, models: ['deepseek-v4.1-flash'], credentials: cred('c22') },
  { id: 21, name: 'HappyCoding', type: 'zhipu_anthropic', enabled: true, models: ['glm-5.3-flash'], credentials: cred('c21') },
  { id: 12, name: '林夕-5.5', type: 'anthropic', enabled: false, models: ['claude-opus-5-5'], credentials: cred('c12') },
  { id: 34, name: '林夕-GPT', type: 'openai_responses', enabled: true, models: ['gpt-6.2-astra'], credentials: cred('c34') },
  { id: 99, name: 'EmptyChannel', type: 'openai', enabled: true, models: [], credentials: [] },
];

test('enabled-first partitions enabled and disabled channels while preserving canonical family order', () => {
  const groups = buildTargetGroups(sampleChannels);
  const result = filterAndPartitionTargetGroups({
    groups,
    selectedKeys: new Set(),
    query: '',
    statusFilter: 'all',
    onlySelected: false,
    sortMode: 'enabled-first',
  });

  assert.deepEqual(result.counts, { all: 9, enabled: 6, disabled: 3 });
  assert.deepEqual(
    result.sections.map((section) => [section.key, section.groups.map((item) => item.channel.id)]),
    [
      ['enabled', [5, 6, 22, 21, 34, 99]],
      ['disabled', [35, 80, 12]],
    ]
  );
});

test('name sort keeps backend family order intact and status filters keep honest search counts', () => {
  const groups = buildTargetGroups(sampleChannels);
  const byName = filterAndPartitionTargetGroups({
    groups,
    selectedKeys: new Set(),
    query: 'ag',
    statusFilter: 'all',
    onlySelected: false,
    sortMode: 'name',
  });
  assert.deepEqual(byName.counts, { all: 3, enabled: 2, disabled: 1 });
  assert.deepEqual(byName.sections.map((s) => s.key), ['all']);
  assert.deepEqual(byName.visibleGroups.map((g) => g.channel.id), [5, 6, 80]);

  const disabledOnly = filterAndPartitionTargetGroups({
    groups,
    selectedKeys: new Set(),
    query: 'ag',
    statusFilter: 'disabled',
    onlySelected: false,
    sortMode: 'enabled-first',
  });
  // Status counts stay scoped to the search query even when viewing disabled only.
  assert.deepEqual(disabledOnly.counts, { all: 3, enabled: 2, disabled: 1 });
  assert.deepEqual(disabledOnly.sections.map((s) => s.key), ['disabled']);
  assert.deepEqual(disabledOnly.visibleGroups.map((g) => g.channel.id), [80]);
});

test('selected-first uses pinned channel IDs so toggling checkboxes does not move a card mid-click', () => {
  const groups = buildTargetGroups(sampleChannels);
  const pinned = new Set([12, 34]);
  const selectedKey = targetKey({ channel_id: 12, model: 'claude-opus-5-5', credential_id: 'c12' });

  // Even after channel 34 is unchecked in selectedKeys, pinning keeps it stable in the top section.
  const result = filterAndPartitionTargetGroups({
    groups,
    selectedKeys: new Set([selectedKey]),
    query: '',
    statusFilter: 'all',
    onlySelected: false,
    sortMode: 'selected-first',
    pinnedChannelIDs: pinned,
  });

  assert.deepEqual(
    result.sections.map((section) => [section.key, section.groups.map((item) => item.channel.id)]),
    [
      ['selected', [12, 34]],
      ['enabled', [5, 6, 22, 21, 99]],
      ['disabled', [35, 80]],
    ]
  );

  // onlySelected narrows down to actually-selected targets and drops empty channels.
  const selectedOnly = filterAndPartitionTargetGroups({
    groups,
    selectedKeys: new Set([selectedKey]),
    query: '',
    statusFilter: 'all',
    onlySelected: true,
    sortMode: 'selected-first',
    pinnedChannelIDs: pinned,
  });
  assert.deepEqual(selectedOnly.visibleGroups.map((g) => g.channel.id), [12]);
  assert.deepEqual(selectedOnly.sections.map((s) => s.key), ['selected']);
});

test('TargetPicker renders sort, status filter, and card-grid layout cleanly in zh-CN without old master-detail split', async () => {
  const i18n = createInstance();
  await i18n.init({ lng: 'zh-CN', resources: { 'zh-CN': { translation: {} } } });
  const html = renderToStaticMarkup(
    createElement(
      I18nextProvider,
      { i18n },
      createElement(TargetPicker, {
        catalog: {
          channels: sampleChannels,
          timezone: 'Asia/Shanghai',
          default_question: 'Q',
          default_answer: 'A',
        },
        targets: [{ channel_id: 12, model: 'claude-opus-5-5', credential_id: 'c12' }],
        disabled: false,
        onChange: () => {},
      })
    )
  );
  assert.match(html, /data-monitor-target-grid="true"/);
  assert.match(html, /启用优先/);
  assert.match(html, /按名称/);
  assert.match(html, /已选优先/);
  assert.match(html, /已启用渠道/);
  assert.match(html, /已停用渠道/);
  assert.match(html, /deepseek-v4\.1-flash/);
  assert.match(html, /glm-5\.3-flash/);
  assert.doesNotMatch(html, /全选当前渠道/);
  // Drag-and-drop replaces up/down arrows, uses no grip/grab handle, hides all Key labels, and omits slash formatting.
  assert.match(html, /data-monitor-selected-list="true"/);
  assert.match(html, /data-monitor-target-row="true"/);
  assert.match(html, /渠道已停用/);
  assert.match(html, /凭据已停用/);
  const stoppedOption = html.match(/<label[^>]*>(?:(?!<\/label>)[\s\S])*?gpt-6\.2-astra<\/span>(?:(?!<\/label>)[\s\S])*?凭据已停用(?:(?!<\/label>)[\s\S])*?<\/label>/)?.[0];
  assert.match(stoppedOption ?? '', /role="checkbox"[^>]*\bdisabled=""/);
  assert.doesNotMatch(html, /上移目标|下移目标|Move target up|Move target down/);
  assert.doesNotMatch(html, /cursor-grab|GripVertical/);
  assert.doesNotMatch(html, /Key 1/);
  assert.doesNotMatch(html, /林夕-5\.5 \/ claude-opus-5-5/);
});

test('reorderTargets moves items cleanly while preserving credential_id and targetLabel omits key and slash', () => {
  const targets = [
    { channel_id: 5, model: 'gpt-6.2-astra', credential_id: 'c5' },
    { channel_id: 6, model: 'gpt-6.2-sol', credential_id: 'c6' },
    { channel_id: 12, model: 'claude-opus-5-5', credential_id: 'c12' },
  ];
  const movedDown = reorderTargets(targets, targetKey(targets[0]), targetKey(targets[2]));
  assert.deepEqual(movedDown.map((t) => t.channel_id), [6, 12, 5]);
  assert.deepEqual(movedDown.map((t) => t.credential_id), ['c6', 'c12', 'c5']);

  const movedUp = reorderTargets(movedDown, targetKey(movedDown[2]), targetKey(movedDown[0]));
  assert.deepEqual(movedUp.map((t) => t.channel_id), [5, 6, 12]);

  const unchanged = reorderTargets(targets, targetKey(targets[1]), targetKey(targets[1]));
  assert.deepEqual(unchanged, targets);

  const label = targetLabel(targets[2], {
    channels: sampleChannels,
    timezone: 'Asia/Shanghai',
    default_question: 'Q',
    default_answer: 'A',
  });
  assert.equal(label, '林夕-5.5 · claude-opus-5-5');

  const keySearch = filterAndPartitionTargetGroups({
    groups: buildTargetGroups(sampleChannels),
    selectedKeys: new Set(),
    query: 'Key 1',
    statusFilter: 'all',
    onlySelected: false,
    sortMode: 'enabled-first',
  });
  assert.equal(keySearch.visibleGroups.length, 0);
});
