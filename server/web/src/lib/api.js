export function authHeaders(token, extra = {}) {
  return { ...extra, ...(token ? { Authorization: `Bearer ${token}` } : {}) };
}

export async function apiFetch(path, { token = '', method = 'GET', body } = {}) {
  const init = {
    method,
    headers: authHeaders(token, body !== undefined ? { 'Content-Type': 'application/json' } : {}),
  };
  if (body !== undefined) init.body = JSON.stringify(body);
  const resp = await fetch(path, init);
  const data = await resp.json().catch(() => ({}));
  return { ok: resp.ok, status: resp.status, data };
}

export function errorMessage(res) {
  if (res.status === 401) return 'unauthorized (check operator token)';
  if (res.status === 403) return 'forbidden (admin token required)';
  return res.data.error || `HTTP ${res.status}`;
}

export async function apiGet(path, params = {}, token = '') {
  const query = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) {
    if (v !== '' && v !== null && v !== undefined) query.set(k, v);
  }
  const qs = query.toString();
  return apiFetch(qs ? `${path}?${qs}` : path, { token });
}

export function authHeader(token) {
  return token ? { Authorization: `Bearer ${token}` } : {};
}

export async function apiRaw(path, { token = '', method = 'GET', body } = {}) {
  const init = { method, headers: authHeader(token) };
  if (body !== undefined) init.body = body;
  return fetch(path, init);
}

export async function readError(resp) {
  try {
    const data = await resp.json();
    return data.error || `HTTP ${resp.status}`;
  } catch (_) {
    return `HTTP ${resp.status}`;
  }
}
