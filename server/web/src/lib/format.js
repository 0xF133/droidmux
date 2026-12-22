export function fmtTime(ts) {
  if (!ts || String(ts).startsWith('0001-')) return '—';
  const d = new Date(ts);
  return isNaN(d) ? ts : d.toLocaleString();
}

export function pretty(v) {
  if (v === null || v === undefined) return '';
  try {
    return JSON.stringify(v, null, 2);
  } catch (_) {
    return String(v);
  }
}

export function shortId(id) {
  return id ? String(id).slice(0, 8) : '';
}
