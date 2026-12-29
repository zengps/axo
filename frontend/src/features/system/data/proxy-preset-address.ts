import type { ProxyPresetChange, ProxyPresetSummary } from './system';

const defaultPorts: Record<string, number> = { http: 80, https: 443, socks5: 1080, socks5h: 1080 };

// Use only the authority, never resolve a host or use the browser's own location. Keep localhost,
// IPv4 and IPv6 distinct: the controller route takes a port number, not a proxy URL.
export function inspectPresetAddress(raw: string) {
  const parts = /^([a-z][a-z\d+.-]*):\/\/([^/?#\\\s]+)([/?#][\s\S]*)?$/i.exec(raw.trim());
  if (!parts) return null;
  const scheme = parts[1].toLowerCase();
  const lastAt = parts[2].lastIndexOf('@');
  const authority = /^(\[[\da-f:.]+\]|[\p{L}\p{N}_.-]+)(?::(\d+))?$/iu.exec(parts[2].slice(lastAt + 1));
  if (!authority) return null;
  let host: string;
  try {
    host = new URL(`http://${authority[1]}`).hostname;
  } catch {
    return null;
  }
  const defaultPort = Object.hasOwn(defaultPorts, scheme) ? defaultPorts[scheme] : undefined;
  const port = authority[2] ? Number(authority[2]) : defaultPort;
  if (port !== undefined && (port < 1 || port > 65535)) return null;
  const label = `${scheme}://${host}${authority[2] ? `:${port}` : ''}`;
  // WHATWG URL accepts e.g. 127.1, hex IPv4 and Unicode lookalikes for localhost. These are
  // not evidence of a match with the literal host reported by the server.
  const literalHost = authority[1].startsWith('[') || host === authority[1].toLowerCase();
  const plainEndpoint = defaultPort !== undefined && (!parts[3] || parts[3] === '/') && raw === raw.trim();
  return {
    label, scheme,
    endpoint: plainEndpoint && literalHost ? `${host === 'localhost.' ? 'localhost' : host}:${port}` : null,
    editable: plainEndpoint && lastAt === -1,
  };
}

export function presetName(name?: string | null) {
  const text = name?.trim() ?? '';
  // Old free-text names can be pasted URLs. Do not put those in a heading, input or accessible label.
  return /:\/\/|\S+:\S*@|\b(?:token|password|secret|api[_-]?key)\s*=/i.test(text) ? '' : text;
}

export function preparePresetChange(name: string, address: string, previous?: ProxyPresetSummary): ProxyPresetChange | null {
  const value = address.trim();
  // A hidden legacy URL can still be renamed/deleted by its exact server key without echoing it.
  let url = previous?.url;
  if (value) {
    const bare = !value.includes('://');
    if (bare && !/^(?:\[[\da-f:.]+\]|[\p{L}\p{N}_.-]+):\d+$/iu.test(value)) return null;
    url = bare ? `http://${value}` : value;
    if (!inspectPresetAddress(url)?.editable) return null;
  }
  if (!url || presetName(name) !== name.trim()) return null;
  const input = { name: name.trim(), url };
  return previous ? { input, originalURL: previous.url } : { input, createOnly: true };
}
