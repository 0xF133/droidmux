<script>
  import { apiGet, apiRaw, readError } from '../lib/api.js';
  import { fmtTime } from '../lib/format.js';

  export let device = null;
  export let token = '';
  export let resyncTick = 0;

  let path = '/';
  let entries = [];
  let truncated = false;
  let loading = false;
  let error = '';
  let notice = '';
  let preview = null;
  let uploading = '';
  let uploadInput = null;
  let lastKey = '';
  let lastTick = 0;

  $: deviceKey = `${device?.device_id || ''}|${token}`;
  $: if (deviceKey !== lastKey) {
    lastKey = deviceKey;
    path = '/';
    entries = [];
    preview = null;
    error = '';
    notice = '';
    if (device) load();
  }
  $: if (resyncTick !== lastTick) {
    lastTick = resyncTick;
    if (device) load();
  }

  function joinPath(dir, name) {
    if (!dir || dir === '/') return '/' + name;
    return dir.replace(/\/+$/, '') + '/' + name;
  }

  function parentPath(p) {
    if (!p || p === '/') return '/';
    const parts = p.replace(/\/+$/, '').split('/');
    parts.pop();
    return parts.join('/') || '/';
  }

  function baseName(p) {
    const parts = p.replace(/\/+$/, '').split('/');
    return parts[parts.length - 1] || p;
  }

  function fmtSize(n) {
    if (n === null || n === undefined) return '—';
    if (n < 1024) return `${n} B`;
    if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
    if (n < 1024 * 1024 * 1024) return `${(n / 1024 / 1024).toFixed(1)} MB`;
    return `${(n / 1024 / 1024 / 1024).toFixed(1)} GB`;
  }

  const base = () => `/api/devices/${encodeURIComponent(device.device_id)}/files`;

  async function load() {
    if (!device) return;
    loading = true;
    error = '';
    try {
      const res = await apiGet(base(), { path }, token);
      if (!res.ok) {
        error = res.data.error || `HTTP ${res.status}`;
        entries = [];
        truncated = false;
      } else {
        entries = res.data.entries || [];
        truncated = !!res.data.truncated;
      }
    } catch (e) {
      error = String(e);
    } finally {
      loading = false;
    }
  }

  function go(p) {
    path = p || '/';
    preview = null;
    notice = '';
    load();
  }

  function submitPath() {
    path = path.trim() || '/';
    if (!path.startsWith('/')) path = '/' + path;
    preview = null;
    load();
  }

  async function downloadFile(entry) {
    error = '';
    notice = '';
    const full = joinPath(path, entry.name);
    try {
      const chunks = [];
      let offset = 0;
      let size = entry.size;
      for (let guard = 0; guard < 10000; guard++) {
        const resp = await apiRaw(`${base()}/content?path=${encodeURIComponent(full)}&offset=${offset}&limit=${512 * 1024}`, { token });
        if (!resp.ok) {
          error = await readError(resp);
          return;
        }
        const buf = new Uint8Array(await resp.arrayBuffer());
        chunks.push(buf);
        offset += buf.length;
        size = Number(resp.headers.get('X-DroidMux-Size') || size || 0);
        if (resp.headers.get('X-DroidMux-EOF') === 'true' || buf.length === 0) break;
      }
      const blob = new Blob(chunks, { type: 'application/octet-stream' });
      const url = URL.createObjectURL(blob);
      const a = document.createElement('a');
      a.href = url;
      a.download = entry.name;
      document.body.appendChild(a);
      a.click();
      a.remove();
      setTimeout(() => URL.revokeObjectURL(url), 1000);
      notice = `已下载 ${entry.name} (${fmtSize(size)})`;
    } catch (e) {
      error = String(e);
    }
  }

  async function previewFile(entry) {
    error = '';
    const full = joinPath(path, entry.name);
    try {
      const resp = await apiRaw(`${base()}/content?path=${encodeURIComponent(full)}&offset=0&limit=${64 * 1024}`, { token });
      if (!resp.ok) {
        error = await readError(resp);
        return;
      }
      const buf = new Uint8Array(await resp.arrayBuffer());
      const text = new TextDecoder('utf-8', { fatal: false }).decode(buf);
      preview = {
        path: full,
        text,
        partial: resp.headers.get('X-DroidMux-EOF') !== 'true',
        size: Number(resp.headers.get('X-DroidMux-Size') || entry.size || 0),
      };
    } catch (e) {
      error = String(e);
    }
  }

  async function deleteEntry(entry) {
    error = '';
    notice = '';
    const full = joinPath(path, entry.name);
    const extra = entry.kind === 'dir' ? '&recursive=1' : '';
    if (!confirm(`删除 ${full}${entry.kind === 'dir' ? '（含子项）' : ''}？`)) return;
    try {
      const resp = await apiRaw(`${base()}?path=${encodeURIComponent(full)}${extra}`, { token, method: 'DELETE' });
      if (!resp.ok) {
        error = await readError(resp);
        return;
      }
      notice = `已删除 ${full}`;
      if (preview?.path === full) preview = null;
      load();
    } catch (e) {
      error = String(e);
    }
  }

  async function uploadChosen(event) {
    const file = event.target.files?.[0];
    event.target.value = '';
    if (!file || !device) return;
    error = '';
    notice = '';
    const target = joinPath(path, file.name);
    const chunkSize = 512 * 1024;
    uploading = `0 / ${fmtSize(file.size)}`;
    try {
      let offset = 0;
      while (offset < file.size || (file.size === 0 && offset === 0)) {
        const chunk = await file.slice(offset, offset + chunkSize).arrayBuffer();
        const append = offset > 0 ? 1 : 0;
        const url = `${base()}/content?path=${encodeURIComponent(target)}&append=${append}&mode=644&create_dir=1`;
        const resp = await apiRaw(url, { token, method: 'PUT', body: chunk });
        if (!resp.ok) {
          error = await readError(resp);
          uploading = '';
          return;
        }
        offset += chunk.byteLength;
        uploading = `${fmtSize(offset)} / ${fmtSize(file.size)}`;
        if (file.size === 0) break;
      }
      uploading = '';
      notice = `已上传 ${target} (${fmtSize(file.size)})`;
      load();
    } catch (e) {
      error = String(e);
      uploading = '';
    }
  }
</script>

{#if !device}
  <p class="muted">选择左侧设备</p>
{:else}
  <div class="files-toolbar">
    <input
      class="path-input"
      bind:value={path}
      on:keydown={(e) => e.key === 'Enter' && submitPath()}
      placeholder="/path/to/dir"
    />
    <button type="button" on:click={submitPath} disabled={loading}>打开</button>
    <button type="button" class="secondary" on:click={() => go(parentPath(path))} disabled={path === '/' || loading}>上级</button>
    <button type="button" class="secondary" on:click={() => go('/')} disabled={path === '/' || loading}>根目录</button>
    <button type="button" class="secondary" on:click={load} disabled={loading}>刷新</button>
    <button type="button" class="secondary" on:click={() => uploadInput?.click()} disabled={!!uploading}>
      {uploading ? `上传中 ${uploading}` : '上传'}
    </button>
    <input type="file" bind:this={uploadInput} on:change={uploadChosen} style="display:none" />
  </div>
  {#if error}
    <p class="error">{error}</p>
  {/if}
  {#if notice}
    <p class="notice">{notice}</p>
  {/if}

  <div class="file-table">
    <table>
      <thead>
        <tr>
          <th>名称</th>
          <th>类型</th>
          <th>大小</th>
          <th>权限</th>
          <th>修改时间</th>
          <th></th>
        </tr>
      </thead>
      <tbody>
        {#if entries.length === 0 && !loading}
          <tr><td colspan="6" class="muted">空目录</td></tr>
        {/if}
        {#each entries as e (e.name)}
          <tr>
            <td>
              {#if e.kind === 'dir'}
                <button type="button" class="link-btn" on:click={() => go(joinPath(path, e.name))}>{e.name}/</button>
              {:else}
                <span>{e.name}</span>
              {/if}
            </td>
            <td>{e.kind}</td>
            <td>{e.kind === 'dir' ? '—' : fmtSize(e.size)}</td>
            <td><code>{e.mode}</code></td>
            <td>{fmtTime(e.mtime ? new Date(e.mtime * 1000).toISOString() : '')}</td>
            <td class="row-actions">
              {#if e.kind === 'file'}
                <button type="button" class="secondary" on:click={() => downloadFile(e)}>下载</button>
                <button type="button" class="secondary" on:click={() => previewFile(e)}>预览</button>
              {/if}
              <button type="button" class="secondary danger" on:click={() => deleteEntry(e)}>删除</button>
            </td>
          </tr>
        {/each}
      </tbody>
    </table>
    {#if truncated}
      <p class="muted">目录项过多，仅显示前一部分</p>
    {/if}
  </div>

  {#if preview}
    <div class="preview">
      <header>
        <strong>{preview.path}</strong>
        <span class="muted">{preview.partial ? '前 64 KB' : '完整'} · {fmtSize(preview.size)}</span>
        <button type="button" class="secondary" on:click={() => (preview = null)}>关闭</button>
      </header>
      <pre class="result">{preview.text}</pre>
    </div>
  {/if}
{/if}
