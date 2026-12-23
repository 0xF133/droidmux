<script>
  export let devices = [];
  export let selectedId = '';
  export let checkedIds = [];
  export let onSelect = () => {};
  export let onToggle = () => {};
</script>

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
        on:change={() => onToggle(d.device_id)}
        title="选择用于群发"
      />
      <button class="device" on:click={() => onSelect(d.device_id)}>
        <span class="dot" class:online={d.online}></span>
        <span class="dev-main">
          <strong>{d.device_id}</strong>
          <small>{d.model || 'unknown'} · {d.status || (d.online ? 'online' : 'offline')}</small>
        </span>
      </button>
    </div>
  {/each}
</div>
