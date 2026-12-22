<script>
  import { onMount, onDestroy } from 'svelte';
  import { apiFetch, errorMessage } from './lib/api.js';
  import { fmtTime, pretty, shortId } from './lib/format.js';

  let devices = [];
  let selectedId = '';
  let tasks = [];
  let wsState = 'connecting';
  let taskType = 'shell';
  let commandText = '';
  let sendError = '';
  let sending = false;
  let reconnectTimer = null;
  let ws = null;
  let destroyed = false;
  let token = '';
  let checkedIds = [];
  let notice = '';

  $: selected = devices.find((d) => d.device_id === selectedId) || null;
  $: selectedTasks = tasks.filter((t) => !selectedId || t.device_id === selectedId);
  $: capabilityList = selected?.capabilities?.length ? selected.capabilities : [];
  $: if (selected && capabilityList.length && !capabilityList.includes(taskType)) {
    taskType = capabilityList.includes('shell') ? 'shell' : capabilityList[0];
  }

  function upsertTask(task, result = null) {
    if (!task || !task.task_id) return;
    const idx = tasks.findIndex((t) => t.task_id === task.task_id);
    const merged = { ...(idx >= 0 ? tasks[idx] : {}), ...task };
    if (result) merged.result = result;
    const next = [...tasks];
    if (idx >= 0) next[idx] = merged;
    else next.unshift(merged);
    tasks = next.slice(0, 50);
  }

  function handleEvent(ev) {
    if (!ev || !ev.type) return;
    switch (ev.type) {
      case 'snapshot':
        devices = ev.devices || [];
        if (!selectedId && devices.length) selectedId = devices[0].device_id;
        break;
      case 'device_online':
      case 'device_offline':
      case 'heartbeat': {
        const d = ev.device;
        if (!d) break;
        const idx = devices.findIndex((x) => x.device_id === d.device_id);
        if (idx >= 0) {
          const next = [...devices];
          next[idx] = { ...next[idx], ...d };
          devices = next;
        } else {
          devices = [...devices, d];
        }
        if (!selectedId) selectedId = d.device_id;
        break;
      }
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
    }
  }

  function connect() {
    if (destroyed) return;
    wsState = 'connecting';
    const proto = location.protocol === 'https:' ? 'wss' : 'ws';
    const query = token ? `?token=${encodeURIComponent(token)}` : '';
    const socket = new WebSocket(`${proto}://${location.host}/ws/operator${query}`);
    ws = socket;
    socket.onopen = () => {
      wsState = 'connected';
    };
    socket.onmessage = (e) => {
      try {
        handleEvent(JSON.parse(e.data));
      } catch (_) {
        /* ignore malformed event */
      }
    };
    socket.onclose = () => {
      if (destroyed) return;
      wsState = 'disconnected';
      reconnectTimer = setTimeout(connect, 2000);
    };
  }

  async function loadHistory() {
    try {
      const res = await apiFetch('/api/tasks?limit=50', { token });
      if (res.ok) tasks = (res.data.tasks || []).slice(0, 50);
    } catch (_) {
      /* ignore history load errors */
    }
  }

  onMount(() => {
    token = localStorage.getItem('droidmux-token') || '';
    loadHistory();
    connect();
  });

  function applyToken() {
    token = token.trim();
    try {
      localStorage.setItem('droidmux-token', token);
    } catch (_) {
      /* ignore storage errors */
    }
    clearTimeout(reconnectTimer);
    if (ws) {
      ws.onclose = null;
      try {
        ws.close();
      } catch (_) {
        /* ignore */
      }
    }
    sendError = '';
    loadHistory();
    connect();
  }

  function toggleCheck(id) {
    checkedIds = checkedIds.includes(id) ? checkedIds.filter((x) => x !== id) : [...checkedIds, id];
  }

  function buildParams() {
    if (taskType === 'shell') return { cmd: commandText };
    try {
      return JSON.parse(commandText);
    } catch (_) {
      return { input: commandText };
    }
  }
  onDestroy(() => {
    destroyed = true;
    clearTimeout(reconnectTimer);
    try {
      ws?.close();
    } catch (_) {
      /* ignore */
    }
  });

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
        checkedIds = [];
      }
    } catch (e) {
      sendError = String(e);
    } finally {
      sending = false;
    }
  }

</script>

<main class="layout">
  <aside class="sidebar">
    <header>
      <h1>droidmux</h1>
      <span class="pill" class:ok={wsState === 'connected'} class:bad={wsState !== 'connected'}>{wsState}</span>
    </header>
    <form class="token" on:submit|preventDefault={applyToken}>
      <input type="password" bind:value={token} placeholder="operator token（可选）" />
      <button type="submit">应用</button>
    </form>
    <div class="devices">
      {#if devices.length === 0}
        <p class="muted">暂无设备</p>
      {/if}
      {#each devices as d (d.device_id)}
        <div class="device-row" class:selected={d.device_id === selectedId}>
          <input
            class="check"
            type="checkbox"
            checked={checkedIds.includes(d.device_id)}
            on:change={() => toggleCheck(d.device_id)}
            title="选择用于群发"
          />
          <button class="device" on:click={() => (selectedId = d.device_id)}>
            <span class="dot" class:online={d.online}></span>
            <span class="dev-main">
              <strong>{d.device_id}</strong>
              <small>{d.model || 'unknown'} · {d.status || (d.online ? 'online' : 'offline')}</small>
            </span>
          </button>
        </div>
      {/each}
    </div>
  </aside>

  <section class="panel">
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

      <h3>任务结果</h3>
      <div class="tasks">
        {#if selectedTasks.length === 0}
          <p class="muted">暂无任务</p>
        {/if}
        {#each selectedTasks as t (t.task_id)}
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
      </div>
    {/if}
  </section>
</main>
