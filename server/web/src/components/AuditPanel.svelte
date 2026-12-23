<script>
  import { apiGet, errorMessage } from '../lib/api.js';
  import { fmtTime } from '../lib/format.js';

  export let token = '';

  let entries = [];
  let cursor = '';
  let hasMore = false;
  let loading = false;
  let error = '';
  let actionFilter = '';
  let actorFilter = '';
  let lastKey = '';

  $: key = `${token}|${actionFilter}|${actorFilter}`;
  $: if (key !== lastKey) {
    lastKey = key;
    loadFirst();
  }

  function params(extra = {}) {
    return { action: actionFilter, actor: actorFilter, limit: 100, ...extra };
  }

  async function loadFirst() {
    loading = true;
    error = '';
    try {
      const res = await apiGet('/api/audit', params(), token);
      if (!res.ok) {
        error = res.status === 403 ? '需要 admin token 才能查看审计日志' : errorMessage(res);
        entries = [];
        cursor = '';
        hasMore = false;
      } else {
        entries = res.data.entries || [];
        cursor = res.data.next_cursor || '';
        hasMore = !!res.data.has_more;
      }
    } catch (e) {
      error = String(e);
    } finally {
      loading = false;
    }
  }

  async function loadMore() {
    if (!hasMore || loading) return;
    loading = true;
    try {
      const res = await apiGet('/api/audit', params({ cursor }), token);
      if (res.ok) {
        const known = new Set(entries.map((e) => e.seq));
        entries = [...entries, ...(res.data.entries || []).filter((e) => !known.has(e.seq))];
        cursor = res.data.next_cursor || '';
        hasMore = !!res.data.has_more;
      }
    } catch (_) {
      /* keep current page on error */
    } finally {
      loading = false;
    }
  }
</script>

<div class="history-head">
  <h3>审计日志</h3>
  <div class="filters">
    <input bind:value={actionFilter} placeholder="action" title="按动作过滤" />
    <input bind:value={actorFilter} placeholder="actor" title="按操作者过滤" />
    <button type="button" class="secondary" on:click={loadFirst} disabled={loading}>刷新</button>
  </div>
</div>
{#if error}
  <p class="error">{error}</p>
{/if}
<div class="audit-table">
  {#if entries.length === 0 && !loading && !error}
    <p class="muted">暂无审计记录</p>
  {/if}
  {#if entries.length > 0}
    <table>
      <thead>
        <tr>
          <th>时间</th>
          <th>操作者</th>
          <th>动作</th>
          <th>设备</th>
          <th>详情</th>
        </tr>
      </thead>
      <tbody>
        {#each entries as e (e.seq)}
          <tr>
            <td>{fmtTime(e.time)}</td>
            <td>{e.actor}</td>
            <td>{e.action}</td>
            <td>{e.device_id || '—'}</td>
            <td>{e.detail || e.remote || ''}</td>
          </tr>
        {/each}
      </tbody>
    </table>
  {/if}
  {#if hasMore}
    <button type="button" class="secondary load-more" on:click={loadMore} disabled={loading}>
      {loading ? '加载中…' : '加载更多'}
    </button>
  {/if}
</div>
