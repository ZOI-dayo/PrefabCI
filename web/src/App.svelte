<script>
  import { onMount, onDestroy } from 'svelte';
  import { fmtTime, fmtDur, safeUrl, PLAT_LABELS } from './lib/format.js';
  import ProgressBar from './components/ProgressBar.svelte';
  import LogViewer from './components/LogViewer.svelte';

  function parseHash() {
    const h = location.hash || '#/';
    let m = h.match(/^#\/repo\/([^/]+\/[^/]+)\/run\/(\d+)/);
    if (m) return { view: 'detail', repo: m[1], run: m[2] };
    m = h.match(/^#\/repo\/([^/]+\/[^/]+)/);
    if (m) return { view: 'repo', repo: m[1], run: '' };
    return { view: 'overview', repo: '', run: '' };
  }

  let route = $state(parseHash());
  let wsStatus = $state('connecting ws...');
  let nowMs = $state(Date.now());

  let overview = $state({ repos: [], active_builds: [] });
  let repoData = $state(null);
  let wsError = $state('');

  let currentPlatform = $state('');
  let levelFilter = $state('all');
  let searchQuery = $state('');
  let autoScroll = $state(true);
  let logMessages = $state.raw([]);
  let logMetaText = $state('-');
  let logMatchInfo = $state('');

  let ws = null;
  let wsReady = false;
  let reconnectTimer = null;
  let reconnectDelay = 2000;
  let clockTimer = null;

  let detailRun = $derived(
    route.view === 'detail' && repoData?.runs
      ? repoData.runs.find((r) => String(r.run_number) === String(route.run)) || null
      : null
  );

  let repoRunningRun = $derived(
    repoData?.runs ? repoData.runs.find((r) => r.status === 'running') || null : null
  );

  function sendSubscribe() {
    if (!wsReady || !ws) return;
    ws.send(
      JSON.stringify({
        type: 'subscribe',
        view: route.view,
        repo: route.repo,
        run: route.run,
        platform: currentPlatform,
        level: levelFilter,
        q: searchQuery,
      })
    );
  }

  let nextMsgUid = 1;
  function tagMessages(list) {
    return (list || []).map((m) => ({ ...m, _uid: nextMsgUid++ }));
  }

  let hasActive = $derived(
    (overview?.active_builds?.length || 0) > 0 ||
      (repoData?.runs || []).some((r) => r.status === 'running')
  );

  let providerLabel = $derived(
    (repoData?.provider || overview?.provider) === 'github' ? 'GitHub' : 'Gitea'
  );

  $effect(() => {
    clearInterval(clockTimer);
    if (hasActive) {
      nowMs = Date.now();
      clockTimer = setInterval(() => {
        nowMs = Date.now();
      }, 500);
    }
    return () => clearInterval(clockTimer);
  });

  function connectWS() {
    const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
    ws = new WebSocket(`${proto}//${location.host}/api/ws`);
    ws.onopen = () => {
      wsReady = true;
      reconnectDelay = 2000;
      wsError = '';
      wsStatus = 'ws connected';
      sendSubscribe();
    };
    ws.onmessage = (ev) => {
      try {
        const msg = JSON.parse(ev.data);
        wsStatus = 'ws live · ' + new Date().toLocaleTimeString('ja-JP', { hour12: false });
        if (msg.type === 'error') {
          wsError = msg.error || 'Unknown error';
        } else if (msg.type === 'overview' && route.view === 'overview') {
          wsError = '';
          overview = msg.data;
        } else if (msg.type === 'status' && route.view !== 'overview') {
          if (msg.data?.repo !== route.repo) return;
          wsError = '';
          repoData = msg.data;
          if (route.view === 'detail') {
            const run = (msg.data.runs || []).find((r) => String(r.run_number) === String(route.run));
            const logs = run?.logs || [];
            if (logs.length && (!currentPlatform || !logs.includes(currentPlatform))) {
              const actPlat = msg.data.active?.platform;
              currentPlatform = actPlat && logs.includes(actPlat) ? actPlat : logs[0];
              sendSubscribe();
            }
          }
        } else if (msg.type === 'log_snapshot' && route.view === 'detail') {
          const d = msg.data;
          if (d?.repo !== route.repo || String(d?.run_number) !== String(route.run)) return;
          if (currentPlatform && d?.platform !== currentPlatform) return;
          logMessages = tagMessages(d.messages);
          const kb = Math.round((d.total_bytes || 0) / 1024);
          logMetaText = `${PLAT_LABELS[d.platform] || d.platform} · ${kb} KB`;
          logMatchInfo = d.truncated
            ? `${d.total_matches} matches (showing latest 500)`
            : `${d.total_matches} messages`;
        } else if (msg.type === 'log_append' && route.view === 'detail') {
          const d = msg.data;
          if (d?.repo !== route.repo || String(d?.run_number) !== String(route.run)) return;
          if (d.platform === currentPlatform && levelFilter === 'all' && !searchQuery) {
            const combined = logMessages.concat(tagMessages(d.messages));
            logMessages = combined.length > 1500 ? combined.slice(-1500) : combined;
            const kb = Math.round((d.total_bytes || 0) / 1024);
            logMetaText = `${PLAT_LABELS[d.platform] || d.platform} · ${kb} KB`;
            logMatchInfo = `${logMessages.length} messages`;
          }
        }
      } catch (_) {}
    };
    ws.onclose = () => {
      wsReady = false;
      wsStatus = `ws reconnecting (${Math.round(reconnectDelay / 1000)}s)...`;
      reconnectTimer = setTimeout(connectWS, reconnectDelay);
      reconnectDelay = Math.min(reconnectDelay * 2, 30000);
    };
    ws.onerror = () => {
      try { ws.close(); } catch (_) {}
    };
  }

  function onHashChange() {
    const prevRepo = route.repo;
    route = parseHash();
    if (route.repo !== prevRepo || route.view === 'overview') {
      repoData = null;
    }
    wsError = '';
    currentPlatform = '';
    levelFilter = 'all';
    searchQuery = '';
    logMessages = [];
    logMetaText = '-';
    logMatchInfo = '';
    sendSubscribe();
  }

  function rowKeyNav(e, hash) {
    if (e.key === 'Enter' || e.key === ' ') {
      e.preventDefault();
      location.hash = hash;
    }
  }

  onMount(() => {
    window.addEventListener('hashchange', onHashChange);
    connectWS();
  });

  onDestroy(() => {
    window.removeEventListener('hashchange', onHashChange);
    clearInterval(clockTimer);
    clearTimeout(reconnectTimer);
    if (ws) {
      ws.onclose = null;
      ws.onerror = null;
      try { ws.close(); } catch (_) {}
    }
  });
</script>

<div class="wrap">
  <header>
    <div class="brand">
      <h1><a href="#/" style="color:inherit;text-decoration:none;">PrefabCI</a></h1>
      {#if route.view !== 'overview'}
        <nav class="breadcrumb mono">
          <span>/</span>
          <a href="#/">All Repos</a>
          <span>/</span>
          {#if route.view === 'repo'}
            <span>{route.repo}</span>
          {:else}
            <a href="#/repo/{route.repo}">{route.repo}</a>
            <span>/</span>
            <span>Run #{route.run}</span>
          {/if}
        </nav>
      {/if}
    </div>
    <span class="header-meta mono">{wsStatus}</span>
  </header>

  {#if route.view === 'overview'}
    <section>
      <div class="section-head">
        <h2>Active Builds</h2>
        <span class="count mono">{overview.active_builds?.length || 0}</span>
      </div>
      {#if !overview.active_builds?.length}
        <div class="card">
          <div class="status-left">
            <span class="dot dot-success"></span>
            <span class="mono">All runners idle</span>
          </div>
        </div>
      {:else}
        {#each overview.active_builds as b}
          <div class="card" style="margin-bottom: 10px;">
            <div class="status-top">
              <div class="status-left">
                <span class="dot dot-running"></span>
                <strong>{b.repo}</strong>
                <span class="mono muted">
                  #{b.run_number} · {b.branch} @ {b.sha} · {fmtDur(b.started_at, null, true, nowMs)}
                </span>
              </div>
              <a class="btn btn-primary" href="#/repo/{b.repo}/run/{b.run_number}">View Build →</a>
            </div>
            <ProgressBar progress={b.progress} />
          </div>
        {/each}
      {/if}
    </section>

    <section>
      <div class="section-head">
        <h2>Repositories</h2>
        <span class="count mono">{overview.repos?.length || 0}</span>
      </div>
      <div class="table-wrap">
        <table>
          <thead>
            <tr>
              <th>Repository</th>
              <th>Latest Build</th>
              <th>Commit / Branch</th>
              <th>Previews</th>
              <th>Downloads</th>
              <th class="text-right">Open</th>
            </tr>
          </thead>
          <tbody>
            {#if !overview.repos?.length}
              <tr><td colspan="6" class="muted">No repositories discovered.</td></tr>
            {:else}
              {#each overview.repos as r}
                {@const lat = r.latest}
                <tr
                  class="clickable"
                  tabindex="0"
                  onclick={() => (location.hash = `#/repo/${r.repo}`)}
                  onkeydown={(e) => rowKeyNav(e, `#/repo/${r.repo}`)}
                >
                  <td><strong>{r.repo}</strong></td>
                  <td>
                    {#if lat}
                      <span class="badge badge-zinc">
                        <span class="dot dot-{lat.status}"></span>
                        #{lat.run_number} {lat.status}
                      </span>
                    {:else}
                      <span class="muted">-</span>
                    {/if}
                  </td>
                  <td>
                    {#if lat}
                      <span class="mono">{lat.sha} · {lat.branch}</span>
                    {:else}
                      <span class="muted">-</span>
                    {/if}
                  </td>
                  <td>
                    {#if r.main_webgl}
                      <a class="btn btn-outline" href={safeUrl(r.main_webgl.url)} onclick={(e) => e.stopPropagation()}>Play WebGL</a>
                    {:else}
                      <span class="muted">{r.webgl_count || 0}</span>
                    {/if}
                  </td>
                  <td class="mono">{r.download_count || 0}</td>
                  <td class="col-action">
                    <a class="btn btn-outline" href="#/repo/{r.repo}">History →</a>
                  </td>
                </tr>
              {/each}
            {/if}
          </tbody>
        </table>
      </div>
    </section>
  {:else if route.view === 'repo'}
    <section>
      <div class="section-head">
        <h2>Runner Status</h2>
        <span class="count mono">{route.repo}</span>
      </div>
      <div class="card">
        {#if repoRunningRun}
          <div class="status-top">
            <div class="status-left">
              <span class="dot dot-running"></span>
              <span class="mono">
                Running #{repoRunningRun.run_number} ({repoRunningRun.branch} @ {repoRunningRun.sha}) · {fmtDur(repoRunningRun.started_at, null, true, nowMs)}
              </span>
            </div>
            <a class="btn btn-primary" href="#/repo/{route.repo}/run/{repoRunningRun.run_number}">View Build →</a>
          </div>
          <ProgressBar progress={repoRunningRun.progress} />
        {:else if repoData?.runs?.length}
          {@const lat = repoData.runs[0]}
          <div class="status-top">
            <div class="status-left">
              <span class="dot dot-{lat.status}"></span>
              <span class="mono">Idle · Last #{lat.run_number} ({lat.status}) on {lat.branch} @ {lat.sha}</span>
            </div>
            <a class="btn btn-outline" href="#/repo/{route.repo}/run/{lat.run_number}">Last Build →</a>
          </div>
        {:else}
          <div class="status-left"><span class="dot"></span><span class="mono">Idle · No runs</span></div>
        {/if}
      </div>
    </section>

    <section>
      <div class="section-head">
        <h2>WebGL Previews</h2>
        <span class="count mono">{repoData?.webgl_previews?.length || 0}</span>
      </div>
      {#if !repoData?.webgl_previews?.length}
        <div class="empty">No WebGL builds deployed.</div>
      {:else}
        <div class="table-wrap">
          <table>
            <thead>
              <tr><th>Ref</th><th>Title / Branch</th><th>Commit</th><th>Updated</th><th class="text-right">Preview</th></tr>
            </thead>
            <tbody>
              {#each repoData.webgl_previews as x}
                {@const isPr = x.kind === 'pr' && x.pr_number}
                <tr>
                  <td class="col-ref">
                    <span class="badge {isPr ? 'badge-zinc' : 'badge-solid'}">{isPr ? `#${x.pr_number}` : (x.branch || x._dir)}</span>
                    {#if x.compression}<span class="tag">{x.compression.toUpperCase()}</span>{/if}
                  </td>
                  <td>
                    <div class="row-title">{x.title || x._dir}</div>
                    <div class="row-sub mono">{x.branch || '-'}</div>
                  </td>
                  <td class="col-sha mono">{(x.commit || '-').slice(0, 7)}</td>
                  <td class="col-time mono">{fmtTime(x.updated_at)}</td>
                  <td class="col-action"><a class="btn btn-primary" href={safeUrl(x.url || '/')}>Open</a></td>
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      {/if}
    </section>

    <section>
      <div class="section-head">
        <h2>Desktop Downloads</h2>
        <span class="count mono">{repoData?.downloads?.length || 0}</span>
      </div>
      {#if !repoData?.downloads?.length}
        <div class="empty">No desktop builds deployed.</div>
      {:else}
        <div class="table-wrap">
          <table>
            <thead><tr><th>Ref</th><th>Commit</th><th>Updated</th><th>Artifacts</th></tr></thead>
            <tbody>
              {#each repoData.downloads as x}
                <tr>
                  <td class="col-ref"><span class="badge badge-zinc">{x.ref || x._dir}</span></td>
                  <td class="col-sha mono">{(x.commit || '-').slice(0, 7)}</td>
                  <td class="col-time mono">{fmtTime(x.updated_at)}</td>
                  <td>
                    <div class="btn-group">
                      {#each x.files || [] as f}
                        <a class="btn btn-outline" href={safeUrl(f.url)}>{f.label || f.name} <span class="muted">{f.size || ''}</span></a>
                      {/each}
                    </div>
                  </td>
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      {/if}
    </section>

    <section>
      <div class="section-head">
        <h2>Build History</h2>
        <span class="count mono">{repoData?.runs?.length || 0}</span>
      </div>
      <div class="table-wrap">
        <table>
          <thead>
            <tr><th>Run</th><th>Status</th><th>Ref / Title</th><th>Commit</th><th>Duration</th><th>Artifacts</th></tr>
          </thead>
          <tbody>
            {#if !repoData?.runs?.length}
              <tr><td colspan="6" class="muted">No runs found.</td></tr>
            {:else}
              {#each repoData.runs as r}
                <tr
                  class="clickable"
                  tabindex="0"
                  onclick={() => (location.hash = `#/repo/${route.repo}/run/${r.run_number}`)}
                  onkeydown={(e) => rowKeyNav(e, `#/repo/${route.repo}/run/${r.run_number}`)}
                >
                  <td class="mono">#{r.run_number}</td>
                  <td>
                    <span class="badge badge-zinc"><span class="dot dot-{r.status}"></span>{r.status}</span>
                    {#if r.error_count > 0}<span class="badge badge-err">{r.error_count} err</span>{/if}
                    {#if r.warning_count > 0}<span class="badge badge-warn">{r.warning_count} warn</span>{/if}
                  </td>
                  <td>
                    <div class="row-title">{r.title || r.workflow || '-'}</div>
                    <div class="row-sub mono">{r.branch || '-'} · {r.event || '-'}</div>
                  </td>
                  <td class="mono">{r.sha || '-'}</td>
                  <td class="mono">{fmtDur(r.started_at, r.updated_at, r.status === 'running', nowMs)}</td>
                  <td>
                    {#if r.artifacts?.length}
                      <div class="btn-group">
                        {#each r.artifacts as a}
                          <a class="btn btn-outline" href={safeUrl(a.url)} onclick={(e) => e.stopPropagation()}>
                            {a.label || a.name} <span class="muted">{a.size || ''}</span>
                          </a>
                        {/each}
                      </div>
                    {:else}
                      <span class="muted">-</span>
                    {/if}
                  </td>
                </tr>
              {/each}
            {/if}
          </tbody>
        </table>
      </div>
    </section>
  {:else if route.view === 'detail'}
    <section>
      <div class="section-head">
        <button class="btn btn-outline" type="button" onclick={() => (location.hash = `#/repo/${route.repo}`)}>← Repository</button>
        {#if detailRun?.url}
          <a class="btn btn-outline" href={safeUrl(detailRun.url)} target="_blank" rel="noreferrer">Open in {providerLabel} ↗</a>
        {/if}
      </div>
      <div class="card">
        {#if detailRun}
          <div class="status-top">
            <div class="status-left">
              <span class="dot dot-{detailRun.status}"></span>
              <strong style="font-size: 15px;">{route.repo} · Run #{detailRun.run_number}</strong>
              <span class="badge badge-zinc">{detailRun.status}</span>
              {#if detailRun.error_count > 0}<span class="badge badge-err">{detailRun.error_count} errors</span>{/if}
              {#if detailRun.warning_count > 0}<span class="badge badge-warn">{detailRun.warning_count} warnings</span>{/if}
            </div>
            <div class="btn-group">
              {#each detailRun.artifacts || [] as a}
                <a class="btn btn-outline" href={safeUrl(a.url)}>{a.label || a.name} <span class="muted">{a.size || ''}</span></a>
              {/each}
            </div>
          </div>

          {#if detailRun.status === 'running'}
            <ProgressBar progress={detailRun.progress} />
          {/if}

          <div class="detail-grid">
            <div><div class="kv-label">Title</div><div class="kv-val">{detailRun.title || '-'}</div></div>
            <div><div class="kv-label">Branch / Event</div><div class="kv-val mono">{detailRun.branch} · {detailRun.event}</div></div>
            <div><div class="kv-label">Commit SHA</div><div class="kv-val mono">{detailRun.sha}</div></div>
            <div><div class="kv-label">Started</div><div class="kv-val mono">{fmtTime(detailRun.started_at)}</div></div>
            <div><div class="kv-label">Updated</div><div class="kv-val mono">{fmtTime(detailRun.updated_at)}</div></div>
            <div><div class="kv-label">Duration</div><div class="kv-val mono">{fmtDur(detailRun.started_at, detailRun.updated_at, detailRun.status === 'running', nowMs)}</div></div>
          </div>
        {:else if wsError}
          <span class="muted">{wsError}</span>
        {:else if repoData}
          <span class="muted">Run #{route.run} not found in recent runs.</span>
        {:else}
          <span class="muted">Loading Run #{route.run}...</span>
        {/if}
      </div>
    </section>

    <section>
      <div class="section-head">
        <h2>Platform Breakdown</h2>
        <span class="count mono">Click row to inspect log</span>
      </div>
      <div class="table-wrap">
        <table>
          <thead>
            <tr><th>Platform</th><th>Status</th><th>Log Size</th><th>Errors</th><th>Warnings</th></tr>
          </thead>
          <tbody>
            {#if !detailRun?.logs?.length}
              <tr><td colspan="5" class="muted">No per-platform logs recorded.</td></tr>
            {:else}
              {#each detailRun.logs as plat}
                {@const s = (detailRun.log_stats || {})[plat] || {}}
                {@const isAct = detailRun.status === 'running' && repoData?.active?.platform === plat}
                <tr
                  class="clickable"
                  tabindex="0"
                  onclick={() => {
                    currentPlatform = plat;
                    logMessages = [];
                    sendSubscribe();
                  }}
                  onkeydown={(e) => {
                    if (e.key === 'Enter' || e.key === ' ') {
                      e.preventDefault();
                      currentPlatform = plat;
                      logMessages = [];
                      sendSubscribe();
                    }
                  }}
                >
                  <td><strong>{PLAT_LABELS[plat] || plat}</strong></td>
                  <td>
                    <span class="badge badge-zinc">
                      <span class="dot {isAct ? 'dot-running' : (s.errors > 0 ? 'dot-failure' : 'dot-success')}"></span>
                      {isAct ? 'running' : (s.errors > 0 ? 'errors' : 'logged')}
                    </span>
                  </td>
                  <td class="mono">{Math.round((s.bytes || 0) / 1024)} KB</td>
                  <td class="mono">{s.errors || 0}</td>
                  <td class="mono">{s.warnings || 0}</td>
                </tr>
              {/each}
            {/if}
          </tbody>
        </table>
      </div>
    </section>

    <section>
      <div class="section-head">
        <h2>Build Logs</h2>
        <span class="count mono">{logMetaText}</span>
      </div>
      <LogViewer
        logs={detailRun?.logs || []}
        logStats={detailRun?.log_stats || {}}
        activePlatform={currentPlatform}
        messages={logMessages}
        {logMetaText}
        matchInfo={logMatchInfo}
        {levelFilter}
        {searchQuery}
        {autoScroll}
        onSelectPlatform={(plat) => {
          currentPlatform = plat;
          logMessages = [];
          sendSubscribe();
        }}
        onChangeFilter={(lvl) => {
          levelFilter = lvl;
          sendSubscribe();
        }}
        onChangeSearch={(q) => {
          searchQuery = q;
          sendSubscribe();
        }}
        onToggleAutoScroll={() => (autoScroll = !autoScroll)}
      />
    </section>
  {/if}
</div>
