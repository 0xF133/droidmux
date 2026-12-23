<script>
  import { onDestroy, tick } from 'svelte';
  import { TerminalModel, terminalSession, appendTerminalLog, recordTerminalHistory, clearTerminalSession } from '../lib/terminal.js';

  export let device = null;
  export let token = '';

  let terminalEl;
  let inputEl;
  let lineInput = '';
  let model = new TerminalModel({ rows: 40 });
  let history = [];
  let historyIndex = 0;
  let ws = null;
  let status = 'disconnected';
  let error = '';
  let lastKey = '';
  let raf = 0;
  let decoder = new TextDecoder();
  let encoder = new TextEncoder();
  let retryTimer = null;
  let retryCount = 0;
  let manualClose = false;

  $: key = `${device?.device_id || ''}|${token}`;
  $: if (key !== lastKey) {
    lastKey = key;
    clearRetry();
    closeSocket();
    error = '';
    retryCount = 0;
    lineInput = '';
    historyIndex = 0;
    if (device) {
      const session = terminalSession(device.device_id);
      model = session.model;
      history = session.history;
      historyIndex = history.length;
    } else {
      model = new TerminalModel({ rows: 40 });
      history = [];
    }
    scheduleRender();
    if (device) connect();
  }

  function clearRetry() {
    if (retryTimer) {
      clearTimeout(retryTimer);
      retryTimer = null;
    }
  }

  function closeSocket() {
    if (ws) {
      ws.onopen = null;
      ws.onmessage = null;
      ws.onclose = null;
      ws.onerror = null;
      try {
        ws.close();
      } catch (_) {
        /* ignore */
      }
      ws = null;
    }
    status = 'disconnected';
  }

  function connect() {
    if (!device) return;
    clearRetry();
    closeSocket();
    manualClose = false;
    status = 'connecting';
    error = '';
    const proto = location.protocol === 'https:' ? 'wss' : 'ws';
    const params = new URLSearchParams({ device_id: device.device_id, cols: '120', rows: '40' });
    if (token) params.set('token', token);
    const socket = new WebSocket(`${proto}://${location.host}/ws/operator/terminal?${params.toString()}`);
    socket.binaryType = 'arraybuffer';
    ws = socket;
    socket.onopen = () => {
      if (ws !== socket) return;
      status = 'connected';
      retryCount = 0;
      error = '';
      decoder = new TextDecoder();
      focusInput();
    };
    socket.onmessage = (e) => {
      if (ws !== socket) return;
      if (typeof e.data === 'string') return;
      const text = decoder.decode(new Uint8Array(e.data), { stream: true });
      if (model.write(text)) {
        appendTerminalLog(device.device_id, text);
        scheduleRender();
      }
    };
    socket.onerror = () => {
      if (ws !== socket) return;
      error = '终端连接错误';
    };
    socket.onclose = () => {
      if (ws !== socket) return;
      ws = null;
      status = 'closed';
      if (!manualClose && device && retryCount < 5) {
        retryCount++;
        status = 'reconnecting';
        retryTimer = setTimeout(() => {
          retryTimer = null;
          connect();
        }, 400);
      } else if (!manualClose) {
        error = '终端连接失败（刷新页面或重试）';
      }
    };
  }

  function reconnect() {
    retryCount = 0;
    scheduleRender();
    connect();
  }

  function disconnect() {
    manualClose = true;
    clearRetry();
    closeSocket();
  }

  function scheduleRender() {
    if (raf) return;
    raf = requestAnimationFrame(() => {
      raf = 0;
      render();
    });
  }

  function render() {
    if (!terminalEl) return;
    const nearBottom = terminalEl.scrollHeight - terminalEl.scrollTop - terminalEl.clientHeight < 40;
    terminalEl.innerHTML = model.renderHtml();
    if (nearBottom) terminalEl.scrollTop = terminalEl.scrollHeight;
  }

  function clearScreen() {
    if (device) {
      clearTerminalSession(device.device_id);
      historyIndex = 0;
    }
    model.clear();
    scheduleRender();
    focusInput();
  }

  function focusInput() {
    tick().then(() => inputEl?.focus());
  }

  onDestroy(() => {
    manualClose = true;
    clearRetry();
    closeSocket();
  });

  function sendText(text) {
    if (!text) return;
    if (!ws || ws.readyState !== WebSocket.OPEN) {
      error = '终端未连接';
      return;
    }
    ws.send(encoder.encode(text));
  }

  function sendLine() {
    if (!lineInput) {
      sendText('\r');
      return;
    }
    if (device) recordTerminalHistory(device.device_id, lineInput);
    historyIndex = history.length;
    sendText(lineInput + '\r');
    lineInput = '';
  }

  function handleLineKey(e) {
    if (e.isComposing) return;
    if (e.key === 'ArrowUp') {
      e.preventDefault();
      if (history.length === 0) return;
      historyIndex = Math.max(0, historyIndex - 1);
      lineInput = history[historyIndex] || '';
    } else if (e.key === 'ArrowDown') {
      e.preventDefault();
      if (history.length === 0) return;
      historyIndex = Math.min(history.length, historyIndex + 1);
      lineInput = historyIndex >= history.length ? '' : history[historyIndex] || '';
    }
  }

  function handleKey(e) {
    if (e.isComposing || e.keyCode === 229) return;
    if (e.ctrlKey && !e.altKey && !e.metaKey && e.key.length === 1) {
      const k = e.key.toLowerCase();
      if (k === 'v') return; // let paste fire
      if (k >= 'a' && k <= 'z') {
        e.preventDefault();
        sendText(String.fromCharCode(k.charCodeAt(0) - 96));
      }
      return;
    }
    if (e.metaKey || e.altKey) return;
    const specials = {
      Enter: '\r',
      Backspace: '\x7f',
      Tab: '\t',
      Escape: '\x1b',
      ArrowUp: '\x1b[A',
      ArrowDown: '\x1b[B',
      ArrowRight: '\x1b[C',
      ArrowLeft: '\x1b[D',
      Home: '\x1b[H',
      End: '\x1b[F',
      Delete: '\x1b[3~',
    };
    if (specials[e.key]) {
      e.preventDefault();
      sendText(specials[e.key]);
      return;
    }
    if (e.key.length === 1) {
      e.preventDefault();
      sendText(e.key);
    }
  }

  function handleInput(e) {
    const value = e.target.value;
    e.target.value = '';
    if (value) sendText(value);
  }

  function handlePaste(e) {
    e.preventDefault();
    const text = e.clipboardData?.getData('text') || '';
    if (text) sendText(text.replace(/\r?\n/g, '\r'));
  }
</script>

{#if !device}
  <p class="muted">选择左侧设备</p>
{:else}
  <div class="terminal-toolbar">
    <span class="pill" class:ok={status === 'connected'} class:bad={status !== 'connected'}>{status}</span>
    <button type="button" on:click={reconnect}>重连</button>
    <button type="button" class="secondary" on:click={disconnect}>断开</button>
    <button type="button" class="secondary" on:click={clearScreen}>清屏</button>
    <span class="muted">点击终端后输入；Ctrl-C 发送中断</span>
  </div>
  {#if error}
    <p class="error">{error}</p>
  {/if}
  <div
    class="terminal-screen"
    role="application"
    tabindex="0"
    aria-label="terminal"
    bind:this={terminalEl}
    on:click={focusInput}
    on:keydown={focusInput}
  ></div>
  <form class="terminal-input-row" on:submit|preventDefault={sendLine}>
    <input
      bind:value={lineInput}
      on:keydown={handleLineKey}
      placeholder="在此输入命令按 Enter 发送；↑/↓ 历史；也可点击终端直接按键（Ctrl-C 中断）"
      autocapitalize="off"
      autocomplete="off"
      autocorrect="off"
      spellcheck="false"
    />
    <button type="submit" disabled={status !== 'connected'}>发送</button>
  </form>
  <textarea
    class="terminal-input"
    bind:this={inputEl}
    on:keydown={handleKey}
    on:input={handleInput}
    on:paste={handlePaste}
    autocapitalize="off"
    autocomplete="off"
    autocorrect="off"
    spellcheck="false"
  ></textarea>
{/if}
