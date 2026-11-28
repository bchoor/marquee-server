// The one way the admin page talks to the server.
export class ApiError extends Error {}

export async function api<T>(path: string, init?: RequestInit & { timeoutMs?: number }): Promise<T> {
  const ctl = new AbortController();
  const t = setTimeout(() => ctl.abort(), init?.timeoutMs ?? 15_000);
  try {
    const headers = new Headers(init?.headers);
    headers.set('X-Marquee-Client', 'Admin page'); // the server counts third-party calls per client
    const r = await fetch(path, { ...init, headers, signal: ctl.signal });
    const body = await r.json().catch(() => ({}));
    if (!r.ok) throw new ApiError(body?.error ?? `The server answered ${r.status}`);
    return body as T;
  } catch (e) {
    if (e instanceof ApiError) throw e;
    throw new ApiError(ctl.signal.aborted ? 'The server took too long' : 'Could not reach the server');
  } finally {
    clearTimeout(t);
  }
}


export const json = (method: string, body: unknown, timeoutMs?: number): RequestInit & { timeoutMs?: number } => ({
  method,
  headers: { 'Content-Type': 'application/json' },
  body: JSON.stringify(body),
  timeoutMs,
});

/** "2 min ago", "1 h ago", "3 d ago". */
export function ago(at: string | number | undefined | null): string {
  if (!at) return 'never';
  const s = Math.max(0, (Date.now() - new Date(at).getTime()) / 1000);
  if (s < 60) return 'just now';
  if (s < 3600) return `${Math.round(s / 60)} min ago`;
  if (s < 86400) return `${Math.round(s / 3600)} h ago`;
  return `${Math.round(s / 86400)} d ago`;
}

export function bytes(n: number): string {
  if (!n) return '–';
  if (n >= 1e9) return `${(n / 1e9).toFixed(1)} GB`;
  if (n >= 1e6) return `${Math.round(n / 1e6)} MB`;
  return `${Math.max(1, Math.round(n / 1e3))} KB`;
}
