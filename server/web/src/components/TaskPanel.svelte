<script>
  import { apiFetch, apiGet, apiRaw, errorMessage, readError } from '../lib/api.js';
  import { fmtTime, pretty, shortId } from '../lib/format.js';

  export let device = null;
  export let token = '';
  export let checkedIds = [];
  export let wsEvent = null;
  export let resyncTick = 0;
  export let onClearChecks = () => {};

  let tasks = [];
  let cursor = '';
  let hasMore = false;
  let loading = false;
  let loadError = '';
  let filterStatus = '';
  let filterType = '';
  let taskType = 'shell';
  let commandText = '';
  let sendError = '';
  let notice = '';
  let sending = false;
  let lastEvent = null;
  let lastKey = '';
  let lastTick = 0;

  $: selected = device;
  $: capabilityList = selected?.capabilities?.length ? selected.capabilities : [];
  $: if (selected && capabilityList.length && !capabilityList.includes(taskType)) {
    taskType = capabilityList.includes('shell') ? 'shell' : capabilityList[0];
  }
  $: queryKey = `${selected?.device_id || ''}|${token}|${filterStatus}|${filterType}`;
  $: if (queryKey !== lastKey) {
    lastKey = queryKey;
    loadFirst();
  }
  $: if (resyncTick !== lastTick) {
    lastTick = resyncTick;
    loadFirst();
  }
  $: if (wsEvent && wsEvent !== lastEvent) {
    lastEvent = wsEvent;
    handleEvent(wsEvent);
  }

  function queryParams(extra = {}) {
    return {
      device_id: selected?.device_id || '',
      status: filterStatus,
      task_type: filterType,
      limit: 50,
      ...extra,
    };
  }

  async function loadFirst() {
    loading = true;
    loadError = '';
    try {
      const res = await apiGet('/api/tasks', queryParams(), token);
      if (!res.ok) {
        loadError = errorMessage(res);
        tasks = [];
        cursor = '';
        hasMore = false;
      } else {
        tasks = res.data.tasks || [];
        cursor = res.data.next_cursor || '';
        hasMore = !!res.data.has_more;
      }
    } catch (e) {
      loadError = String(e);
    } finally {
      loading = false;
    }
  }

  async function loadMore() {
    if (!hasMore || loading) return;
    loading = true;
    try {
      const res = await apiGet('/api/tasks', queryParams({ cursor }), token);
      if (res.ok) {
        const known = new Set(tasks.map((t) => t.task_id));
        const extra = (res.data.tasks || []).filter((t) => !known.has(t.task_id));
        tasks = [...tasks, ...extra];
        cursor = res.data.next_cursor || '';
        hasMore = !!res.data.has_more;
      }
    } catch (_) {
      /* keep current page on error */
    } finally {
      loading = false;
    }
  }

  function handleEvent(ev) {
    if (!ev || !ev.type) return;
    switch (ev.type) {
      case 'task_queued':
      case 'task_dispatched':
        upsertTask(ev.task);
        break;
      case 'task_result':
      case 'task_timeout':
        upsertTask(ev.task, ev.result || null);
        break;
      case 'task_partial':
      case 'task_cancelled':
        upsertTask(ev.task);
        break;
      case 'task_history_cleared':
        loadFirst();
        break;
    }
  }

  function upsertTask(task, result = null) {
    if (!task || !task.task_id) return;
    if (selected && task.device_id !== selected.device_id) return;
    if (filterType && task.task_type !== filterType) return;
    const idx = tasks.findIndex((t) => t.task_id === task.task_id);
    if (filterStatus && task.status !== filterStatus) {
      if (idx >= 0) tasks = tasks.filter((_, i) => i !== idx);
      return;
    }
    const merged = { ...(idx >= 0 ? tasks[idx] : {}), ...task };
    if (result) merged.result = result;
    if (idx >= 0) {
      const next = [...tasks];
      next[idx] = merged;
      tasks = next;
    } else {
      tasks = [merged, ...tasks].slice(0, 200);
    }
  }

  function buildParams() {
    if (taskType === 'shell') return { cmd: commandText };
    try {
      return JSON.parse(commandText);
    } catch (_) {
      return { input: commandText };
    }
  }

  async function submitTask() {
    sendError = '';
    if (!selected) {
      sendError = '请先选择设备';
      return;
    }
    if (!commandText.trim()) {
      sendError = '请输入命令或参数';
      return;
    }
    notice = '';
    sending = true;
    try {
      const res = await apiFetch(`/api/devices/${encodeURIComponent(selected.device_id)}/tasks`, {
        token,
        method: 'POST',
        body: { task_type: taskType, params: buildParams(), timeout: 10 },
      });
      if (!res.ok) sendError = errorMessage(res);
      else commandText = '';
    } catch (e) {
      sendError = String(e);
    } finally {
      sending = false;
    }
  }

  async function cancelTask(taskId) {
    sendError = '';
    try {
      const res = await apiFetch(`/api/tasks/${encodeURIComponent(taskId)}/cancel`, { token, method: 'POST' });
      if (!res.ok) sendError = errorMessage(res);
    } catch (e) {
      sendError = String(e);
    }
  }

  async function clearHistory() {
    sendError = '';
    notice = '';
    if (!selected) return;
    if (!confirm(`清空设备 ${selected.device_id} 的任务历史记录？（不影响当前运行中的任务）`)) return;
    try {
      const resp = await apiRaw(`/api/tasks?device_id=${encodeURIComponent(selected.device_id)}`, {
        token,
        method: 'DELETE',
      });
      if (!resp.ok) {
        sendError = await readError(resp);
        return;
      }
      notice = '任务历史已清空';
      loadFirst();
    } catch (e) {
      sendError = String(e);
    }
  }

  async function submitBroadcast() {
    sendError = '';
    notice = '';
    if (checkedIds.length === 0) {
      sendError = '请先勾选设备';
      return;
    }
    if (!commandText.trim()) {
      sendError = '请输入命令或参数';
      return;
    }
    sending = true;
    try {
      const res = await apiFetch('/api/tasks/broadcast', {
        token,
        method: 'POST',
        body: {
          device_ids: checkedIds,
          task_type: taskType,
          params: buildParams(),
          timeout: 10,
        },
      });
      if (!res.ok) {
        sendError = errorMessage(res);
      } else {
        const created = res.data.tasks?.length || 0;
        const skipped = res.data.skipped?.length || 0;
        notice = `已下发 ${created} 台设备` + (skipped ? `，跳过 ${skipped} 台` : '');
        commandText = '';
        onClearChecks();
      }
    } catch (e) {
      sendError = String(e);
    } finally {
      sending = false;
    }
  }
</script>

{#if !selected}
  <p class="muted">选择左侧设备</p>
{:else}
  <header class="detail-head">
    <div>
      <h2>{selected.device_id}</h2>
      <p class="muted">{selected.model} · Android {selected.android_version}</p>
    </div>
    <div class="heartbeat">
      <span class="dot" class:online={selected.online}></span>
      <span>{selected.online ? '在线' : '离线'}</span>
      <small>最后心跳：{fmtTime(selected.last_heartbeat)}</small>
    </div>
  </header>

  <div class="caps">
    {#each selected.capabilities || [] as cap}
      <span class="tag">{cap}</span>
    {/each}
    {#if selected.last_task_id}
      <span class="muted">last_task: {shortId(selected.last_task_id)}</span>
    {/if}
  </div>

  <form class="cmd" on:submit|preventDefault={submitTask}>
    <select bind:value={taskType} disabled={capabilityList.length === 0}>
      {#if capabilityList.length === 0}
        <option value="shell">shell</option>
      {:else}
        {#each capabilityList as cap}
          <option value={cap}>{cap}</option>
        {/each}
      {/if}
    </select>
    <input
      bind:value={commandText}
      placeholder={taskType === 'shell' ? '输入 shell 命令，如 id / getprop ro.product.model' : '输入 JSON 参数'}
    />
    <button type="submit" disabled={sending}>{sending ? '发送中…' : '发送'}</button>
    <button type="button" class="secondary" disabled={sending || checkedIds.length === 0} on:click={submitBroadcast}>
      群发 ({checkedIds.length})
    </button>
  </form>
  {#if sendError}
    <p class="error">{sendError}</p>
  {/if}
  {#if notice}
    <p class="notice">{notice}</p>
  {/if}

  <div class="history-head">
    <h3>任务结果</h3>
    <div class="filters">
      <select bind:value={filterStatus} title="按状态过滤">
        <option value="">全部状态</option>
        <option value="pending">pending</option>
        <option value="dispatched">dispatched</option>
        <option value="completed">completed</option>
        <option value="failed">failed</option>
        <option value="timed_out">timed_out</option>
        <option value="cancelled">cancelled</option>
      </select>
      <input bind:value={filterType} placeholder="task_type" title="按任务类型过滤" />
      <button type="button" class="secondary" on:click={loadFirst} disabled={loading}>刷新</button>
      <button type="button" class="secondary danger" on:click={clearHistory} disabled={loading || tasks.length === 0}>
        清空历史
      </button>
    </div>
  </div>
  {#if loadError}
    <p class="error">{loadError}</p>
  {/if}

  <div class="tasks">
    {#if tasks.length === 0 && !loading}
      <p class="muted">暂无任务</p>
    {/if}
    {#each tasks as t (t.task_id)}
      <article class="task" class:failed={t.status === 'failed' || t.status === 'timed_out' || t.status === 'cancelled'} class:done={t.status === 'completed'}>
        <header>
          <strong>{t.task_type}</strong>
          <span class="muted">#{shortId(t.task_id)}</span>
          <span class="status">{t.status}</span>
          {#if t.status === 'pending' || t.status === 'dispatched' || t.status === 'timed_out'}
            <button type="button" class="secondary" on:click={() => cancelTask(t.task_id)}>取消</button>
          {/if}
        </header>
        {#if t.params}
          <pre>{pretty(t.params)}</pre>
        {/if}
        {#if t.result}
          <pre class="result">{pretty(t.result)}</pre>
        {:else if t.error}
          <pre class="result error">{t.error}</pre>
        {/if}
        {#if t.output}
          <pre class="result">{t.output}</pre>
          {#if t.output_truncated}
            <p class="muted">输出已截断</p>
          {/if}
        {/if}
      </article>
    {/each}
    {#if hasMore}
      <button type="button" class="secondary load-more" on:click={loadMore} disabled={loading}>
        {loading ? '加载中…' : '加载更多'}
      </button>
    {/if}
  </div>
{/if}
