export const timestamp = Date.parse('2026-12-04T04:30:15.000Z');
export const model = 'fixture-model';
export const channelID = 'Channel/7001';
export const reason = '此探针不适用于当前客户端；内部  空格保留。';
export const noticeError = `probe_not_applicable:  ${reason}  `;
export const keys = [
  'fixture-key-notice-0001',
  'fixture-key-failure-0002',
  'fixture-key-success-0003',
  'fixture-key-empty-0004',
  'fixture-key-disabled-0005',
];
export const maskKey = (key) => `${key.slice(0, 4)}****${key.slice(-4)}`;

export const health = {
  7001: { ok: false, not_applicable: true, model, probed_at: timestamp, latency_ms: 1250 },
  7002: { ok: false, model, probed_at: timestamp, latency_ms: 425 },
  7003: { ok: true, model, probed_at: timestamp, latency_ms: 2000 },
};

export const points = [
  { timestamp: timestamp / 1000 - 60, totalRequestCount: 10, successRequestCount: 10, avgTimeToFirstTokenMs: 120, avgTokensPerSecond: 20 },
  { timestamp: timestamp / 1000 + 60, totalRequestCount: 10, successRequestCount: 0, avgTimeToFirstTokenMs: null, avgTokensPerSecond: null },
];

export const sample = {
  id: 'sample-fixture', task_id: 'task-fixture',
  target: { channel_id: 7001, credential_id: 'fixture-credential', model },
  channel_name: '离线探针夹具', credential_label: '合成密钥',
  source: 'manual', mode: 'basic', probed_at: timestamp, latency_ms: 1250,
  ok: false, reply: '', error: noticeError,
};

export const channel = {
  id: channelID, name: '离线探针夹具', type: 'openai', status: 'enabled',
  createdAt: new Date(timestamp).toISOString(), updatedAt: new Date(timestamp).toISOString(),
  baseURL: 'https://inference.invalid', defaultTestModel: model,
  credentials: { apiKeys: keys },
};

export const keyResults = keys.map((key, index) => ({
  keyPrefix: maskKey(key), success: index === 2, latency: [1.25, 0.425, 2, 0.1, 0][index],
  error: [noticeError, '上游返回 HTTP 503', null, 'probe_not_applicable:', null][index],
  disabled: index === 4,
}));
