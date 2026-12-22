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
