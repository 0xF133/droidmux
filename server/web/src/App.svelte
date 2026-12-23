<script>
  import { onMount, onDestroy } from 'svelte';
  import { apiGet } from './lib/api.js';
  import DeviceList from './components/DeviceList.svelte';
  import TaskPanel from './components/TaskPanel.svelte';
  import FilesPanel from './components/FilesPanel.svelte';
  import TerminalPanel from './components/TerminalPanel.svelte';
  import AuditPanel from './components/AuditPanel.svelte';

  let devices = [];
  let selectedId = '';
  let wsState = 'connecting';
  let reconnectTimer = null;
  let ws = null;
  let destroyed = false;
  let token = '';
  let checkedIds = [];
  let lastSeq = 0;
  let resyncTick = 0;
  let wsEvent = null;
  let tab = 'tasks';

  $: selected = devices.find((d) => d.device_id === selectedId) || null;

  function setDevices(list) {
    devices = list || [];
    if (!devices.some((d) => d.device_id === selectedId)) {
      selectedId = devices.length ? devices[0].device_id : '';
    }
  }

  async function syncDevices() {
    try {
      const res = await apiGet('/api/devices', {}, token);
      if (res.ok) setDevices(res.data.devices || []);
    } catch (_) {
      /* ignore sync errors; WS snapshot will follow */
    }
  }

  function resync() {
    syncDevices();
    resyncTick++;
  }

  function handleEvent(ev) {
    if (!ev || !ev.type) return;
    if (ev.type === 'snapshot') {
      setDevices(ev.devices || []);
      lastSeq = ev.seq || 0;
      resyncTick++;
      return;
    }
    if (ev.seq) {
      if (lastSeq && ev.seq > lastSeq + 1) resync();
      if (ev.seq > lastSeq) lastSeq = ev.seq;
    }
    const d = ev.device;
    if (d && (ev.type === 'device_online' || ev.type === 'device_offline' || ev.type === 'heartbeat')) {
      const idx = devices.findIndex((x) => x.device_id === d.device_id);
      if (idx >= 0) {
        const next = [...devices];
        next[idx] = { ...next[idx], ...d };
        devices = next;
      } else {
        devices = [...devices, d];
      }
      if (!selectedId) selectedId = d.device_id;
    }
    if (typeof ev.type === 'string' && ev.type.startsWith('task_')) {
      wsEvent = ev;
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

  onMount(() => {
    token = localStorage.getItem('droidmux-token') || '';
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
    resyncTick++;
    connect();
  }

  function toggleCheck(id) {
    checkedIds = checkedIds.includes(id) ? checkedIds.filter((x) => x !== id) : [...checkedIds, id];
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
    <DeviceList
      {devices}
      {selectedId}
      {checkedIds}
      onSelect={(id) => (selectedId = id)}
      onToggle={toggleCheck}
    />
  </aside>

  <section class="panel">
    <nav class="tabs">
      <button type="button" class:active={tab === 'tasks'} on:click={() => (tab = 'tasks')}>任务</button>
      <button type="button" class:active={tab === 'files'} on:click={() => (tab = 'files')}>文件</button>
      <button type="button" class:active={tab === 'terminal'} on:click={() => (tab = 'terminal')}>终端</button>
      <button type="button" class:active={tab === 'audit'} on:click={() => (tab = 'audit')}>审计</button>
    </nav>
    {#if tab === 'tasks'}
      <TaskPanel
        device={selected}
        {token}
        {checkedIds}
        {wsEvent}
        {resyncTick}
        onClearChecks={() => (checkedIds = [])}
      />
    {:else if tab === 'files'}
      <FilesPanel device={selected} {token} {resyncTick} />
    {:else if tab === 'terminal'}
      <TerminalPanel device={selected} {token} />
    {:else}
      <AuditPanel {token} />
    {/if}
  </section>
</main>
