<script>
  let { progress } = $props();
</script>

{#if progress}
  <div class="progress-wrap">
    <div class="progress-track">
      <div class="progress-fill" style="width: {progress.percent}%"></div>
    </div>
    <div class="progress-steps">
      <div class="step-pills">
        {#each progress.steps || [] as st}
          <span class="step-pill {st.status}">
            {#if st.status === 'done'}✓ {:else if st.status === 'active'}● {/if}{st.label}
          </span>
        {/each}
      </div>
      <span class="mono">
        {progress.percent}%{#if progress.sub_label} · {progress.sub_label}{/if}
      </span>
    </div>
  </div>
{/if}
