import { createServer } from 'vite';
import { createElement } from 'react';
import { createInstance } from 'i18next';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { renderToStaticMarkup } from 'react-dom/server';
import { I18nextProvider } from 'react-i18next';

// Load the actual group card and switches without a browser or upstream requests.
test('group members stay visible without row disclosures and have accessible participation switches', async () => {
  const server = await createServer({
    configFile: false,
    root: fileURLToPath(new URL('../../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } },
    esbuild: { jsx: 'automatic' },
    optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, watch: null },
    appType: 'custom',
  });
  try {
    const { GroupCard } = await server.ssrLoadModule('/src/features/axo-groups/components/group-card.tsx');
    const i18n = createInstance();
    await i18n.init({
      lng: 'en',
      fallbackLng: 'en',
      keySeparator: false,
      initImmediate: false,
      resources: {
        en: { translation: JSON.parse(readFileSync(new URL('../../../locales/en/groups.json', import.meta.url), 'utf8')) },
        'zh-CN': { translation: JSON.parse(readFileSync(new URL('../../../locales/zh-CN/groups.json', import.meta.url), 'utf8')) },
      },
    });
    const member = {
      channel_id: 1,
      channel_name: 'Legacy default member',
      status: 'enabled',
      enabled: true,
      actual_models: ['upstream-model'],
      sources: ['mapping'],
      ordering_weight: 10,
      association_priority: null,
      configured_order: 0,
    };
    const group = {
      name: 'group-a',
      kinds: ['mapping'],
      channel_count: 3,
      enabled_count: 2,
      members: [
        member,
        { ...member, channel_id: 2, channel_name: 'Excluded member', configured_order: 1, participation_enabled: false },
        { ...member, channel_id: 3, channel_name: 'Disabled channel', configured_order: 2, enabled: false },
      ],
    };
    const props = {
      group,
      previewLoading: false,
      tab: 'candidates',
      canManageParticipation: true,
      pendingChannelIds: new Set(),
      participationErrors: new Map(),
      onRetryPreview: () => {
        throw new Error('Rendering must not request a preview');
      },
      onTabChange: () => {
        throw new Error('Rendering must not change tabs');
      },
      onParticipationChange: () => {
        throw new Error('Rendering must not change participation');
      },
    };
    const render = (overrides = {}) =>
      renderToStaticMarkup(createElement(I18nextProvider, { i18n }, createElement(GroupCard, { ...props, ...overrides })));
    const html = render();
    const switches = html.match(/<button\b[^>]*role="switch"[^>]*>/g);
    assert.equal(switches.length, 3);
    assert.ok(switches.every((control) => !/\sdisabled=""/.test(control)));
    assert.match(switches[0], /aria-checked="true"/);
    assert.match(switches[0], /aria-label="Legacy default member, position 1, participates in group group-a"/);
    assert.match(switches[0], /aria-describedby="[^"]+"/);
    assert.match(switches[1], /aria-checked="false"/);
    assert.match(switches[2], /aria-checked="true"/);
    assert.match(html, /data-channel-id="2"[^>]*data-participation-enabled="false"/);
    assert.match(html, />Legacy default member<\/span>/);
    assert.match(html, />upstream-model<\/span>/);
    assert.match(html, />configured only<\/span>/);
    assert.match(html, />Excluded member<\/span>/);
    assert.match(html, />Excluded here<\/span>/);
    assert.match(html, />Channel disabled<\/span>/);
    assert.match(html, /Base position 1 · Configured weight 10/);
    assert.doesNotMatch(html, /non-candidate member|No eligible candidates|Preferred candidates now/);
    assert.doesNotMatch(html, /New session candidates|Not selected|\/v1\/messages · Non-streaming/);
    assert.doesNotMatch(html, /<(?:details|summary)\b|\baria-expanded=|\brole="button"/);
    for (const control of html.match(/<button\b[^>]*>/g)) {
      assert.match(control, /\brole="(?:tab|switch)"/);
    }
    assert.doesNotMatch(html, /#\d+|#ID|data-column="weight"/);
    assert.equal((html.match(/data-testid="axo-group-recent-health-unknown"/g) ?? []).length, 3);
    assert.doesNotMatch(html, /data-testid="axo-group-health-strip"/);
    const headers = html.match(/data-testid="axo-group-member-header"[^>]*>(.*?)<\/div>/gs);
    assert.ok(headers.length > 0);
    for (const header of headers) {
      assert.deepEqual(
        [...header.matchAll(/<span data-column="([^"]+)"[^>]*>([^<]*)<\/span>/g)].map((match) => [match[1], match[2]]),
        [
          ['channel', 'Channel'],
          ['recent-health', 'Recent success'],
          ['timing', 'Timing'],
          ['participation', 'In group'],
        ]
      );
    }
    assert.doesNotMatch(html, /data-testid="axo-group-member-position"/);

    const pending = render({ pendingChannelIds: new Set([1]) });
    const pendingSwitches = pending.match(/<button\b[^>]*role="switch"[^>]*>/g);
    assert.match(pendingSwitches[0], /\sdisabled=""/);
    assert.ok(
      pendingSwitches.slice(1).every((control) => !/\sdisabled=""/.test(control)),
      'one slow write must not lock unrelated rows'
    );
    assert.match(pendingSwitches[0], /aria-busy="true"/);
    assert.match(pending, /role="status"[^>]*>Saving participation/);

    const failed = render({ participationErrors: new Map([[2, 'HTTP 403']]) });
    assert.match(failed, /role="alert"/);
    assert.match(failed, /Could not confirm the change: HTTP 403/);
    assert.match(failed.match(/<button\b[^>]*role="switch"[^>]*>/g)[1], /aria-invalid="true"/);

    const readOnly = render({ canManageParticipation: false });
    assert.ok(readOnly.match(/<button\b[^>]*role="switch"[^>]*>/g).every((control) => /\sdisabled=""/.test(control)));
    assert.match(readOnly, /Only the gateway owner can change participation/);

    const runtime = {
      ...member,
      eligible: true,
      rank_min: 1,
      rank_max: 9,
      score: 1,
      score_max: 1,
      score_parts: [],
      request_count: 0,
      consecutive_failures: 0,
      last_failure_at: null,
      sticky_source: null,
      health: 'healthy',
      deferred: false,
      top_k_status: 'within',
      notes: [],
    };
    const partialPreview = render({
      preview: {
        captured_at: '2026-11-25T00:00:00Z',
        inbound_model: 'group-a',
        mapped_model: null,
        api_path: 'anthropic_messages',
        effective_policy: { strategy: 'adaptive', sticky: 'disabled' },
        ranking_kind: 'contextual',
        unresolved_conditions: [],
        top_k: 1,
        members: [runtime, { ...runtime, channel_id: 9, channel_name: 'Context-only member' }],
      },
    });
    assert.deepEqual(
      [...partialPreview.matchAll(/data-testid="axo-group-member" data-channel-id="(\d+)"/g)].map((match) => match[1]),
      ['1', '9', '2', '3']
    );
    assert.match(partialPreview, /Excluded member/);
    assert.match(partialPreview, /Disabled channel/);
    const contextSwitch = partialPreview
      .match(/<button\b[^>]*role="switch"[^>]*>/g)
      .find((control) => control.includes('Context-only member'));
    assert.match(contextSwitch, /\sdisabled=""/);

    const stalePreview = render({
      preview: {
        captured_at: '2026-11-25T00:00:00Z',
        inbound_model: 'group-a',
        mapped_model: null,
        api_path: 'anthropic_messages',
        effective_policy: { strategy: 'adaptive', sticky: 'disabled' },
        ranking_kind: 'contextual',
        unresolved_conditions: [],
        top_k: 1,
        members: [{ ...runtime, channel_id: 2, channel_name: 'Excluded member', participation_enabled: true }],
      },
    });
    const excludedSwitch = stalePreview.match(/<button\b[^>]*role="switch"[^>]*>/g).find((control) => control.includes('Excluded member'));
    assert.match(excludedSwitch, /aria-checked="false"/);
    assert.match(stalePreview, /No eligible candidates/);

    const previewWith = (members) => ({
      captured_at: '2026-11-25T00:00:00Z',
      inbound_model: 'group-a',
      mapped_model: null,
      api_path: 'anthropic_messages',
      effective_policy: { strategy: 'failover', sticky: 'disabled' },
      ranking_kind: 'contextual',
      unresolved_conditions: [],
      top_k: null,
      members,
    });
    const limited = render({ preview: previewWith([{ ...runtime, health: 'hard-unavailable', deferred: true }]) });
    assert.match(limited, /Limited or unavailable/);
    assert.match(limited, /No eligible candidates/);
    assert.doesNotMatch(limited, /data-slot="badge"[^>]*>Legacy default member</);
    const recovering = render({ preview: previewWith([{ ...runtime, health: 'group-recovering', deferred: true }]) });
    assert.doesNotMatch(recovering, /No eligible candidates/);
    assert.match(recovering, /data-slot="badge"[^>]*>Legacy default member</);

    // The same channel belongs to both groups, but its participation can differ.
    const mapped = render({
      preview: { ...previewWith([{ ...runtime, channel_id: 2, participation_enabled: true }]), mapped_model: 'group-b' },
    });
    assert.match(mapped, /These candidates belong to group-b/);
    const mappedSwitches = mapped.match(/<button\b[^>]*role="switch"[^>]*>/g);
    assert.equal(mappedSwitches.length, 1, 'do not append unrelated group-a rows');
    assert.match(mappedSwitches[0], /aria-checked="true"/);
    assert.match(mappedSwitches[0], /participates in group group-b/);
    assert.match(mappedSwitches[0], /\sdisabled=""/, 'a mapped preview must not edit the selected group');
    assert.doesNotMatch(mapped, /No eligible candidates/);

    const samplePreview = previewWith([
      {
        ...runtime,
        score_parts: [
          { id: 'group-failover', value: 2, detail: 'conditional debt; lower ranks first before weight and headroom' },
          { id: 'group-speed', value: -6 },
        ],
        notes: ['Member-only diagnostic note'],
        recent_health: { results: ['failure', 'success', 'canceled', 'success'], avg_response_ms: 1250, avg_first_token_ms: 0 },
      },
      {
        ...runtime,
        channel_id: 3,
        channel_name: 'Disabled channel',
        enabled: false,
        recent_health: { results: [], avg_response_ms: null, avg_first_token_ms: null },
      },
    ]);
    const sample = render({
      preview: {
        ...samplePreview,
        unresolved_conditions: ['API key omitted: key model mapping, access and profile restrictions are unknown'],
      },
      toolbar: createElement('p', null, 'Selected session preview context'),
      recentRequests: [{ executions: [{ channel_id: 2, channel_name: 'Previous actual channel', execution_id: 1 }] }],
    });
    assert.match(sample, /Selected session preview context/);
    assert.equal((sample.match(/<details\b/g) ?? []).length, 1);
    assert.match(sample, /<summary\b[^>]*>[^]*?View notes[^]*?<\/summary>/);
    assert.match(sample, /API key omitted: key model mapping, access and profile restrictions are unknown/);
    assert.match(sample, /Previous actual channel · not a current candidate/);
    assert.match(sample, />Within range<\/span>/);
    assert.match(sample, /Live rank 1–9 · Penalty 2 · Speed −6/);
    assert.match(sample, /Recent speed costs 6 weight points/);
    assert.match(sample, /Configured weight 10; group penalty 2/);
    assert.match(sample, /Lower penalties go first within a pool of impaired candidates/);
    assert.match(sample, /same channel and upstream model restores one level/);
    assert.equal((sample.match(/data-testid="axo-group-live-rank"/g) ?? []).length, 1, 'do not invent ranks for unavailable rows');
    const recovered = render({
      preview: previewWith([
        {
          ...runtime,
          rank_min: 1,
          rank_max: 1,
          score_parts: [
            { id: 'group-failover', value: 0 },
            { id: 'group-speed', value: 0 },
          ],
        },
      ]),
    });
    assert.match(recovered, /Live rank 1<\/span>/);
    assert.doesNotMatch(recovered, /Penalty 2/);
    assert.doesNotMatch(recovered, /Speed −0/);
    assert.match(recovered, /Recent speed costs 0 weight points/);

    // Index payload order is authoritative even when the highest weight is
    // excluded, a lower-weight association is in an earlier priority tier,
    // two rows tie, or a zero/unknown weight must not be invented.
    const baseMembers = [
      { id: 8, weight: 0, priority: -1, enabled: false },
      { id: 7, weight: 99, off: true },
      { id: 1, weight: 50 },
      { id: 4, weight: 50 },
      { id: 3, weight: null },
    ].map(({ id, weight, priority = null, enabled = true, off = false }, i) => ({
      ...member,
      channel_id: id,
      channel_name: `Base member ${id}`,
      configured_order: i + 1,
      ordering_weight: weight,
      association_priority: priority,
      enabled,
      participation_enabled: !off,
    }));
    const fallbackGroup = { ...group, members: baseMembers, channel_count: 5, enabled_count: 4 };
    const temporary = Object.assign(new Error('history database busy'), { status: 503 });
    for (const state of [{ previewLoading: true }, { preview: { ...samplePreview, mapped_model: 'other' }, previewError: temporary }]) {
      const base = render({ group: fallbackGroup, referencePolicy: { strategy: 'failover', sticky: 'disabled' }, ...state });
      assert.deepEqual(
        [...base.matchAll(/data-testid="axo-group-member" data-channel-id="(\d+)"/g)].map((match) => Number(match[1])),
        [8, 7, 1, 4, 3]
      );
      assert.match(base, /Base position 1 · Configured weight 0/);
      assert.match(base, /Base position 2 · Configured weight 99/);
      assert.match(base, /Base position 5 · Configured weight —/);
      assert.match(base, /Channel disabled/);
      assert.match(base, /Excluded here/);
      assert.match(base, /System default strategy: failover/);
      assert.match(base, /Configured members/);
      assert.doesNotMatch(
        base,
        /role="alert"|Preferred candidates now|Live rank [\d]|Penalty 2|Speed −6|data-sample-count|These candidates belong to|Within range|No eligible candidates/
      );
      if (state.previewError) {
        assert.match(base, /Retrying automatically/);
        assert.match(base, /HTTP 503: history database busy/);
        assert.match(base, />Retry<\/button>/);
      }
    }
    const allOff = render({ group: { ...group, members: baseMembers.slice(0, 2) }, previewLoading: true });
    assert.match(allOff, /No channel in this group is both enabled and participating/);
    assert.doesNotMatch(allOff, /Live rank |Within range|Preferred candidates now/);
    assert.match(render({ group: { ...group, members: [] } }), /This group has no configured members/);
    const badInput = render({ preview: samplePreview, previewError: Object.assign(new Error('unknown api_path'), { status: 400 }) });
    assert.match(badInput, /role="alert"/);
    assert.match(badInput, /HTTP 400: unknown api_path/);
    assert.doesNotMatch(badInput, /Retrying automatically|data-testid="axo-group-live-rank"/);
    const noHistory = render({ preview: { ...samplePreview, recent_health_unavailable: true } });
    assert.match(noHistory, /Live rank 1–9 · Penalty 2/);
    assert.match(noHistory, /timings are temporarily unavailable/);
    assert.doesNotMatch(noHistory, /data-sample-count|data-testid="axo-group-base-order"|>No samples</);
    assert.doesNotMatch(recovered, /Base position|timings are temporarily unavailable/);
    assert.doesNotMatch(sample, /\baria-expanded=|Failover debt|conditional debt|Member-only diagnostic note/);
    const healthControls = sample.match(/<div\b[^>]*data-testid="axo-group-recent-health"[^>]*>/g);
    assert.equal(healthControls.length, 3);
    assert.ok(healthControls.every((control) => /role="group"/.test(control) && /tabindex="0"/.test(control)));
    assert.ok(healthControls.every((control) => !/\bhidden\b/.test(control)));
    assert.match(healthControls[0], /data-sample-count="4"/);
    assert.match(healthControls[0], /Raw API success: 67% \(2\/3\); 1 failures\. 1 canceled attempts are excluded\./);
    for (const fact of ['48 API requests', '24 hours', 'across groups', 'same channel and upstream model', '0.25']) {
      assert.ok(healthControls[0].includes(fact));
    }
    const timingControls = sample.match(/<div\b[^>]*data-column="timing"[^>]*>/g);
    assert.equal(timingControls.length, healthControls.length);
    assert.doesNotMatch(healthControls[0], /Mean response|Mean time to first token/);
    assert.match(timingControls[0], /Mean response: 1\.25 s.*successful attempts with a recorded total duration/);
    assert.match(timingControls[0], /Mean time to first token: 0\.00 s.*successful streaming attempts with a recorded first-token time/);
    assert.match(sample, /data-metric="success"[^>]*>67%<\/span>/);
    assert.match(sample, /data-metric="response"[^>]*><span[^>]*>Avg time<\/span> 1\.25 s<\/div>/);
    assert.match(sample, /data-metric="first-token"[^>]*><span[^>]*>TTFT<\/span> 0\.00 s<\/div>/);
    const bars = (html) => [...html.matchAll(/data-result="(success|failure|mixed|canceled)"/g)].map((match) => match[1]);
    assert.deepEqual(bars(sample), ['mixed', 'success']);
    assert.match(sample, /data-result="mixed"[^>]*bg-orange-500/);
    assert.match(sample, /role="img" aria-label="Oldest to newest: Failed → Succeeded → Canceled → Succeeded"/);
    assert.equal((sample.match(/data-testid="axo-group-recent-health-empty"/g) ?? []).length, 1);
    assert.equal((sample.match(/data-testid="axo-group-recent-health-unknown"/g) ?? []).length, 1);
    assert.match(sample, /No API execution records; success rate and timing are unknown/);
    assert.doesNotMatch(sample, /#\d+|#ID|data-column="weight"/);
    assert.deepEqual(
      [...sample.matchAll(/data-testid="axo-group-member" data-channel-id="(\d+)"/g)].map((match) => match[1]),
      ['1', '3', '2']
    );

    const single = { ...group, members: [member], channel_count: 1, enabled_count: 1 };
    const withChecks = (results, checks, weighted_rate) =>
      render({
        group: single,
        preview: previewWith([
          {
            ...runtime,
            recent_health: { results, check_successes: checks, weighted_rate, avg_response_ms: null, avg_first_token_ms: null },
          },
        ]),
      });
    const mixed = withChecks(['failure', 'success', 'canceled', 'success'], 2, 2.5 / 3.5);
    assert.match(mixed, /Raw API success: 67% \(2\/3\).*Recent weighted rate: 71%/);
    assert.match(mixed, /data-metric="success"[^>]*>71%<\/span>/);
    assert.deepEqual(bars(withChecks(['failure', 'failure', 'success', 'success', 'failure', 'success', 'success'], 0)), [
      'failure',
      'success',
      'mixed',
      'success',
    ]);
    assert.match(withChecks(['success', 'failure'], 0, 0.001), /data-metric="success"[^>]*>&lt;1%/);
    assert.match(withChecks([], 1), /Checks passed: 1/);
    assert.doesNotMatch(withChecks([], 1), /data-metric="success"|data-result=/);
    assert.match(withChecks(['canceled'], 1), /No decided API attempts for a combined rate/);
    const canceledOnly = render({
      group: single,
      preview: previewWith([{ ...runtime, recent_health: { results: ['canceled'], avg_response_ms: null, avg_first_token_ms: null } }]),
    });
    assert.match(canceledOnly, /data-metric="success"[^>]*>—<\/span>/);
    assert.match(canceledOnly, /data-metric="response"[^>]*><span[^>]*>Avg time<\/span> —<\/div>/);
    assert.match(canceledOnly, /data-metric="first-token"[^>]*><span[^>]*>TTFT<\/span> —<\/div>/);
    assert.match(canceledOnly, /Raw API success: — \(0\/0\); 0 failures\. 1 canceled attempts are excluded\./);
    assert.match(canceledOnly, /data-result="canceled"/);
    assert.doesNotMatch(canceledOnly, /data-testid="axo-group-recent-health-empty"/);

    const failedOnly = render({
      group: single,
      preview: previewWith([{ ...runtime, recent_health: { results: ['failure'], avg_response_ms: null, avg_first_token_ms: null } }]),
    });
    assert.match(failedOnly, /data-metric="success"[^>]*>0%<\/span>/);
    assert.match(failedOnly, /data-result="failure"/);
    const zeroResponse = render({
      group: single,
      preview: previewWith([{ ...runtime, recent_health: { results: ['success'], avg_response_ms: 0, avg_first_token_ms: null } }]),
    });
    assert.match(zeroResponse, /data-metric="response"[^>]*><span[^>]*>Avg time<\/span> 0\.00 s<\/div>/);
    assert.match(zeroResponse, /data-metric="first-token"[^>]*><span[^>]*>TTFT<\/span> —<\/div>/);
    const fullWindowResults = Array.from({ length: 24 }, (_, index) => (index === 0 ? 'failure' : index === 23 ? 'canceled' : 'success'));
    const fullWindow = render({
      group: single,
      preview: previewWith([{ ...runtime, recent_health: { results: fullWindowResults, avg_response_ms: 2000, avg_first_token_ms: 500 } }]),
    });
    assert.match(fullWindow, /data-sample-count="24"/);
    assert.deepEqual(bars(fullWindow), ['mixed', ...Array(11).fill('success')]);
    assert.match(fullWindow, /data-metric="success"[^>]*>96%<\/span>/);

    const sameNames = render({ group: { ...group, members: [member, { ...member, channel_id: 9 }] } });
    const duplicateLabels = sameNames
      .match(/<button\b[^>]*role="switch"[^>]*>/g)
      .map((control) => control.match(/aria-label="([^"]+)"/)[1]);
    assert.equal(new Set(duplicateLabels).size, 2);
    assert.match(duplicateLabels[0], /position 1/);
    assert.match(duplicateLabels[1], /position 2/);
    const unknownNames = render({
      group: { ...single, members: [{ ...member, channel_name: '' }] },
      recentRequests: [{ executions: [{ channel_id: 99, channel_name: '', execution_id: 1 }] }],
    });
    assert.match(unknownNames, /aria-label="Unnamed channel, position 1, participates in group group-a"/);
    assert.match(unknownNames, /Unnamed channel/);
    assert.doesNotMatch(unknownNames, /#\d+/);

    const recent = render({ tab: 'recent', recent: createElement('p', null, 'Recorded call attempts') });
    assert.match(recent, /<button\b(?=[^>]*\brole="tab")(?=[^>]*\baria-selected="true")[^>]*>Recent actual calls<\/button>/);
    assert.match(recent, /Recorded call attempts/);
    assert.doesNotMatch(recent, /\brole="switch"/);

    await i18n.changeLanguage('zh-CN');
    const zhBase = render({ group: fallbackGroup, previewError: temporary, referencePolicy: 'failover' });
    assert.match(zhBase, /基础顺序 1 · 手设权重 0/);
    assert.match(zhBase, /本次指定的预览策略：故障转移/);
    assert.match(zhBase, /这不是实际顺位/);
    assert.doesNotMatch(zhBase, /axoGroups\.|实时顺位 \d|退让 \d/);
    const zh = render({ preview: samplePreview });
    assert.match(zh, /<span data-column="recent-health">近期成功率<\/span><span data-column="timing">耗时<\/span>/);
    assert.match(zh, /实时顺位 1–9 · 退让 2 级 · 速度 −6/);
    assert.match(zh, /同渠道、同模型在其他组成功一次，本组恢复 1 级/);
    const climbing = render({
      preview: previewWith([
        {
          ...runtime,
          rank_min: 8,
          rank_max: 8,
          health: 'group-recovering',
          deferred: true,
          score_parts: [{ id: 'group-failover', value: 0 }],
        },
      ]),
    });
    assert.match(climbing, />恢复中<\/span>/);
    assert.match(climbing, /实时顺位 8<\/span>/);
    // The server, not the configured weight column, determines live order.
    const rowAt = (id, weight, rank, debt) => ({
      ...runtime,
      channel_id: id,
      ordering_weight: weight,
      rank_min: rank,
      rank_max: rank,
      score_parts: [{ id: 'group-failover', value: debt }],
    });
    const order = (rows) =>
      [...render({ preview: previewWith(rows) }).matchAll(/data-testid="axo-group-member" data-channel-id="(\d+)"/g)].map((m) => m[1]);
    assert.deepEqual(order([rowAt(9, 53, 1, 2), rowAt(1, 95, 2, 2)]), ['9', '1', '2', '3']);
    assert.deepEqual(order([rowAt(1, 95, 1, 1), rowAt(9, 53, 2, 2)]), ['1', '9', '2', '3']);
    assert.match(zh, /近期速度扣 6 个权重点/);
    assert.match(zh, /API 原始成功率 67%（2\/3）/);
    assert.match(zh, /取消不计成败/);
    assert.match(zh, /平均响应耗时：1\.25 秒/);
    assert.match(zh, /平均首 Token 耗时：0\.00 秒/);
    assert.match(zh, /从旧到新：失败 → 成功 → 已取消 → 成功/);
    assert.doesNotMatch(zh, /axoGroups\.health\./);
  } finally {
    await server.close();
  }
});
