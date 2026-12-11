'use strict';
const $ = (s) => document.querySelector(s);
const root = $('#app');
const esc = (s) => String(s).replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));

const state = { user: '', view: 'home', path: '', timer: null, apps: [] };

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
  main().innerHTML = `<div class="head home-head">
      <div><div class="eyebrow">YOUR HOME SERVER</div><h1>Welcome home, ${esc(state.user)}</h1><div class="hostline"><i class="online-dot"></i><span id="host">Loading server...</span></div></div>
      <button class="btn primary" data-nav="store"><span aria-hidden="true">＋</span> Add app</button>
    </div>
    <div id="band"></div><div id="meta" class="meta"></div>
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
      const disk = s.disks.slice().sort((a, b) => b.total - a.total)[0];
      const dp = disk ? pct(disk.used, disk.total) : 0;
      $('#band').innerHTML = `<div class="band">
        <div class="metric-card"><div class="metric-top"><span class="metric-icon cpu">◌</span><span class="k">Processor</span></div><div class="v">${Math.round(s.cpu_percent)}<small>%</small></div>${gauge(Math.round(s.cpu_percent))}</div>
        <div class="metric-card"><div class="metric-top"><span class="metric-icon memory">▥</span><span class="k">Memory</span></div><div class="v">${fmtBytes(s.mem_used)} <small>of ${fmtBytes(s.mem_total)}</small></div>${gauge(mp)}</div>
        <div class="metric-card"><div class="metric-top"><span class="metric-icon storage">◫</span><span class="k">Storage${disk ? ' · ' + esc(disk.mount) : ''}</span></div><div class="v">${disk ? fmtBytes(disk.used) + ' <small>of ' + fmtBytes(disk.total) + '</small>' : '<small>No disks found</small>'}</div>${gauge(dp)}</div>
      </div>`;
      $('#meta').innerHTML = [
        `Up ${fmtUptime(s.uptime_seconds)}`,
        `Download ${fmtBytes(s.rx_per_sec)}/s`, `Upload ${fmtBytes(s.tx_per_sec)}/s`,
        s.load.length ? `Load ${s.load.map((n) => n.toFixed(2)).join(' ')}` : '',
        s.temp_c != null ? `${s.temp_c.toFixed(0)}°C` : '',
      ].filter(Boolean).map((t) => `<span>${esc(t)}</span>`).join('');
    } catch (e) { /* keep last values */ }
  };
  const refreshTiles = async () => {
    try {
      const list = await api('GET', '/api/containers');
      list.sort((a, b) => (b.state === 'running') - (a.state === 'running'));
      $('#tiles').innerHTML = `<div class="tiles">${filesTile}${list.map(tile).join('')}</div>`
        + (list.length ? '' : `<div class="empty app-empty"><b>No other apps yet.</b><br>Browse the App store to install your first service.</div>`);
    } catch (e) {
      $('#tiles').innerHTML = `<div class="tiles">${filesTile}</div><div class="empty app-empty"><b>Docker isn't reachable.</b><br>${esc(e.message)}</div>`;
    }
  };
  const tick = () => { refreshStats(); refreshTiles(); };
  tick();
  state.timer = setInterval(tick, 4000);
}

function tile(c) {
  const app = state.apps.find((item) => item.id === c.app);
  const ports = c.ports || [];
  const inner = `<div class="app-tile-top"><span class="app-icon">${esc(app?.icon || '📦')}</span><i class="dot ${esc(c.state)}"></i></div>
    <span class="nm">${esc(c.name)}</span><span class="sub">${esc(c.image)}</span>
    <span class="st"><i class="dot ${esc(c.state)}"></i>${esc(c.state === 'running' && ports.length ? 'Open on port ' + ports[0] : c.status)}</span>`;
  if (c.state === 'running' && ports.length) {
    return `<a class="tile app-tile" href="http://${esc(location.hostname)}:${ports[0]}" target="_blank" rel="noopener">${inner}</a>`;
  }
  return `<div class="tile app-tile">${inner}</div>`;
}

/* ---------- containers ---------- */
async function viewContainers() {
  main().innerHTML = `<div class="head"><h1>Containers</h1><span class="sub">Everything running through Docker on this server.</span></div><div id="list"></div>`;
  try {
    const list = await api('GET', '/api/containers');
    $('#list').innerHTML = list.length ? `<div class="scroll"><table><thead><tr><th>Name</th><th>Image</th><th>Status</th><th></th></tr></thead><tbody>${list.map((c) => `
      <tr><td><b>${esc(c.name)}</b></td><td class="sub">${esc(c.image)}</td>
      <td><i class="dot ${esc(c.state)}"></i> ${esc(c.status)}</td>
      <td class="act">
        ${c.state === 'running'
          ? `<button class="btn sm" data-act="cstop" data-id="${esc(c.id)}">Stop</button> <button class="btn sm" data-act="crestart" data-id="${esc(c.id)}">Restart</button>`
          : `<button class="btn sm" data-act="cstart" data-id="${esc(c.id)}">Start</button>`}
        <button class="btn sm" data-act="clogs" data-id="${esc(c.id)}" data-name="${esc(c.name)}">Logs</button>
        <button class="btn sm danger" data-act="cremove" data-id="${esc(c.id)}" data-name="${esc(c.name)}">Remove</button>
      </td></tr>`).join('')}</tbody></table></div>`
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
  main().innerHTML = `<div class="head"><h1>App store</h1><span class="sub">One click installs an app and keeps it running. App data is stored in Files / Data.</span></div><div id="cards"></div>`;
  try {
    const apps = await api('GET', '/api/apps');
    state.apps = apps;
    $('#cards').innerHTML = `<div class="cards">${apps.map((a) => `<div class="card">
      <div class="ic" aria-hidden="true">${esc(a.icon || '📦')}</div><h3>${esc(a.name)}</h3><p>${esc(a.description)}</p>
      <button class="btn ${a.installed ? '' : 'primary'}" data-act="appedit" data-id="${esc(a.id)}">${a.installed ? 'Edit install' : `Customize & install ${esc(a.name)}`}</button>
    </div>`).join('')}</div>`;
  } catch (e) { showError(e); }
}

function showAppEditor(app, initial = {}) {
  const dlg = $('#dlg');
  const image = initial.image ?? app.image;
  const ports = initial.ports ?? (app.ports || []).map((p) => `${p.host}:${p.container}`).join('\n');
  const volumes = initial.volumes ?? (app.volumes || []).map((v) => `${v.host}:${v.container}`).join('\n');
  const env = initial.env ?? Object.entries(app.env || {}).map(([k, v]) => `${k}=${v}`).join('\n');
  dlg.innerHTML = `<form id="appEditForm" class="form-card">
    <h2>${app.installed ? 'Edit install' : 'Customize install'}: ${esc(app.name)}</h2>
    <p class="sub">App data stays under Files / Data / ${esc(app.id)}. Use {data} paths for volumes so data remains there.</p>
    <label>Container image<input type="text" name="image" value="${esc(image)}" required></label>
    <label>Ports, one host:container mapping per line<textarea name="ports" rows="4" placeholder="8080:80">${esc(ports)}</textarea></label>
    <label>Volumes, one host:container mapping per line<textarea name="volumes" rows="4" placeholder="{data}/config:/config">${esc(volumes)}</textarea></label>
    <label>Environment, one KEY=value per line<textarea name="env" rows="4" placeholder="TZ=UTC">${esc(env)}</textarea></label>
    ${app.installed ? '<p class="sub">Saving stops and replaces the running container. Changing volume mappings can make the new container use different files; existing data is not deleted.</p>' : ''}
    <div class="form-actions"><button class="btn" type="button" data-act="close">Cancel</button><button class="btn primary" type="submit">${app.installed ? 'Save and redeploy' : 'Install app'}</button></div>
  </form>`;
  dlg.showModal();
  $('#appEditForm').addEventListener('submit', async (e) => {
    e.preventDefault();
    const form = e.currentTarget;
    const values = Object.fromEntries(new FormData(form).entries());
    let settings;
    try {
      settings = {
        image: String(values.image).trim(),
        ports: String(values.ports).split(/\r?\n/).map((line) => line.trim()).filter(Boolean).map((line) => {
          const parts = line.split(':');
          if (parts.length !== 2 || !parts.every((part) => /^\d+$/.test(part))) throw new Error('Ports must use host:container on each line.');
          return { host: Number(parts[0]), container: Number(parts[1]) };
        }),
        volumes: String(values.volumes).split(/\r?\n/).map((line) => line.trim()).filter(Boolean).map((line) => {
          const split = line.indexOf(':');
          if (split < 1 || split === line.length - 1 || line.indexOf(':', split + 1) !== -1) throw new Error('Volumes must use host:container on each line.');
          return { host: line.slice(0, split), container: line.slice(split + 1) };
        }),
        env: String(values.env).split(/\r?\n/).filter((line) => line.trim() !== '').reduce((out, line) => {
          const split = line.indexOf('=');
          if (split < 1) throw new Error('Environment variables must use KEY=value on each line.');
          out[line.slice(0, split).trim()] = line.slice(split + 1);
          return out;
        }, {}),
      };
    } catch (err) { toast(err.message); return; }

    dlg.close();
    const description = app.installed
      ? 'Nook will stop and replace the existing container. Files are preserved, but changed volume mappings can point to different folders.'
      : 'Nook will pull this image and create a container with the selected ports, volumes, and environment.';
    if (!await confirmBox(app.installed ? `Redeploy ${app.name}?` : `Install ${app.name}?`, description, app.installed ? 'Save and redeploy' : 'Install app')) {
      return showAppEditor(app, values);
    }
    try {
      const result = await api('POST', `/api/apps/${encodeURIComponent(app.id)}/install`, settings);
      dlg.close();
      toast(result.warning || (app.installed ? `${app.name} updated.` : `${app.name} installed.`));
      viewStore();
    } catch (err) {
      toast(err.message);
      showAppEditor(app, values);
    }
  });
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
  main().innerHTML = `<div class="head"><h1>Storage</h1><span class="sub">Mount existing disks and manage Samba shares.</span></div>
    <h2>Disks</h2><p class="sub">Only partitions with an existing filesystem are listed. Nook never formats disks. Mounts are persistent across reboots.</p><div id="disks"></div>
    <h2 style="margin-top:30px">Samba shares</h2><p class="sub">New shares use your Nook username and password. Nook syncs the password to Samba at sign-in; a matching Linux account and Samba installation are required. Share folders must also be accessible to that account.</p>
    <div id="shares"></div>
    <form id="shareForm" class="form-card">
      <h3>Create a share</h3>
      <label>Share name<input type="text" name="name" maxlength="80" required></label>
      <label>Folder path<input type="text" name="path" placeholder="/mnt/nook/media" required></label>
      <p class="sub">Samba account: <b>${esc(state.user)}</b></p>
      <label class="check"><input type="checkbox" name="read_only" checked> Read-only</label>
      <button class="btn primary" type="submit">Create share</button>
    </form>`;

  try {
    const disks = await api('GET', '/api/disks');
    $('#disks').innerHTML = disks.length ? `<div class="scroll"><table><thead><tr><th>Device</th><th>Label</th><th>Filesystem</th><th>Size</th><th>Mount</th><th></th></tr></thead><tbody>${disks.map((d) => `<tr>
      <td><code>${esc(d.device)}</code></td><td>${esc(d.label || '—')}</td><td>${esc(d.fs)}</td><td>${esc(d.size)}</td><td>${esc(d.mount || 'Not mounted')}</td>
      <td class="act">${d.managed ? `<button class="btn sm danger" data-act="unmountdisk" data-uuid="${esc(d.uuid)}" data-label="${esc(d.label || d.device)}">Unmount</button>` : d.can_mount ? `<button class="btn sm" data-act="mountdisk" data-uuid="${esc(d.uuid)}" data-label="${esc(d.label || d.device)}">Mount</button>` : `<span class="sub">In use</span>`}</td></tr>`).join('')}</tbody></table></div>`
      : `<div class="empty">No mountable partitions with existing filesystems were found.</div>`;
  } catch (e) { $('#disks').innerHTML = `<div class="empty">${esc(e.message)}</div>`; }
  try {
    const shares = await api('GET', '/api/shares');
    $('#shares').innerHTML = shares.length ? `<div class="scroll"><table><thead><tr><th>Name</th><th>Folder</th><th>User</th><th>Access</th><th></th></tr></thead><tbody>${shares.map((s) => `<tr>
      <td><b>${esc(s.name)}</b></td><td><code>${esc(s.path)}</code></td><td>${esc(s.user)}</td><td>${s.read_only ? 'Read-only' : 'Read/write'}</td>
      <td class="act"><button class="btn sm danger" data-act="deleteshare" data-name="${esc(s.name)}">Remove</button></td></tr>`).join('')}</tbody></table></div>`
      : `<div class="empty">No Nook-managed Samba shares yet.</div>`;
  } catch (e) { $('#shares').innerHTML = `<div class="empty">${esc(e.message)}</div>`; }

  $('#shareForm').addEventListener('submit', async (e) => {
    e.preventDefault();
    const f = new FormData(e.currentTarget);
    try {
      await api('POST', '/api/shares', { name: f.get('name'), path: f.get('path'), read_only: f.has('read_only') });
      toast('Samba share created.');
      viewStorage();
    } catch (err) { toast(err.message); }
  });
}

/* ---------- files ---------- */
async function viewFiles() {
  const p = state.path || '';
  main().innerHTML = `<div class="head files-head"><div><div class="eyebrow">PERSONAL STORAGE</div><h1>Files</h1><p class="sub">Browse and manage the files on your Nook server.</p></div>
      <button class="btn primary" data-act="upload"><span aria-hidden="true">↑</span> Upload files</button></div>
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
          <div class="file-browser-actions"><input type="search" id="fileSearch" placeholder="Search this folder" aria-label="Search this folder"><button class="btn" data-act="mkdir">＋ New folder</button></div>
        </div>
        <div class="file-list-meta"><div id="fileCount" class="files-count sub">Loading files…</div><span>Drop files here to upload</span></div>
        <div id="flist"></div>
      </section>
    </div>
    <input type="file" id="picker" multiple hidden>`;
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
          <button class="file-main" data-act="${action}" data-path="${esc(itemPath)}" data-name="${esc(it.name)}" title="${it.is_dir ? 'Open folder' : kind ? 'Preview file' : 'Download file'}">
            <span class="file-symbol ${it.is_dir ? 'folder' : ''}">${icon}</span><span class="file-detail"><b>${esc(it.name)}</b><small>${detail}</small></span>
          </button>
          <div class="file-actions">
            ${!it.is_dir ? `<button class="icon-button" data-act="download" data-path="${esc(itemPath)}" aria-label="Download ${esc(it.name)}" title="Download">↓</button>` : ''}
            ${!it.is_dir && kind ? `<button class="icon-button" data-act="preview" data-path="${esc(itemPath)}" data-name="${esc(it.name)}" aria-label="Preview ${esc(it.name)}" title="Preview">◉</button>` : ''}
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
  const el = e.target.closest('[data-act],[data-nav],[data-path]');
  if (!el) return;
  if (el.dataset.nav) return go(el.dataset.nav);
  const d = el.dataset;
  try {
    switch (d.act) {
      case 'close': return $('#dlg').close();
      case 'logout': await api('POST', '/api/auth/logout'); return boot();
      case 'cstart': case 'cstop': case 'crestart': {
        el.disabled = true;
        await api('POST', `/api/containers/${encodeURIComponent(d.id)}/${d.act.slice(1)}`);
        return viewContainers();
      }
      case 'clogs': return showLogs(d.id, d.name);
      case 'appedit': {
        const app = state.apps.find((item) => item.id === d.id);
        if (!app) { toast('App details are no longer available. Refresh the App Store.'); return; }
        return showAppEditor(app);
      }
      case 'cremove':
        if (await confirmBox(`Remove ${d.name}?`, 'The container is deleted. Data stored in its app folder is kept.', 'Remove')) {
          await api('DELETE', `/api/containers/${encodeURIComponent(d.id)}`); toast(`${d.name} removed.`); viewContainers();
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
      case 'unmountdisk':
        if (await confirmBox(`Unmount ${d.label}?`, 'Services using this disk may stop working. The disk will not be mounted automatically on future boots.', 'Unmount disk')) {
          await api('POST', `/api/disks/${encodeURIComponent(d.uuid)}/unmount`); toast(`${d.label} unmounted.`); return viewStorage();
        }
        return;
      case 'deleteshare':
        if (await confirmBox(`Remove share ${d.name}?`, 'This removes the Samba share configuration but does not delete its files.', 'Remove share')) {
          await api('DELETE', `/api/shares/${encodeURIComponent(d.name)}`); toast(`${d.name} share removed.`); return viewStorage();
        }
        return;
      case 'open': state.path = d.path; return viewFiles();
      case 'preview': return previewFile(d.path, d.name);
      case 'edittext': return editTextFile(d.path, d.name);
      case 'download': location.href = '/api/files/download?path=' + encodeURIComponent(d.path); return;
      case 'upload': return $('#picker').click();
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
    if (state.view === 'containers') viewContainers(); else if (state.view === 'store') viewStore(); else if (state.view === 'storage') viewStorage();
  }
});

boot();
