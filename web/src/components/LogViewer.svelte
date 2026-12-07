<script>
  import { onDestroy } from 'svelte';
  import { PLAT_LABELS, splitHighlight } from '../lib/format.js';

  let {
    logs = [],
    logStats = {},
    activePlatform = '',
    messages = [],
    logMetaText = '-',
    matchInfo = '',
    levelFilter = 'all',
    searchQuery = '',
    autoScroll = true,
    onSelectPlatform,
    onChangeFilter,
    onChangeSearch,
    onToggleAutoScroll,
  } = $props();

  let openDetails = $state({});
  let scrollEl = $state(null);
  let searchDraft = $state('');
  let debounceTimer = null;
  let ignoreNextScroll = false;

  $effect(() => {
    searchDraft = searchQuery;
  });

  $effect(() => {
    activePlatform;
    openDetails = {};
  });

  onDestroy(() => {
    clearTimeout(debounceTimer);
  });

  function handleSearchInput(e) {
    searchDraft = e.target.value;
    clearTimeout(debounceTimer);
    debounceTimer = setTimeout(() => {
      onChangeSearch?.(searchDraft.trim());
    }, 180);
  }

  function toggleDetails(id) {
    openDetails = { ...openDetails, [id]: !openDetails[id] };
  }

  $effect(() => {
    messages;
    if (scrollEl && autoScroll && levelFilter === 'all' && !searchQuery) {
      ignoreNextScroll = true;
      scrollEl.scrollTop = scrollEl.scrollHeight;
      requestAnimationFrame(() => {
        ignoreNextScroll = false;
      });
    }
  });

  function handleScroll() {
    if (ignoreNextScroll || !scrollEl || !autoScroll) return;
    const distanceFromBottom = scrollEl.scrollHeight - scrollEl.scrollTop - scrollEl.clientHeight;
    if (distanceFromBottom > 32) {
      onToggleAutoScroll?.();
    }
  }
</script>

<div class="log-panel">
  <div class="tabs" role="tablist" aria-label="Build platforms">
    {#if !logs.length}
      <span class="muted" style="padding: 8px 4px;">No logs available.</span>
    {:else}
      {#each logs as plat}
        {@const st = logStats[plat] || {}}
        <button
          class="tab"
          class:active={plat === activePlatform}
          role="tab"
          aria-selected={plat === activePlatform}
          type="button"
          onclick={() => onSelectPlatform?.(plat)}
        >
          {PLAT_LABELS[plat] || plat}
          {#if st.errors > 0}
            <span class="badge badge-err" style="padding: 0 5px; font-size: 10px;">{st.errors}</span>
          {:else if st.warnings > 0}
            <span class="badge badge-warn" style="padding: 0 5px; font-size: 10px;">{st.warnings}</span>
          {/if}
        </button>
      {/each}
    {/if}
  </div>

  <div class="log-toolbar">
    <div class="btn-group">
      <input
        type="search"
        aria-label="Search logs"
        placeholder="Search logs..."
        value={searchDraft}
        oninput={handleSearchInput}
      />
      {#each [['all', 'All'], ['error', 'Errors only'], ['warn', 'Warnings+']] as [val, label]}
        <button
          class="btn btn-outline"
          class:active={levelFilter === val}
          type="button"
          onclick={() => onChangeFilter?.(val)}
        >
          {label}
        </button>
      {/each}
    </div>
    <div class="btn-group">
      <span class="muted mono">{matchInfo}</span>
      <button
        class="btn btn-outline"
        class:active={autoScroll}
        type="button"
        onclick={() => onToggleAutoScroll?.()}
      >
        Auto-scroll
      </button>
    </div>
  </div>

  <div class="log-table-wrap" bind:this={scrollEl} onscroll={handleScroll}>
    <table class="log-table">
      <thead>
        <tr>
          <th>Time</th>
          <th>Level</th>
          <th>Message</th>
        </tr>
      </thead>
      <tbody>
        {#if !messages.length}
          <tr><td colspan="3" class="muted">No matching log messages.</td></tr>
        {:else}
          {#each messages as m, idx (m._uid ?? m.id ?? idx)}
            {@const itemKey = m._uid ?? m.id ?? idx}
            <tr class:row-error={m.level === 'error'} class:row-warn={m.level === 'warn'}>
              <td class="log-ts">{m.ts || '-'}</td>
              <td class="log-lvl">
                <span class="lvl-pill lvl-{m.level}">{m.level.toUpperCase()}</span>
              </td>
              <td class="log-msg">
                {#each splitHighlight(m.text, searchQuery) as part}
                  {#if part.match}<mark>{part.text}</mark>{:else}{part.text}{/if}
                {/each}
                {#if m.details?.length}
                  <div>
                    <button
                      class="details-toggle"
                      type="button"
                      onclick={() => toggleDetails(itemKey)}
                    >
                      {openDetails[itemKey] ? '▼' : '▶'} {m.details.length} detail line(s)
                    </button>
                    {#if openDetails[itemKey]}
                      <div class="details-box">
                        {#each splitHighlight(m.details.join('\n'), searchQuery) as part}
                          {#if part.match}<mark>{part.text}</mark>{:else}{part.text}{/if}
                        {/each}
                      </div>
                    {/if}
                  </div>
                {/if}
              </td>
            </tr>
          {/each}
        {/if}
      </tbody>
    </table>
  </div>
</div>
