'use strict';
const $ = (s) => document.querySelector(s);
const root = $('#app');
const esc = (s) => String(s).replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));

const state = { user: '', view: 'home', path: '', timer: null, apps: [], networkHistory: [] };

async function api(method, url, body, raw) {
  const opts = { method, credentials: 'same-origin', headers: { 'X-Requested-With': 'nook' } };
  if (body instanceof FormData) opts.body = body;
  else if (body !== undefined) { opts.body = JSON.stringify(body); opts.headers['Content-Type'] = 'application/json'; }
  const res = await fetch(url, opts);
  if (res.status === 401 && !url.startsWith('/api/auth/')) { boot(); throw new Error('Signed out.'); }
  if (!res.ok) {
    let msg = res.statusText;
    try { msg = (await res.json()).error || msg; } catch (_) {}
    throw new Error(msg);
  }
  return raw ? res.text() : res.json();
}

function toast(msg) {
  const t = $('#toast');
  t.textContent = msg; t.classList.add('show');
  clearTimeout(toast.t); toast.t = setTimeout(() => t.classList.remove('show'), 3200);
}

const fmtBytes = (n) => {
  if (!n) return '0 B';
  const u = ['B', 'KB', 'MB', 'GB', 'TB']; let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return (n >= 100 || i === 0 ? n.toFixed(0) : n.toFixed(1)) + ' ' + u[i];
};
const fmtUptime = (s) => {
  const d = Math.floor(s / 86400), h = Math.floor(s % 86400 / 3600), m = Math.floor(s % 3600 / 60);
  return d ? `${d}d ${h}h` : h ? `${h}h ${m}m` : `${m}m`;
};
const pct = (a, b) => (b ? Math.min(100, Math.round(100 * a / b)) : 0);
const gauge = (p) => `<div class="gauge"><i class="${p > 90 ? 'crit' : p > 75 ? 'hot' : ''}" style="width:${p}%"></i></div>`;

/* ---------- auth ---------- */
async function boot() {
  clearInterval(state.timer);
  const s = await fetch('/api/auth/status', { credentials: 'same-origin' }).then((r) => r.json());
  if (s.logged_in) { state.user = s.user; renderShell(); return; }
  renderAuth(s.setup_needed);
}

function renderAuth(setup) {
  root.innerHTML = `<div class="auth"><form id="authForm">
    <h1>${setup ? 'Set up Nook' : 'Sign in'}</h1>
    <p class="sub" style="margin:0">${setup ? 'Create the first account. It can manage everything on this server.' : 'Welcome back.'}</p>
    <label>Username<input type="text" name="username" autocomplete="username" required autofocus></label>
    <label>Password<input type="password" name="password" autocomplete="${setup ? 'new-password' : 'current-password'}" minlength="${setup ? 8 : 1}" required></label>
    <div class="err" id="authErr"></div>
    <button class="btn primary" type="submit">${setup ? 'Create account' : 'Sign in'}</button>
  </form></div>`;
  $('#authForm').addEventListener('submit', async (e) => {
    e.preventDefault();
    const f = new FormData(e.target);
    try {
      const result = await api('POST', setup ? '/api/auth/setup' : '/api/auth/login', { username: f.get('username'), password: f.get('password') });
      boot();
      if (result.samba_warning) toast(result.samba_warning);
    } catch (err) { $('#authErr').textContent = err.message; }
  });
}

/* ---------- shell ---------- */
const NAV = [
  ['home', '⌂', 'Home'], ['containers', '▣', 'Containers'], ['store', '▦', 'App store'],
  ['compose', '▤', 'Compose'], ['storage', '◉', 'Storage'],
];

function renderShell() {
  root.innerHTML = `<div class="shell">
    <nav class="rail" aria-label="Main">
      <div class="brand"><svg viewBox="0 0 32 32" aria-hidden="true"><rect width="32" height="32" rx="10" fill="#4778ef"/><path d="M7 15.5 16 8l9 7.5V25h-6v-7h-6v7H7z" fill="#fff"/></svg><span>Nook<small>HOME SERVER</small></span></div>
      <div class="nav-caption">WORKSPACE</div>
      ${NAV.map(([k, icon, label]) => `<button class="nav" data-nav="${k}" title="${label}" aria-label="${label}"><span class="nav-icon" aria-hidden="true">${icon}</span><span class="nav-label">${label}</span></button>`).join('')}
      <div class="spacer"></div>
      <div class="who"><span class="avatar">${esc(state.user.slice(0, 1).toUpperCase())}</span><span><small>Signed in as</small><b>${esc(state.user)}</b></span></div>
      <button class="nav signout" data-act="logout"><span class="nav-icon" aria-hidden="true">↪</span><span class="nav-label">Sign out</span></button>
    </nav>
    <div class="workspace">
      <header class="topbar"><div class="topbar-status"><i class="online-dot"></i><span>Nook is running</span></div><div class="topbar-hint">Your home, at a glance</div></header>
      <main id="main"></main>
    </div>
  </div>`;
  go(state.view);
}

function go(view) {
  state.view = view;
  clearInterval(state.timer);
  document.querySelectorAll('[data-nav]').forEach((b) => b.removeAttribute('aria-current'));
  document.querySelectorAll('[data-nav]').forEach((b) => { if (b.dataset.nav === view) b.setAttribute('aria-current', 'page'); });
  ({ home: viewHome, containers: viewContainers, store: viewStore, compose: viewCompose, storage: viewStorage, files: viewFiles })[view]();
}

const main = () => $('#main');
const showError = (e) => { main().innerHTML = `<div class="empty"><b>Something went wrong.</b><br>${esc(e.message)}</div>`; };

/* ---------- home ---------- */
async function viewHome() {
  state.networkHistory = [];
  main().innerHTML = `<div class="head home-head">
      <div><div class="eyebrow">YOUR HOME SERVER</div><h1>Welcome home, ${esc(state.user)}</h1><div class="hostline"><i class="online-dot"></i><span id="host">Loading server...</span></div></div>
      <button class="btn" type="button" data-act="nook-update">↻ Update Nook</button>
    </div>
    <div id="band"></div><div id="networkGraph"></div><div id="meta" class="meta"></div>
    <div class="section-heading"><div><h2>Applications</h2><p class="sub">Your services, ready when you are.</p></div><button class="btn" data-nav="store">Browse app store</button></div>
    <div id="tiles"></div>`;
  const filesTile = `<button type="button" class="tile app-tile files-app" data-nav="files" aria-label="Open the preinstalled Files app">
    <div class="app-tile-top"><span class="app-icon">📁</span><span class="preinstalled-label">PREINSTALLED</span></div>
    <span class="nm">Files</span><span class="sub">Browse and manage your storage</span>
    <span class="st"><i class="dot running"></i>Ready</span>
  </button>`;
  try { state.apps = await api('GET', '/api/apps'); } catch (_) { state.apps = []; }
  const refreshStats = async () => {
    try {
      const s = await api('GET', '/api/stats');
      $('#host').textContent = s.hostname || 'Home';
      const mp = pct(s.mem_used, s.mem_total);
      const swapPercent = pct(s.swap_used, s.swap_total);
      const cores = (Array.isArray(s.cpu_cores) ? s.cpu_cores : []).slice().sort((a, b) => a.core - b.core);
      const disks = (Array.isArray(s.disks) ? s.disks : []).slice().sort((a, b) => a.mount.localeCompare(b.mount));
      $('#band').innerHTML = `<div class="band">
        <div class="metric-card"><div class="metric-top"><span class="metric-icon cpu">◌</span><span class="k">Processor</span></div><div class="v">${Math.round(s.cpu_percent)}<small>% overall</small></div>${gauge(Math.round(s.cpu_percent))}
          <div class="cpu-core-list">${cores.map((cpu) => `<div class="cpu-core"><span>Core ${cpu.core}</span>${gauge(Math.round(cpu.percent))}<b>${Math.round(cpu.percent)}%</b></div>`).join('')}</div>
        </div>
        <div class="metric-card"><div class="metric-top"><span class="metric-icon memory">▥</span><span class="k">Memory</span></div><div class="v">${fmtBytes(s.mem_used)} <small>of ${fmtBytes(s.mem_total)}</small></div>${gauge(mp)}
          <div class="memory-swap"><div class="disk-usage-label"><span>Swap</span><b>${swapPercent}%</b></div>
            <div class="disk-usage-detail">${fmtBytes(s.swap_used)} used <span>of ${fmtBytes(s.swap_total)}</span></div>${gauge(swapPercent)}</div>
        </div>
        <div class="metric-card disk-summary"><div class="metric-top"><span class="metric-icon storage">◫</span><span class="k">Disk usage</span></div>
          <div class="disk-usage-list">${disks.length ? disks.map((disk) => {
            const used = pct(disk.used, disk.total);
            return `<div class="disk-usage-row"><div class="disk-usage-label"><span title="${esc(disk.mount)}">${esc(disk.mount)}</span><b>${used}%</b></div>
              <div class="disk-usage-detail">${fmtBytes(disk.used)} used <span>of ${fmtBytes(disk.total)}</span></div>${gauge(used)}</div>`;
          }).join('') : '<div class="disk-empty">No supported disks detected.</div>'}</div>
        </div>
      </div>`;
      $('#networkGraph').innerHTML = renderNetworkGraph(s.rx_per_sec, s.tx_per_sec);
      $('#meta').innerHTML = [
        `Up ${fmtUptime(s.uptime_seconds)}`,
        s.load.length ? `Load ${s.load.map((n) => n.toFixed(2)).join(' ')}` : '',
        s.temp_c != null ? `${s.temp_c.toFixed(0)}°C` : '',
      ].filter(Boolean).map((t) => `<span>${esc(t)}</span>`).join('');
    } catch (e) { /* keep last values */ }
  };
  const refreshTiles = async () => {
    try {
      const list = await api('GET', '/api/containers?resources=1');
      list.sort((a, b) => (b.state === 'running') - (a.state === 'running'));
      const seenStacks = new Set();
      const tiles = list.map((container) => {
        const app = state.apps.find((item) => item.id === container.app)
          || state.apps.find((item) => item.stack && item.compose_project === container.compose_project);
        if (!app?.stack) return tile(container);
        if (seenStacks.has(app.id)) return '';
        seenStacks.add(app.id);
        const services = list.filter((item) => item.compose_project === app.compose_project);
        const running = services.filter((item) => item.state === 'running').length;
        return tile({
          ...container,
          stack_app: app,
          stack_running: running,
          stack_services: services.length,
          state: running ? 'running' : 'exited',
          status: `${running} of ${services.length} services running`,
        });
      });
      $('#tiles').innerHTML = `<div class="tiles">${filesTile}${tiles.join('')}</div>`
        + (list.length ? '' : `<div class="empty app-empty"><b>No other apps yet.</b><br>Browse the App store to install your first service.</div>`);
    } catch (e) {
      $('#tiles').innerHTML = `<div class="tiles">${filesTile}</div><div class="empty app-empty"><b>Docker isn't reachable.</b><br>${esc(e.message)}</div>`;
    }
  };
  const tick = () => { refreshStats(); refreshTiles(); };
  tick();
  state.timer = setInterval(tick, 4000);
}

function renderNetworkGraph(rx, tx) {
  const safeRate = (value) => Number.isFinite(value) && value > 0 ? value : 0;
  const history = state.networkHistory;
  history.push({ rx: safeRate(rx), tx: safeRate(tx) });
  if (history.length > 31) history.shift();
  const maxRate = Math.max(1, ...history.map((point) => Math.max(point.rx, point.tx)));
  const left = 24, right = 616, top = 14, bottom = 132;
  const pointList = (key) => history.map((point, index) => {
    const x = left + ((index + 31 - history.length) / 30) * (right - left);
    const y = bottom - (point[key] / maxRate) * (bottom - top);
    return `${x.toFixed(1)},${y.toFixed(1)}`;
  }).join(' ');
  const last = history[history.length - 1];
  const lastX = right;
  const lastY = (value) => bottom - (value / maxRate) * (bottom - top);
  return `<section class="network-graph-card" aria-label="Network traffic">
    <div class="section-heading"><div><h2>Network traffic</h2><p class="sub">Live throughput · last 2 minutes</p></div></div>
    <svg class="network-chart" viewBox="0 0 640 164" role="img" aria-label="Download and upload rates over the last two minutes">
      <line class="network-gridline" x1="${left}" y1="${top}" x2="${right}" y2="${top}"></line>
      <line class="network-gridline" x1="${left}" y1="${(top + bottom) / 2}" x2="${right}" y2="${(top + bottom) / 2}"></line>
      <line class="network-gridline" x1="${left}" y1="${bottom}" x2="${right}" y2="${bottom}"></line>
      <polyline class="network-line download" points="${pointList('rx')}"></polyline>
      <polyline class="network-line upload" points="${pointList('tx')}"></polyline>
      <circle class="network-point download-point" cx="${lastX}" cy="${lastY(last.rx)}" r="3.5"></circle>
      <circle class="network-point upload-point" cx="${lastX}" cy="${lastY(last.tx)}" r="3.5"></circle>
      <text class="network-axis-label" x="${left}" y="154">2 min ago</text>
      <text class="network-axis-label" x="${right}" y="154" text-anchor="end">Now</text>
    </svg>
    <div class="network-legend">
      <span><i class="download-key"></i>Download <b>${fmtBytes(last.rx)}/s</b></span>
      <span><i class="upload-key"></i>Upload <b>${fmtBytes(last.tx)}/s</b></span>
    </div>
  </section>`;
}

function tile(c) {
  const app = c.stack_app || state.apps.find((item) => item.id === c.app)
    || state.apps.find((item) => item.stack && item.compose_project === c.compose_project);
  const isStack = Boolean(app?.stack);
  const displayName = app?.name || c.name;
  const ports = c.ports || [];
  const resources = c.resources;
  const monitor = c.state !== 'running' ? '' : resources
    ? `<div class="resource-monitor">
        <div class="resource-stat"><div class="resource-label"><span>CPU</span><b>${resources.cpu_available ? `${resources.cpu_percent.toFixed(1)}%` : '—'}</b></div>${gauge(resources.cpu_available ? Math.min(100, resources.cpu_percent) : 0)}</div>
        <div class="resource-stat"><div class="resource-label"><span>RAM</span><b>${resources.memory_available ? `${pct(resources.memory_usage, resources.memory_limit)}%` : '—'}</b></div>
          <div class="resource-detail">${fmtBytes(resources.memory_usage)}${resources.memory_available ? ` / ${fmtBytes(resources.memory_limit)}` : ''}</div>
          ${gauge(resources.memory_available ? pct(resources.memory_usage, resources.memory_limit) : 0)}</div>
      </div>`
    : `<div class="resource-error" title="${esc(c.resource_error || '')}">Resource metrics unavailable</div>`;
  const icon = app?.icon_url
    ? `<img class="app-icon" src="${esc(app.icon_url)}" alt="">`
    : `<span class="app-icon">${esc(app?.icon || '📦')}</span>`;
  const contents = `<div class="app-tile-top">${icon}<i class="dot ${esc(c.state)}"></i></div>
    <span class="nm">${esc(displayName)}</span><span class="sub">${esc(isStack ? `${c.stack_services || app.service_count} services · Compose stack` : c.image)}</span>${isStack ? '' : monitor}
    <span class="st"><i class="dot ${esc(c.state)}"></i>${esc(c.state === 'running' && ports.length ? 'Open on port ' + ports[0] : c.status)}</span>`;
  const webURL = app?.web_ui
    ? app.web_ui.replaceAll('{host}', location.hostname)
    : c.state === 'running' && ports.length ? `http://${location.hostname}:${ports[0]}` : '';
  const link = c.state === 'running' && webURL
    ? `<a class="app-tile-link" href="${esc(webURL)}" target="_blank" rel="noopener">${contents}</a>`
    : `<div class="app-tile-link">${contents}</div>`;
  const actions = `<div class="app-tile-actions">${isStack
    ? `<button class="btn sm" type="button" data-act="stack-start" data-id="${esc(app.id)}">Start stack</button> <button class="btn sm" type="button" data-act="stack-stop" data-id="${esc(app.id)}">Stop stack</button> <button class="btn sm" type="button" data-act="stack-restart" data-id="${esc(app.id)}">Restart stack</button>`
    : `${app ? `<button class="btn sm" type="button" data-act="home-appedit" data-id="${esc(app.id)}">Edit</button>` : ''}
    ${c.state === 'running'
      ? `<button class="btn sm" type="button" data-act="home-appstop" data-id="${esc(c.id)}">Stop</button> <button class="btn sm" type="button" data-act="home-apprestart" data-id="${esc(c.id)}">Restart</button>`
      : `<button class="btn sm" type="button" data-act="home-appstart" data-id="${esc(c.id)}">Start</button>`}`}</div>`;
  return `<article class="tile app-tile">${link}${actions}</article>`;
}

/* ---------- containers ---------- */
async function viewContainers() {
  main().innerHTML = `<div class="head"><h1>Containers</h1><span class="sub">Everything running through Docker on this server.</span></div><div id="list"></div>`;
  try {
    const [list, apps] = await Promise.all([
      api('GET', '/api/containers'),
      api('GET', '/api/apps'),
    ]);
    state.apps = apps;
    $('#list').innerHTML = list.length ? `<div class="scroll"><table><thead><tr><th>Name</th><th>Image</th><th>Status</th><th></th></tr></thead><tbody>${list.map((c) => {
      const app = apps.find((item) => item.id === c.app)
        || apps.find((item) => item.stack && item.compose_project === c.compose_project);
      return `<tr><td><b>${esc(app?.name || c.name)}</b>${app && app.name !== c.name ? `<div class="sub">${esc(c.name)}</div>` : ''}</td><td class="sub">${esc(c.image)}</td>
      <td><i class="dot ${esc(c.state)}"></i> ${esc(c.status)}</td>
      <td class="act">
        ${app?.stack
          ? `<button class="btn sm" data-act="stack-start" data-id="${esc(app.id)}">Start stack</button> <button class="btn sm" data-act="stack-stop" data-id="${esc(app.id)}">Stop stack</button> <button class="btn sm" data-act="stack-restart" data-id="${esc(app.id)}">Restart stack</button> `
          : `${app ? `<button class="btn sm" data-act="appedit" data-id="${esc(app.id)}">Edit resources</button> ` : ''}${c.state === 'running'
          ? `<button class="btn sm" data-act="cstop" data-id="${esc(c.id)}">Stop</button> <button class="btn sm" data-act="crestart" data-id="${esc(c.id)}">Restart</button>`
          : `<button class="btn sm" data-act="cstart" data-id="${esc(c.id)}">Start</button>`}`}
        <button class="btn sm" data-act="clogs" data-id="${esc(c.id)}" data-name="${esc(c.name)}">Logs</button>
        ${app?.stack
          ? `<button class="btn sm danger" data-act="stack-remove" data-id="${esc(app.id)}" data-name="${esc(app.name)}">Remove stack</button>`
          : `<button class="btn sm danger" data-act="cremove" data-id="${esc(c.id)}" data-name="${esc(c.name)}">Remove</button>`}
      </td></tr>`;
    }).join('')}</tbody></table></div>`
      : `<div class="empty"><b>No containers.</b><br>Apps you install from the App store show up here.</div>`;
  } catch (e) { showError(e); }
}

async function showLogs(id, name) {
  const dlg = $('#dlg');
  dlg.innerHTML = `<div class="row"><h2>Logs for ${esc(name)}</h2><button class="btn sm" data-act="close">Close</button></div><pre>Loading…</pre>`;
  dlg.showModal();
  try {
    const t = await api('GET', `/api/containers/${encodeURIComponent(id)}/logs?tail=300`, undefined, true);
    const pre = dlg.querySelector('pre'); pre.textContent = t || 'No log output yet.'; pre.scrollTop = pre.scrollHeight;
  } catch (e) { dlg.querySelector('pre').textContent = e.message; }
}

/* ---------- store ---------- */
async function viewStore() {
  main().innerHTML = `<div class="head"><h1>App store</h1><span class="sub">Add ZIP app lists to browse and install containers or Compose stacks. App data is stored in Files / Data.</span></div>
    <div class="notice"><b>Only add app lists you trust.</b> Installing an app runs its Docker Compose configuration on this server. Removing a list removes its listings only; installed containers and app data are left untouched.</div>
    <form id="appSourceForm" class="form-card">
      <label>App list ZIP URL<input type="url" name="url" placeholder="https://casaos-appstore.paodayag.dev/linuxserver.zip" required></label>
      <button class="btn primary" type="submit">Add app list</button>
    </form>
    <section class="app-sources"><h2>App lists</h2><div id="appSourceList"></div></section>
    <div class="store-search-row"><input id="storeSearch" type="search" placeholder="Search apps by name or description" aria-label="Search apps"><span id="storeCount" class="sub" aria-live="polite"></span></div>
    <div id="cards"></div>`;
  try {
    const [apps, sources] = await Promise.all([
      api('GET', '/api/apps'),
      api('GET', '/api/app-sources'),
    ]);
    state.apps = apps;
    const availableApps = apps.filter((app) => app.available !== false);
    $('#appSourceList').innerHTML = sources.length ? `<div class="app-source-list">${sources.map((source) => `<div class="app-source-row">
      <div><b>${esc(source.name)}</b><div class="sub">${esc(source.url)} · ${source.app_count} apps</div></div>
      <button class="btn sm danger" type="button" data-act="source-remove" data-id="${esc(source.id)}" data-name="${esc(source.name)}">Remove</button>
    </div>`).join('')}</div>` : `<div class="empty">No app lists added yet.</div>`;
    const renderCards = () => {
      const query = $('#storeSearch').value.trim().toLowerCase();
      const filtered = availableApps.filter((app) => [app.name, app.description, app.id, app.image, app.source_name]
        .some((value) => String(value || '').toLowerCase().includes(query)));
      $('#storeCount').textContent = query
        ? `${filtered.length} of ${availableApps.length} apps`
        : `${availableApps.length} apps`;
      $('#cards').innerHTML = filtered.length ? `<div class="cards">${filtered.map((a) => `<div class="card">
        <div class="ic" aria-hidden="true">${a.icon_url ? `<img src="${esc(a.icon_url)}" alt="">` : esc(a.icon || '📦')}</div><h3>${esc(a.name)}</h3>
        ${a.source_name ? `<p class="sub">From ${esc(a.source_name)}</p>` : ''}
        ${a.stack ? `<p class="sub">${a.service_count} services · Docker Compose stack</p>
          <button class="btn ${a.installed ? '' : 'primary'}" data-act="stack-install" data-id="${esc(a.id)}">${a.installed ? 'Update stack' : `Install stack`}</button>
          ${a.installed ? `<button class="btn sm danger" data-act="stack-remove" data-id="${esc(a.id)}" data-name="${esc(a.name)}">Remove stack</button>` : ''}`
          : `<button class="btn ${a.installed ? '' : 'primary'}" data-act="appedit" data-id="${esc(a.id)}">${a.installed ? 'Edit install' : `Customize & install ${esc(a.name)}`}</button>`}
      </div>`).join('')}</div>`
        : `<div class="empty"><b>${availableApps.length ? 'No matching apps.' : 'No apps in the store yet.'}</b><br>${availableApps.length ? 'Try a different search.' : 'Add an app list above to browse available apps.'}</div>`;
    };
    $('#storeSearch').addEventListener('input', renderCards);
    $('#appSourceForm').addEventListener('submit', async (event) => {
      event.preventDefault();
      const form = event.currentTarget;
      const button = form.querySelector('button[type="submit"]');
      button.disabled = true;
      button.textContent = 'Importing app list…';
      try {
        const source = await api('POST', '/api/app-sources', { url: form.elements.url.value.trim() });
        const skipped = source.skipped_count ? `; skipped ${source.skipped_count} unsupported apps` : '';
        toast(`Added ${source.name}: ${source.app_count} apps${skipped}.`);
        await viewStore();
      } catch (error) {
        toast(error.message);
        button.disabled = false;
        button.textContent = 'Add app list';
      }
    });
    renderCards();
  } catch (e) { showError(e); }
}

async function showAppEditor(app, initial = {}) {
  const dlg = $('#dlg');
  const image = initial.image ?? app.image;
  const title = initial.name ?? app.name;
  const iconURL = initial.icon_url ?? app.icon_url ?? '';
  const webUI = initial.web_ui ?? app.web_ui ?? '';
  const network = initial.network ?? app.network ?? 'bridge';
  const listText = (key, values, format) => typeof initial[key] === 'string'
    ? initial[key] : (initial[key] ?? values ?? []).map(format).join('\n');
  const portRows = Array.isArray(initial.ports) ? initial.ports : app.ports || [];
  const volumeRows = Array.isArray(initial.volumes) ? initial.volumes : app.volumes || [];
  const deviceRows = Array.isArray(initial.devices) ? initial.devices : app.devices || [];
  const envRows = Array.isArray(initial.env)
    ? initial.env
    : Object.entries(initial.env ?? app.env ?? {}).map(([key, value]) => ({ key, value }));
  const command = listText('command', app.command, (part) => part);
  const capabilities = listText('cap_add', app.cap_add, (cap) => cap);
  const memoryLimitMB = initial.memory_limit_mb ?? app.memory_limit_mb ?? 0;
  const cpuShares = String(initial.cpu_shares ?? app.cpu_shares ?? 1024);
  const privileged = Object.hasOwn(initial, 'privileged')
    ? initial.privileged === 'on' || initial.privileged === true
    : app.privileged === true;
  const restartPolicy = initial.restart_policy ?? app.restart_policy ?? 'unless-stopped';
  const renderVolumeRow = (volume = {}) => `<div class="setting-row" data-setting-row="volume">
    <label>Host storage<input type="text" data-volume-host value="${esc(volume.host || '')}" placeholder="/DATA/Media"></label>
    <label>Container storage<input type="text" data-volume-container value="${esc(volume.container || '')}" placeholder="/Media"></label>
    <button class="btn sm danger" type="button" data-row-remove aria-label="Remove volume row">Remove row</button>
  </div>`;
  const renderEnvRow = (env = {}) => `<div class="setting-row" data-setting-row="environment">
    <label>Key<input type="text" data-env-key value="${esc(env.key || '')}" placeholder="TZ"></label>
    <label>Value<input type="text" data-env-value value="${esc(env.value || '')}" placeholder="Etc/UTC"></label>
    <button class="btn sm danger" type="button" data-row-remove aria-label="Remove environment variable row">Remove row</button>
  </div>`;
  const renderDeviceRow = (device = {}) => `<div class="setting-row" data-setting-row="device" data-device-permissions="${esc(device.permissions || '')}">
    <label>Host<input type="text" data-device-host value="${esc(device.host || '')}" placeholder="/dev/dri"></label>
    <label>Container<input type="text" data-device-container value="${esc(device.container || '')}" placeholder="/dev/dri"></label>
    <button class="btn sm danger" type="button" data-row-remove aria-label="Remove device row">Remove row</button>
  </div>`;
  const renderPortRow = (port = {}) => {
    const protocol = String(port.protocol || 'tcp').toLowerCase();
    return `<div class="setting-row" data-setting-row="port">
      <label>Host<input type="number" data-port-host min="0" max="65535" value="${esc(port.host ?? '')}" placeholder="8096"></label>
      <label>Container<input type="number" data-port-container min="1" max="65535" value="${esc(port.container ?? '')}" placeholder="8096"></label>
      <label>Protocol<select data-port-protocol>
        <option value="tcp" ${protocol === 'tcp' ? 'selected' : ''}>TCP</option>
        <option value="udp" ${protocol === 'udp' ? 'selected' : ''}>UDP</option>
      </select></label>
      <button class="btn sm danger" type="button" data-row-remove aria-label="Remove port row">Remove row</button>
    </div>`;
  };
  dlg.innerHTML = `<form id="appEditForm" class="form-card" novalidate>
    <h2>${app.installed ? 'Edit container' : 'Customize install'}: ${esc(app.name)}</h2>
    <p class="sub">App data stays under Files / Data / ${esc(title)}. Use {data} or /DATA paths for volumes.</p>
    <section class="editor-section"><h3>Container</h3>
      <label>Docker Image *<input type="text" name="image" value="${esc(image)}" required></label>
      <label>Title *<input type="text" name="name" value="${esc(title)}" required></label>
      <label>Icon URL<input type="url" name="icon_url" value="${esc(iconURL)}" placeholder="https://example.com/icon.png"></label>
      <label>Web UI<input type="url" name="web_ui" value="${esc(webUI)}" placeholder="http://{host}:8096/"></label>
      <label>Network<input type="text" name="network" value="${esc(network)}" placeholder="bridge"></label>
    </section>
    <section class="editor-section"><h3>Resources</h3><div class="resource-limit-fields">
      <label>RAM limit (MiB; blank means no limit)<input type="number" name="memory_limit_mb" min="6" max="1048576" step="1" value="${memoryLimitMB ? esc(memoryLimitMB) : ''}" placeholder="No limit"></label>
      <label>CPU Shares<select name="cpu_shares">
        <option value="0" ${cpuShares === '0' ? 'selected' : ''}>Docker default</option>
        <option value="512" ${cpuShares === '512' ? 'selected' : ''}>Low (512)</option>
        <option value="1024" ${cpuShares === '1024' ? 'selected' : ''}>Medium (1024)</option>
        <option value="2048" ${cpuShares === '2048' ? 'selected' : ''}>High (2048)</option>
      </select></label>
    </div></section>
    <section class="editor-section"><h3>Ports</h3>
      <div class="setting-row-list" data-row-list="ports">${(portRows.length ? portRows : [{}]).map(renderPortRow).join('')}</div>
      <button class="btn sm" type="button" data-row-add="ports" aria-label="Add port row">+ Add row</button>
    </section>
    <section class="editor-section"><h3>Volumes</h3>
      <div class="setting-row-list" data-row-list="volumes">${(volumeRows.length ? volumeRows : [{}]).map(renderVolumeRow).join('')}</div>
      <button class="btn sm" type="button" data-row-add="volumes" aria-label="Add volume row">+ Add row</button>
    </section>
    <section class="editor-section"><h3>Environment Variables</h3>
      <div class="setting-row-list" data-row-list="environment">${(envRows.length ? envRows : [{}]).map(renderEnvRow).join('')}</div>
      <button class="btn sm" type="button" data-row-add="environment" aria-label="Add environment variable row">+ Add row</button>
    </section>
    <section class="editor-section"><h3>Advanced</h3>
      <div class="setting-row-list" data-row-list="devices">${(deviceRows.length ? deviceRows : [{}]).map(renderDeviceRow).join('')}</div>
      <button class="btn sm" type="button" data-row-add="devices" aria-label="Add device row">+ Add row</button>
      <label>Container Command, one argument per line<textarea name="command" rows="3">${esc(command)}</textarea></label>
      <label>Container Capabilities (cap-add), one per line<textarea name="cap_add" rows="3" placeholder="NET_ADMIN">${esc(capabilities)}</textarea></label>
      <label class="checkbox-label"><input type="checkbox" name="privileged" ${privileged ? 'checked' : ''}> Privileged</label>
      <label>Restart Policy<select name="restart_policy">
        ${['no', 'always', 'unless-stopped', 'on-failure'].map((policy) => `<option value="${policy}" ${restartPolicy === policy ? 'selected' : ''}>${policy}</option>`).join('')}
      </select></label>
      <label>Container Hostname<input type="text" name="hostname" value="${esc(initial.hostname ?? app.hostname ?? '')}" placeholder="Hostname of app container"></label>
    </section>
    ${app.installed ? '<p class="sub">Saving stops and replaces the running container. Changing volume mappings can make the new container use different files; existing data is not deleted.</p>' : ''}
    <div class="err" id="appEditError" role="status" aria-live="polite"></div>
    <div class="form-actions"><button class="btn" type="button" data-act="close">Cancel</button><button class="btn primary" type="submit">${app.installed ? 'Save and redeploy' : 'Install app'}</button></div>
  </form>`;
  dlg.showModal();
  const form = $('#appEditForm');
  const rowRenderers = {
    ports: renderPortRow,
    volumes: renderVolumeRow,
    environment: renderEnvRow,
    devices: renderDeviceRow,
  };
  form.addEventListener('click', (e) => {
    const addButton = e.target.closest('[data-row-add]');
    if (addButton) {
      const renderRow = rowRenderers[addButton.dataset.rowAdd];
      const rowList = form.querySelector(`[data-row-list="${addButton.dataset.rowAdd}"]`);
      if (renderRow && rowList) rowList.insertAdjacentHTML('beforeend', renderRow());
      return;
    }
    const removeButton = e.target.closest('[data-row-remove]');
    if (removeButton) removeButton.closest('[data-setting-row]')?.remove();
  });
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    $('#appEditError').textContent = '';
    const values = Object.fromEntries(new FormData(form).entries());
    values.privileged = form.elements.privileged.checked ? 'on' : 'off';
    let settings;
    try {
      const memoryLimitMB = values.memory_limit_mb === '' ? 0 : Number(values.memory_limit_mb);
      const cpuShares = Number(values.cpu_shares);
      if (!Number.isSafeInteger(memoryLimitMB) || memoryLimitMB < 0 || memoryLimitMB > 1048576 || (memoryLimitMB > 0 && memoryLimitMB < 6)) throw new Error('RAM limit must be 0 (unlimited) or between 6 and 1048576 MiB.');
      if (![0, 512, 1024, 2048].includes(cpuShares)) throw new Error('Choose a valid CPU shares preset.');
      const volumes = [...form.querySelectorAll('[data-setting-row="volume"]')].map((row) => ({
        host: row.querySelector('[data-volume-host]').value.trim(),
        container: row.querySelector('[data-volume-container]').value.trim(),
      })).filter((volume) => {
        if (!volume.host && !volume.container) return false;
        if (!volume.host || !volume.container) throw new Error('Each volume needs both host and container storage paths.');
        return true;
      });
      const environment = [...form.querySelectorAll('[data-setting-row="environment"]')].map((row) => ({
        key: row.querySelector('[data-env-key]').value.trim(),
        value: row.querySelector('[data-env-value]').value,
      })).filter((entry) => {
        if (!entry.key && !entry.value) return false;
        if (!entry.key) throw new Error('Each environment variable needs a key.');
        return true;
      });
      const env = Object.create(null);
      environment.forEach(({ key, value }) => {
        if (Object.hasOwn(env, key)) throw new Error(`Environment variable "${key}" is duplicated.`);
        env[key] = value;
      });
      const devices = [...form.querySelectorAll('[data-setting-row="device"]')].map((row) => ({
        host: row.querySelector('[data-device-host]').value.trim(),
        container: row.querySelector('[data-device-container]').value.trim(),
        permissions: row.dataset.devicePermissions || '',
      })).filter((device) => {
        if (!device.host && !device.container && !device.permissions) return false;
        if (!device.host || !device.container) throw new Error('Each device needs both host and container paths.');
        return true;
      });
      const ports = [...form.querySelectorAll('[data-setting-row="port"]')].map((row) => ({
        host: row.querySelector('[data-port-host]').value,
        container: row.querySelector('[data-port-container]').value,
        protocol: row.querySelector('[data-port-protocol]').value,
      })).filter((port) => {
        if (!port.host && !port.container) return false;
        if (!port.host || !port.container) throw new Error('Each port needs both host and container port numbers.');
        return true;
      }).map((port) => ({ host: Number(port.host), container: Number(port.container), protocol: port.protocol }));
      values.volumes = volumes;
      values.env = environment;
      values.devices = devices;
      values.ports = ports;
      settings = {
        image: String(values.image).trim(),
        name: String(values.name).trim(),
        icon_url: String(values.icon_url).trim(),
        web_ui: String(values.web_ui).trim(),
        network: String(values.network).trim() || 'bridge',
        memory_limit_mb: memoryLimitMB,
        cpu_shares: cpuShares,
        privileged: Boolean(form.elements.privileged.checked),
        restart_policy: values.restart_policy,
        hostname: String(values.hostname).trim(),
        ports,
        volumes,
        env,
        devices,
        command: String(values.command).split(/\r?\n/).map((part) => part.trim()).filter(Boolean),
        cap_add: String(values.cap_add).split(/\r?\n/).map((cap) => cap.trim()).filter(Boolean),
      };
      if (!settings.image || !settings.name) throw new Error('Enter a Docker image and title.');
    } catch (err) { $('#appEditError').textContent = err.message; return; }

    const description = app.installed
      ? 'Nook will stop and replace the existing container. Files are preserved, but changed volume mappings can point to different folders.'
      : 'Nook will pull this image and create a container with the selected Docker settings.';
    if (app.installed) {
      const closed = new Promise((resolve) => dlg.addEventListener('close', resolve, { once: true }));
      dlg.close();
      await closed;
      if (!await confirmBox(`Redeploy ${app.name}?`, description, 'Save and redeploy')) {
        return showAppEditor(app, values);
      }
    } else {
      dlg.close();
    }
    try {
      const result = await monitorAppInstall(app, app.installed, () => api('POST', `/api/apps/${encodeURIComponent(app.id)}/install`, settings));
      if (result.status === 'failed') toast(result.error || 'Installation failed.');
    } catch (err) {
      if (dlg.open) dlg.close();
      toast(err.message);
      if (state.view === 'store' || state.view === 'home' || state.view === 'containers') {
        await showAppEditor(app, values);
        $('#appEditError').textContent = err.message;
      }
    }
  });
}

async function monitorAppInstall(app, wasInstalled, startInstall) {
  const dlg = $('#dlg');
  dlg.innerHTML = `<div class="install-monitor">
    <div class="row"><h2>Installing ${esc(app.name)}</h2><b id="installPercent">0%</b></div>
    <p id="installPhase" class="sub" aria-live="polite">Preparing installation</p>
    <div id="installProgress" class="install-progress" role="progressbar" aria-label="Installation progress" aria-valuemin="0" aria-valuemax="100" aria-valuenow="0"><i id="installProgressBar"></i></div>
    <div class="install-actions"><button class="btn sm" type="button" data-act="install-logs">View installation output</button><button class="btn sm" type="button" data-act="install-hide">Hide monitor</button></div>
    <pre id="installOutput" hidden></pre>
    <p class="sub install-hint">Installation continues if you hide this monitor.</p>
  </div>`;
  dlg.showModal();
  await startInstall();
  while (true) {
    const status = await api('GET', `/api/apps/${encodeURIComponent(app.id)}/install-progress`);
    const progress = Math.max(0, Math.min(100, status.progress || 0));
    $('#installPercent').textContent = `${progress}%`;
    $('#installPhase').textContent = status.phase || 'Installing';
    $('#installProgress').setAttribute('aria-valuenow', progress);
    $('#installProgressBar').style.width = `${progress}%`;
    const output = $('#installOutput');
    output.textContent = (status.logs || []).join('\n');
    if (!output.hidden) output.scrollTop = output.scrollHeight;

    if (status.status === 'completed') {
      if (dlg.open) dlg.close();
      toast(status.warning || `${app.name} ${wasInstalled ? 'updated' : 'installed'}.`);
      if (state.view === 'store') viewStore();
      else if (state.view === 'home') go('home');
      else if (state.view === 'containers') viewContainers();
      return status;
    }
    if (status.status === 'failed') {
      output.hidden = false;
      $('#installPhase').textContent = status.error || 'Installation failed.';
      $('#installPhase').classList.add('install-error');
      dlg.querySelector('[data-act="install-logs"]').textContent = 'Hide installation output';
      dlg.querySelector('[data-act="install-hide"]').textContent = 'Close';
      $('.install-hint').textContent = 'Installation failed. Review the output above for details.';
      return status;
    }
    await new Promise((resolve) => setTimeout(resolve, 800));
  }
}

/* ---------- compose ---------- */
function viewCompose() {
  main().innerHTML = `<div class="head"><h1>Import Compose</h1><span class="sub">Deploy a Docker Compose project on this server.</span></div>
    <div class="notice"><b>Review the file before deploying.</b> Compose can publish network ports, mount host files, and run privileged containers with access to the Docker host. Relative paths resolve inside Nook's stored project folder.</div>
    <div class="tools"><button class="btn" type="button" data-compose-mode="upload" aria-pressed="true">Upload file</button><button class="btn" type="button" data-compose-mode="paste" aria-pressed="false">Paste YAML</button></div>
    <form id="composeForm" class="form-card">
      <label>Project name<input type="text" name="project" pattern="[a-z0-9][a-z0-9_-]{0,62}" maxlength="63" placeholder="my-project" required></label>
      <input type="hidden" name="source" value="upload">
      <label id="composeUpload">Compose file<input type="file" name="compose" accept=".yml,.yaml,application/yaml,text/yaml" required></label>
      <label id="composePaste" hidden>Paste Compose YAML<textarea name="compose_text" rows="18" spellcheck="false" placeholder="services:\n  web:\n    image: nginx:alpine"></textarea></label>
      <button class="btn primary" type="submit">Validate and deploy</button>
    </form>`;
  const form = $('#composeForm');
  const setMode = (mode) => {
    const upload = mode === 'upload';
    form.elements.source.value = mode;
    if (!upload) form.elements.compose.value = '';
    else form.elements.compose_text.value = '';
    $('#composeUpload').hidden = !upload;
    $('#composePaste').hidden = upload;
    form.elements.compose.required = upload;
    form.elements.compose_text.required = !upload;
    document.querySelectorAll('[data-compose-mode]').forEach((button) => {
      button.setAttribute('aria-pressed', String(button.dataset.composeMode === mode));
    });
  };
  document.querySelectorAll('[data-compose-mode]').forEach((button) => button.addEventListener('click', () => setMode(button.dataset.composeMode)));
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const form = e.currentTarget;
    if (form.elements.source.value === 'upload' && !form.elements.compose.files[0]) return;
    if (form.elements.source.value === 'paste' && !form.elements.compose_text.value.trim()) return;
    if (!await confirmBox('Deploy this Compose project?', `Nook will run Docker Compose for "${form.elements.project.value}". The file may grant containers access to host resources.`, 'Deploy project')) return;
    const fd = new FormData(form);
    const button = form.querySelector('button[type="submit"]');
    button.disabled = true; button.textContent = 'Validating and deploying...';
    try {
      const result = await api('POST', '/api/compose/import', fd);
      toast(`Compose project ${result.project} deployed.`);
      form.reset();
      setMode('upload');
    } catch (err) {
      toast(err.message);
    } finally {
      button.disabled = false; button.textContent = 'Validate and deploy';
    }
  });
}

/* ---------- storage ---------- */
async function viewStorage() {
  main().innerHTML = `<div class="head"><h1>Storage</h1><span class="sub">Mount and format eligible disk partitions.</span></div>
    <h2>Disks</h2><p class="sub">Mount existing filesystems or format an unmounted partition as ext4. Formatting permanently erases that partition. The system disk and mounted partitions are protected.</p><div id="disks"></div>
    <p class="sub">Create and manage Samba shares from the Files app by right-clicking a folder.</p>`;

  try {
    const disks = await api('GET', '/api/disks');
    $('#disks').innerHTML = disks.length ? `<div class="scroll"><table><thead><tr><th>Device</th><th>Label</th><th>Filesystem</th><th>Size</th><th>Mount</th><th></th></tr></thead><tbody>${disks.map((d) => `<tr>
      <td><code>${esc(d.device)}</code></td><td>${esc(d.label || '—')}</td><td>${esc(d.fs || 'Unformatted')}</td><td>${esc(d.size)}</td><td>${esc(d.mount || 'Not mounted')}</td>
      <td class="act">${d.managed ? `<button class="btn sm danger" data-act="unmountdisk" data-uuid="${esc(d.uuid)}" data-label="${esc(d.label || d.device)}">Unmount</button>` : d.can_mount ? `<button class="btn sm" data-act="mountdisk" data-uuid="${esc(d.uuid)}" data-label="${esc(d.label || d.device)}">Mount</button>` : ''}
        ${d.can_format ? `<button class="btn sm danger" data-act="formatdisk" data-device="${esc(d.device)}" data-label="${esc(d.label || d.device)}">Format ext4</button>` : d.root_disk ? '<span class="sub">System disk protected</span>' : ''}</td></tr>`).join('')}</tbody></table></div>`
      : `<div class="empty">No disk partitions were found.</div>`;
  } catch (e) { $('#disks').innerHTML = `<div class="empty">${esc(e.message)}</div>`; }
}

async function loadFileShares() {
  const container = $('#fileShares');
  if (!container) return;
  try {
    const shares = await api('GET', '/api/shares');
    container.innerHTML = shares.length ? `<div class="scroll"><table><thead><tr><th>Name</th><th>Folder</th><th>User</th><th>Access</th><th></th></tr></thead><tbody>${shares.map((share) => `<tr>
      <td><b>${esc(share.name)}</b></td><td><code>${esc(share.path)}</code></td><td>${esc(share.user)}</td><td>${share.read_only ? 'Read-only' : 'Read/write'}</td>
      <td class="act"><button class="btn sm danger" data-act="deleteshare" data-name="${esc(share.name)}">Remove</button></td></tr>`).join('')}</tbody></table></div>`
      : `<div class="empty">No Nook-managed Samba shares yet.</div>`;
  } catch (err) {
    container.innerHTML = `<div class="empty">${esc(err.message)}</div>`;
  }
}

async function loadNetworkMounts() {
  const container = $('#networkMounts');
  if (!container) return;
  try {
    const mounts = await api('GET', '/api/network-mounts');
    container.innerHTML = mounts.length ? `<div class="scroll"><table><thead><tr><th>Name</th><th>Type</th><th>Remote</th><th>Files location</th><th>Access</th><th></th></tr></thead><tbody>${mounts.map((mount) => `<tr>
      <td><b>${esc(mount.name)}</b></td><td>${esc(mount.type.toUpperCase())}</td><td><code>${esc(mount.source)}</code></td><td><code>${esc(mount.mount)}</code></td>
      <td>${mount.read_only ? 'Read-only' : 'Read/write'}</td>
      <td class="act"><button class="btn sm danger" data-act="deletenetworkmount" data-id="${esc(mount.id)}" data-name="${esc(mount.name)}">Unmount</button></td></tr>`).join('')}</tbody></table></div>`
      : `<div class="empty">No NFS or SMB mounts yet.</div>`;
  } catch (err) {
    container.innerHTML = `<div class="empty">${esc(err.message)}</div>`;
  }
}

function showNetworkMountForm() {
  const dlg = $('#dlg');
  dlg.innerHTML = `<form id="networkMountForm" class="form-card">
      <div class="row"><div><h2>Mount a network share</h2><p class="sub">The mount will appear in Files under Network.</p></div><button class="btn" type="button" data-act="close">Close</button></div>
      <label>Display name<input type="text" name="name" maxlength="64" pattern="[A-Za-z0-9][A-Za-z0-9._-]{0,63}" placeholder="Media" required></label>
      <label>Protocol<select name="type"><option value="nfs">NFS</option><option value="smb">SMB / CIFS</option></select></label>
      <label>Server<input type="text" name="server" maxlength="253" placeholder="nas.local or 192.168.1.20" required></label>
      <label><span id="networkPathLabel">Export path</span><input type="text" name="remote_path" placeholder="/volume1/media" required></label>
      <div id="networkCredentials" hidden>
        <label>Username<input type="text" name="username" autocomplete="username"></label>
        <label>Password<input type="password" name="password" autocomplete="new-password"></label>
        <label>Domain (optional)<input type="text" name="domain"></label>
        <label class="check"><input type="checkbox" name="guest"> Guest access (no credentials)</label>
      </div>
      <label class="check"><input type="checkbox" name="read_only"> Read-only</label>
      <div class="row"><span id="networkMountError" class="err"></span><button class="btn primary" type="submit">Mount share</button></div>
    </form>`;
  if (!dlg.open) dlg.showModal();
  const form = $('#networkMountForm');
  const type = form.elements.type;
  const credentials = $('#networkCredentials');
  const username = form.elements.username;
  const password = form.elements.password;
  const domain = form.elements.domain;
  const guest = form.elements.guest;
  const updateForm = () => {
    const isSMB = type.value === 'smb';
    credentials.hidden = !isSMB;
    $('#networkPathLabel').textContent = isSMB ? 'Share name' : 'Export path';
    form.elements.remote_path.placeholder = isSMB ? 'media' : '/volume1/media';
    username.required = isSMB && !guest.checked;
    username.disabled = !isSMB || guest.checked;
    password.disabled = !isSMB || guest.checked;
    domain.disabled = !isSMB || guest.checked;
  };
  type.addEventListener('change', updateForm);
  guest.addEventListener('change', updateForm);
  updateForm();
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const button = form.querySelector('[type="submit"]');
    const error = $('#networkMountError');
    const data = new FormData(form);
    button.disabled = true;
    error.textContent = '';
    try {
      await api('POST', '/api/network-mounts', {
        name: data.get('name'), type: data.get('type'), server: data.get('server'),
        remote_path: data.get('remote_path'), username: data.get('username') || '',
        password: data.get('password') || '', domain: data.get('domain') || '',
        guest: data.has('guest'), read_only: data.has('read_only'),
      });
      toast('Network share mounted.');
      dlg.close();
      await viewFiles();
    } catch (err) {
      error.textContent = err.message;
      button.disabled = false;
    }
  });
}

async function shareFolder(path, name) {
  const safeName = name.replace(/[^A-Za-z0-9._-]+/g, '-').replace(/^[^A-Za-z0-9]+/, '').slice(0, 80) || 'shared-folder';
  const dlg = $('#dlg');
  dlg.innerHTML = `<form id="shareFolderForm" class="form-card">
      <div class="row"><div><h2>Share folder</h2><p class="sub">${esc(path)}</p></div><button class="btn" type="button" data-act="close">Close</button></div>
      <label>Share name<input type="text" name="name" value="${esc(safeName)}" maxlength="80" pattern="[A-Za-z0-9][A-Za-z0-9._-]{0,79}" required></label>
      <p class="sub">Access uses your Nook account, <b>${esc(state.user)}</b>. A matching Linux account and Samba installation are required.</p>
      <label class="check"><input type="checkbox" name="read_only" checked> Read-only</label>
      <div class="row"><span id="shareFolderError" class="err"></span><button class="btn primary" type="submit">Create share</button></div>
    </form>`;
  if (!dlg.open) dlg.showModal();
  const form = $('#shareFolderForm');
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const button = form.querySelector('[type="submit"]');
    const error = $('#shareFolderError');
    button.disabled = true;
    error.textContent = '';
    try {
      const data = new FormData(form);
      await api('POST', '/api/shares', { name: data.get('name'), path, read_only: data.has('read_only') });
      toast('Samba share created.');
      dlg.close();
      await loadFileShares();
    } catch (err) {
      error.textContent = err.message;
      button.disabled = false;
    }
  });
}

/* ---------- files ---------- */
async function viewFiles() {
  const p = state.path || '';
  main().innerHTML = `<div class="head files-head"><div><div class="eyebrow">PERSONAL STORAGE</div><h1>Files</h1><p class="sub">Browse and manage the files on your Nook server.</p></div>
      <div class="files-head-actions"><button class="btn" data-act="networkmount">Mount NFS / SMB</button><button class="btn primary" data-act="upload"><span aria-hidden="true">↑</span> Upload files</button></div></div>
    <div class="file-layout">
      <aside class="files-sidebar" aria-label="File locations">
        <div class="file-sidebar-title">LOCATIONS</div>
        <button class="file-shortcut" data-path=""><span>⌂</span>All files</button>
        <div class="file-sidebar-title">QUICK ACCESS</div>
        ${['Documents', 'Data', 'Media'].map((name, i) => `<button class="file-shortcut" data-path="${name}"><span>${['▤', '▧', '♫'][i]}</span>${name}</button>`).join('')}
        <div class="file-sidebar-note"><span>🔒</span><p>Files stay inside Nook’s configured shared folder.</p></div>
      </aside>
      <section class="file-browser" id="fileDrop">
        <div class="file-browser-header"><div class="crumbs" id="crumbs"></div>
          <div class="file-browser-actions"><input type="search" id="fileSearch" placeholder="Search this folder" aria-label="Search this folder"><button class="btn" data-act="newfile">＋ New file</button><button class="btn" data-act="mkdir">＋ New folder</button></div>
        </div>
        <div class="file-list-meta"><div id="fileCount" class="files-count sub">Loading files…</div><span>Drop files here to upload</span></div>
        <div id="flist"></div>
      </section>
    </div>
    <section class="shared-folders"><div class="section-heading"><div><h2>Network mounts</h2><p class="sub">NFS and SMB shares mounted into your Files folder.</p></div></div><div id="networkMounts"><div class="empty">Loading network mounts…</div></div></section>
    <section class="shared-folders"><div class="section-heading"><div><h2>Samba shares</h2><p class="sub">Right-click a folder or use its share button to share it.</p></div></div><div id="fileShares"><div class="empty">Loading shares…</div></div></section>
    <div id="fileContextMenu" class="file-context-menu" role="menu" hidden></div>
    <input type="file" id="picker" multiple hidden>`;
  loadFileShares();
  loadNetworkMounts();
  const parts = p.split('/').filter(Boolean);
  $('#crumbs').innerHTML = `<button data-path="">All files</button>` + parts.map((seg, i) =>
    `<span>/</span><button data-path="${esc(parts.slice(0, i + 1).join('/'))}">${esc(seg)}</button>`).join('');
  const activeShortcut = parts[0] || '';
  document.querySelectorAll('.file-shortcut').forEach((button) => {
    if (button.dataset.path === activeShortcut) button.setAttribute('aria-current', 'page');
    else button.removeAttribute('aria-current');
  });
  const uploadFiles = async (files) => {
    if (!files.length) return;
    const fd = new FormData();
    for (const f of files) fd.append('file', f, f.name);
    toast(`Uploading ${files.length} ${files.length === 1 ? 'file' : 'files'}…`);
    try {
      const result = await api('POST', '/api/files/upload?path=' + encodeURIComponent(p), fd);
      toast(`${result.uploaded} ${result.uploaded === 1 ? 'file' : 'files'} uploaded.`);
      await viewFiles();
    } catch (err) { toast(err.message); }
  };
  $('#picker').addEventListener('change', async (e) => {
    await uploadFiles(e.target.files);
    e.target.value = '';
  });
  try {
    const items = await api('GET', '/api/files?path=' + encodeURIComponent(p));
    const join = (n) => (p ? p + '/' : '') + n;
    const renderItems = (visible) => {
      $('#fileCount').textContent = `${visible.length} ${visible.length === 1 ? 'item' : 'items'}${visible.length !== items.length ? ` · ${items.length} total` : ''}`;
      $('#flist').innerHTML = visible.length ? `<div class="file-grid">${visible.map((it) => {
        const itemPath = join(it.name);
        const kind = filePreviewKind(it.name);
        const icon = it.is_dir ? '📁' : kind === 'image' ? '🖼️' : kind === 'video' ? '🎞️' : kind === 'audio' ? '🎵' : kind === 'pdf' ? '📕' : '📄';
        const action = it.is_dir ? 'open' : kind ? 'preview' : 'download';
        const detail = it.is_dir ? 'Folder' : `${fmtBytes(it.size)} · ${new Date(it.modified * 1000).toLocaleDateString()}`;
        return `<article class="file-card">
          <button class="file-main" data-act="${action}" data-path="${esc(itemPath)}" data-name="${esc(it.name)}" data-is-dir="${it.is_dir}" title="${it.is_dir ? 'Open folder' : kind ? 'Preview file' : 'Download file'}">
            <span class="file-symbol ${it.is_dir ? 'folder' : ''}">${icon}</span><span class="file-detail"><b>${esc(it.name)}</b><small>${detail}</small></span>
          </button>
          <div class="file-actions">
            ${!it.is_dir ? `<button class="icon-button" data-act="download" data-path="${esc(itemPath)}" aria-label="Download ${esc(it.name)}" title="Download">↓</button>` : ''}
            ${!it.is_dir && kind ? `<button class="icon-button" data-act="preview" data-path="${esc(itemPath)}" data-name="${esc(it.name)}" aria-label="Preview ${esc(it.name)}" title="Preview">◉</button>` : ''}
            ${it.is_dir ? `<button class="icon-button" data-act="sharefolder" data-path="${esc(itemPath)}" data-name="${esc(it.name)}" aria-label="Share ${esc(it.name)}" title="Share folder over Samba">↗</button>` : ''}
            <button class="icon-button" data-act="rename" data-path="${esc(itemPath)}" data-name="${esc(it.name)}" aria-label="Rename ${esc(it.name)}" title="Rename">✎</button>
            <button class="icon-button delete" data-act="delete" data-path="${esc(itemPath)}" data-name="${esc(it.name)}" aria-label="Delete ${esc(it.name)}" title="Delete">×</button>
          </div>
        </article>`;
      }).join('')}</div>` : `<div class="empty file-empty"><b>${items.length ? 'No matching files.' : 'This folder is empty.'}</b><br>${items.length ? 'Try another search.' : 'Upload files or create a folder to get started.'}</div>`;
    };
    renderItems(items);
    $('#fileSearch').addEventListener('input', (e) => {
      const query = e.target.value.trim().toLocaleLowerCase();
      renderItems(items.filter((it) => it.name.toLocaleLowerCase().includes(query)));
    });
    const drop = $('#fileDrop');
    drop.addEventListener('dragover', (e) => { e.preventDefault(); drop.classList.add('dragging'); });
    drop.addEventListener('dragleave', (e) => { if (!drop.contains(e.relatedTarget)) drop.classList.remove('dragging'); });
    drop.addEventListener('drop', async (e) => {
      e.preventDefault();
      drop.classList.remove('dragging');
      await uploadFiles(e.dataTransfer.files);
    });
    drop.addEventListener('contextmenu', (e) => {
      const folder = e.target.closest('.file-main[data-is-dir="true"]');
      const menu = $('#fileContextMenu');
      if (!folder || !menu) { if (menu) menu.hidden = true; return; }
      e.preventDefault();
      menu.innerHTML = `<button role="menuitem" data-act="open" data-path="${esc(folder.dataset.path)}">Open folder</button>
        <button role="menuitem" data-act="sharefolder" data-path="${esc(folder.dataset.path)}" data-name="${esc(folder.dataset.name)}">Share over Samba</button>`;
      menu.hidden = false;
      menu.style.left = `${Math.max(8, Math.min(e.clientX, window.innerWidth - menu.offsetWidth - 8))}px`;
      menu.style.top = `${Math.max(8, Math.min(e.clientY, window.innerHeight - menu.offsetHeight - 8))}px`;
    });
  } catch (e) { $('#flist').innerHTML = `<div class="empty"><b>Can't open this folder.</b><br>${esc(e.message)}</div>`; }
}

function filePreviewKind(name) {
  const ext = name.toLowerCase().split('.').pop();
  if (['png', 'jpg', 'jpeg', 'gif', 'webp', 'avif', 'bmp'].includes(ext)) return 'image';
  if (['mp4', 'webm', 'ogv'].includes(ext)) return 'video';
  if (['mp3', 'm4a', 'oga', 'ogg', 'wav', 'flac'].includes(ext)) return 'audio';
  if (ext === 'pdf') return 'pdf';
  if (['conf', 'css', 'csv', 'env', 'go', 'html', 'ini', 'js', 'json', 'log', 'md', 'py', 'sh', 'toml', 'txt', 'xml', 'yaml', 'yml'].includes(ext)) return 'text';
  return '';
}

function fileURL(path, endpoint) {
  return `/api/files/${endpoint}?path=${encodeURIComponent(path)}`;
}

async function previewFile(path, name) {
  const kind = filePreviewKind(name);
  if (!kind) { location.href = fileURL(path, 'download'); return; }
  const dlg = $('#dlg');
  const src = fileURL(path, 'preview');
  const edit = kind === 'text' ? `<button class="btn primary" data-act="edittext" data-path="${esc(path)}" data-name="${esc(name)}">Edit text</button>` : '';
  const content = kind === 'image' ? `<img class="file-preview-image" src="${src}" alt="${esc(name)}">`
    : kind === 'video' ? `<video class="file-preview-media" src="${src}" controls></video>`
      : kind === 'audio' ? `<audio class="file-preview-audio" src="${src}" controls></audio>`
        : kind === 'pdf' ? `<iframe class="file-preview-pdf" src="${src}" title="${esc(name)}"></iframe>`
          : `<pre class="file-preview-text" id="fileTextPreview">Loading text…</pre>`;
  dlg.innerHTML = `<div class="row file-preview-header"><div><h2>${esc(name)}</h2><p class="sub">${kind === 'text' ? 'Text preview' : `${kind[0].toUpperCase()}${kind.slice(1)} preview`}</p></div>
      <div class="file-preview-actions"><a class="btn" href="${fileURL(path, 'download')}">Download</a>${edit}<button class="btn" data-act="close">Close</button></div></div>
    <div class="file-preview-content">${content}</div>`;
  if (!dlg.open) dlg.showModal();
  if (kind === 'text') {
    try {
      const result = await api('GET', fileURL(path, 'text'));
      const preview = dlg.querySelector('#fileTextPreview');
      if (preview) preview.textContent = result.content;
    } catch (err) {
      const preview = dlg.querySelector('#fileTextPreview');
      if (preview) { preview.textContent = err.message; preview.classList.add('file-preview-error'); }
    }
  }
}

async function editTextFile(path, name) {
  const result = await api('GET', fileURL(path, 'text'));
  const dlg = $('#dlg');
  dlg.innerHTML = `<form id="fileTextForm" class="file-editor">
      <div class="row"><div><h2>Edit ${esc(name)}</h2><p class="sub">Text files are limited to 1 MiB.</p></div><button class="btn" type="button" data-act="close">Close</button></div>
      <textarea id="fileTextContent" spellcheck="false" aria-label="File contents">${esc(result.content)}</textarea>
      <div class="file-editor-footer"><span id="fileTextSize" class="sub"></span><span id="fileTextError" class="err"></span>
        <button class="btn primary" type="submit">Save changes</button></div>
    </form>`;
  if (!dlg.open) dlg.showModal();
  const form = $('#fileTextForm');
  const textarea = $('#fileTextContent');
  const saveButton = form.querySelector('[type="submit"]');
  const updateSize = () => {
    const bytes = new TextEncoder().encode(textarea.value).length;
    $('#fileTextSize').textContent = `${fmtBytes(bytes)} / 1 MiB`;
    saveButton.disabled = bytes > 1024 * 1024;
  };
  textarea.addEventListener('input', updateSize);
  updateSize();
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    $('#fileTextError').textContent = '';
    saveButton.disabled = true;
    try {
      await api('PUT', '/api/files/text', { path, content: textarea.value });
      toast('File saved.');
      dlg.close();
      await viewFiles();
    } catch (err) {
      $('#fileTextError').textContent = err.message;
      saveButton.disabled = false;
    }
  });
}

/* ---------- updates ---------- */
async function monitorNookUpdate() {
  const dlg = $('#dlg');
  dlg.innerHTML = `<div class="install-monitor">
    <div class="row"><h2>Updating Nook</h2><b id="updatePhaseIcon">↻</b></div>
    <p id="updatePhase" class="sub" aria-live="polite">Preparing update</p>
    <pre id="updateOutput" hidden></pre>
  </div>`;
  dlg.showModal();

  try {
    await api('POST', '/api/update');
  } catch (err) {
    $('#updatePhase').textContent = err.message;
    $('#updatePhase').classList.add('install-error');
    return;
  }

  while (true) {
    await new Promise((resolve) => setTimeout(resolve, 1000));
    let status;
    try {
      status = await api('GET', '/api/update/status');
    } catch (_) {
      continue;
    }
    $('#updatePhase').textContent = status.phase || 'Updating';
    if (status.output) {
      $('#updateOutput').hidden = false;
      $('#updateOutput').textContent = status.output;
    }
    if (status.status === 'completed') {
      toast(status.commit ? `Nook updated to ${status.commit}.` : 'Nook updated.');
      if (dlg.open) dlg.close();
      setTimeout(() => location.reload(), 1200);
      return;
    }
    if (status.status === 'failed') {
      $('#updatePhase').textContent = status.error || 'Update failed.';
      $('#updatePhase').classList.add('install-error');
      const closeButton = document.createElement('button');
      closeButton.className = 'btn sm';
      closeButton.type = 'button';
      closeButton.dataset.act = 'close';
      closeButton.textContent = 'Close';
      closeButton.style.alignSelf = 'flex-end';
      dlg.querySelector('.install-monitor').appendChild(closeButton);
      return;
    }
  }
}

/* ---------- prompts ---------- */
function ask(title, label, value, cta) {
  return new Promise((resolve) => {
    const dlg = $('#dlg');
    dlg.innerHTML = `<form method="dialog" id="askForm" style="display:flex;flex-direction:column;gap:14px"><h2>${esc(title)}</h2>
      <label>${esc(label)}<input type="text" name="v" value="${esc(value || '')}" required autofocus></label>
      <div style="display:flex;gap:8px;justify-content:flex-end"><button class="btn" type="button" data-act="close">Cancel</button><button class="btn primary" type="submit">${esc(cta)}</button></div></form>`;
    dlg.showModal();
    $('#askForm').addEventListener('submit', (e) => { resolve(new FormData(e.target).get('v').trim()); dlg.close(); });
    dlg.addEventListener('close', () => resolve(null), { once: true });
  });
}
function confirmBox(title, text, cta) {
  return new Promise((resolve) => {
    const dlg = $('#dlg');
    dlg.innerHTML = `<div style="display:flex;flex-direction:column;gap:14px"><h2>${esc(title)}</h2><p style="margin:0">${esc(text)}</p>
      <div style="display:flex;gap:8px;justify-content:flex-end"><button class="btn" data-act="close">Cancel</button><button class="btn danger" data-act="yes">${esc(cta)}</button></div></div>`;
    dlg.showModal();
    let result = false;
    const onClick = (e) => { if (e.target.closest('[data-act="yes"]')) { result = true; dlg.close(); } };
    dlg.addEventListener('click', onClick);
    dlg.addEventListener('close', () => { dlg.removeEventListener('click', onClick); resolve(result); }, { once: true });
  });
}

/* ---------- events ---------- */
document.addEventListener('click', async (e) => {
  const contextMenu = $('#fileContextMenu');
  if (contextMenu && !contextMenu.contains(e.target)) contextMenu.hidden = true;
  const el = e.target.closest('[data-act],[data-nav],[data-path]');
  if (!el) return;
  if (el.dataset.nav) return go(el.dataset.nav);
  const d = el.dataset;
  try {
    switch (d.act) {
      case 'close': return $('#dlg').close();
      case 'nook-update':
        if (await confirmBox('Update Nook?', 'Nook will download the latest source, build a new binary, and restart the Nook service. The dashboard will reconnect automatically.', 'Update Nook')) {
          return monitorNookUpdate();
        }
        return;
      case 'install-logs': {
        const output = $('#installOutput');
        output.hidden = !output.hidden;
        el.textContent = output.hidden ? 'View installation output' : 'Hide installation output';
        if (!output.hidden) output.scrollTop = output.scrollHeight;
        return;
      }
      case 'install-hide': return $('#dlg').close();
      case 'logout': await api('POST', '/api/auth/logout'); return boot();
      case 'cstart': case 'cstop': case 'crestart': {
        el.disabled = true;
        await api('POST', `/api/containers/${encodeURIComponent(d.id)}/${d.act.slice(1)}`);
        return go(state.view);
      }
      case 'home-apprestart': {
        el.disabled = true;
        await api('POST', `/api/containers/${encodeURIComponent(d.id)}/restart`);
        toast('App restarted.');
        return go('home');
      }
      case 'home-appstop': {
        el.disabled = true;
        await api('POST', `/api/containers/${encodeURIComponent(d.id)}/stop`);
        toast('App stopped.');
        return go('home');
      }
      case 'home-appstart': {
        el.disabled = true;
        await api('POST', `/api/containers/${encodeURIComponent(d.id)}/start`);
        toast('App started.');
        return go('home');
      }
      case 'stack-start': case 'stack-stop': case 'stack-restart': {
        el.disabled = true;
        const action = d.act.slice('stack-'.length);
        await api('POST', `/api/apps/${encodeURIComponent(d.id)}/stack/${action}`);
        const app = state.apps.find((item) => item.id === d.id);
        toast(`${app?.name || d.id} stack ${action === 'start' ? 'started' : action === 'stop' ? 'stopped' : 'restarted'}.`);
        return go(state.view);
      }
      case 'clogs': return showLogs(d.id, d.name);
      case 'source-remove':
        if (await confirmBox(
          `Remove ${d.name} app list?`,
          'Its apps will disappear from the store. Installed containers, Compose stacks, and app data will not be removed.',
          'Remove app list',
        )) {
          await api('DELETE', `/api/app-sources/${encodeURIComponent(d.id)}`);
          toast(`${d.name} app list removed.`);
          return viewStore();
        }
        return;
      case 'appedit': case 'home-appedit': {
        const app = state.apps.find((item) => item.id === d.id);
        if (!app) { toast('App details are no longer available. Refresh the page.'); return; }
        return showAppEditor(app);
      }
      case 'cremove':
        if (await confirmBox(`Remove ${d.name}?`, 'The container is deleted. Data stored in its app folder is kept.', 'Remove')) {
          await api('DELETE', `/api/containers/${encodeURIComponent(d.id)}`); toast(`${d.name} removed.`); viewContainers();
        }
        return;
      case 'stack-install': {
        const app = state.apps.find((item) => item.id === d.id);
        if (!app?.stack) { toast('Stack details are no longer available. Refresh the page.'); return; }
        if (app.installed && !await confirmBox(
          `Update ${app.name} stack?`,
          'Nook will update the Compose project and remove orphaned services. App files and named volumes are kept.',
          'Update stack',
        )) return;
        const result = await monitorAppInstall(app, app.installed, () => api('POST', `/api/apps/${encodeURIComponent(app.id)}/install`));
        if (result.status === 'failed') toast(result.error || 'Stack installation failed.');
        return;
      }
      case 'stack-remove':
        if (await confirmBox(
          `Remove ${d.name} stack?`,
          'Compose removes the stack containers and networks. App files and named volumes are kept.',
          'Remove stack',
        )) {
          await api('DELETE', `/api/apps/${encodeURIComponent(d.id)}/stack`);
          toast(`${d.name} stack removed.`);
          return go(state.view);
        }
        return;
      case 'install':
        el.disabled = true; el.textContent = 'Installing… this can take a minute';
        await api('POST', `/api/apps/${encodeURIComponent(d.id)}/install`);
        toast(`${d.name} is installed and running.`); return viewStore();
      case 'mountdisk':
        if (await confirmBox(`Mount ${d.label}?`, 'Nook will mount this existing filesystem under /mnt/nook and enable it for future boots. No data will be formatted or erased.', 'Mount disk')) {
          await api('POST', '/api/disks/mount', { uuid: d.uuid }); toast(`${d.label} mounted.`); return viewStorage();
        }
        return;
      case 'formatdisk': {
        const confirmation = await ask(`Format ${d.label}?`, `This permanently erases all data on ${d.device}. Type FORMAT exactly to continue.`, '', 'Format as ext4');
        if (confirmation !== 'FORMAT') return;
        await api('POST', '/api/disks/format', { device: d.device, filesystem: 'ext4' });
        toast(`${d.device} formatted as ext4.`);
        return viewStorage();
      }
      case 'unmountdisk':
        if (await confirmBox(`Unmount ${d.label}?`, 'Services using this disk may stop working. The disk will not be mounted automatically on future boots.', 'Unmount disk')) {
          await api('POST', `/api/disks/${encodeURIComponent(d.uuid)}/unmount`); toast(`${d.label} unmounted.`); return viewStorage();
        }
        return;
      case 'deleteshare':
        if (await confirmBox(`Remove share ${d.name}?`, 'This removes the Samba share configuration but does not delete its files.', 'Remove share')) {
          await api('DELETE', `/api/shares/${encodeURIComponent(d.name)}`); toast(`${d.name} share removed.`); return loadFileShares();
        }
        return;
      case 'networkmount': return showNetworkMountForm();
      case 'deletenetworkmount':
        if (await confirmBox(`Unmount ${d.name}?`, 'This disconnects the network share. Files on the remote server are not deleted.', 'Unmount share')) {
          await api('DELETE', `/api/network-mounts/${encodeURIComponent(d.id)}`);
          state.path = '';
          toast(`${d.name} unmounted.`);
          return viewFiles();
        }
        return;
      case 'open':
        if (contextMenu) contextMenu.hidden = true;
        state.path = d.path; return viewFiles();
      case 'sharefolder':
        if (contextMenu) contextMenu.hidden = true;
        return shareFolder(d.path, d.name);
      case 'preview': return previewFile(d.path, d.name);
      case 'edittext': return editTextFile(d.path, d.name);
      case 'download': location.href = '/api/files/download?path=' + encodeURIComponent(d.path); return;
      case 'upload': return $('#picker').click();
      case 'newfile': {
        const name = await ask('New text file', 'File name (for example notes.txt)', 'new-file.txt', 'Create file');
        if (!name) return;
        await api('POST', '/api/files/create', { path: state.path, name });
        toast(`${name} created.`);
        return editTextFile((state.path ? state.path + '/' : '') + name, name);
      }
      case 'mkdir': {
        const name = await ask('New folder', 'Folder name', '', 'Create folder');
        if (name) { await api('POST', '/api/files/mkdir', { path: state.path, name }); viewFiles(); }
        return;
      }
      case 'rename': {
        const name = await ask('Rename', 'New name', d.name, 'Save name');
        if (name && name !== d.name) { await api('POST', '/api/files/rename', { path: d.path, name }); viewFiles(); }
        return;
      }
      case 'delete':
        if (await confirmBox(`Delete ${d.name}?`, 'This permanently deletes it from the server.', 'Delete')) {
          await api('DELETE', '/api/files?path=' + encodeURIComponent(d.path)); viewFiles();
        }
        return;
    }
    if (d.path !== undefined && (el.closest('.crumbs') || el.closest('.file-shortcut'))) { state.path = d.path; viewFiles(); }
  } catch (err) {
    toast(err.message);
    if (state.view === 'home') go('home'); else if (state.view === 'containers') viewContainers(); else if (state.view === 'store') viewStore(); else if (state.view === 'storage') viewStorage(); else if (state.view === 'files') viewFiles();
  }
});

boot();
