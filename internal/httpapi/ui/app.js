(() => {
  'use strict';

  const state = {
    csrfToken: '',
    projects: [],
    jobs: [],
    requests: [],
    activeJobId: '',
    eventSource: null,
    timerId: null,
    jobStartedAt: null,
    pendingConfirm: null,
    filter: '',
  };

  const el = {
    versionTag: document.getElementById('version-tag'),
    topbarActions: document.getElementById('topbar-actions'),
    activePill: document.getElementById('active-pill'),
    refreshBtn: document.getElementById('refresh-btn'),
    logoutBtn: document.getElementById('logout-btn'),
    loginView: document.getElementById('login-view'),
    loginForm: document.getElementById('login-form'),
    tokenInput: document.getElementById('operator-token'),
    toggleTokenBtn: document.getElementById('toggle-token-btn'),
    loginError: document.getElementById('login-error'),
    loginSubmit: document.getElementById('login-submit'),
    appView: document.getElementById('app-view'),
    requestsSection: document.getElementById('requests-section'),
    requestsList: document.getElementById('requests-list'),
    jobPanel: document.getElementById('job-panel'),
    jobHeading: document.getElementById('job-heading'),
    jobStatePill: document.getElementById('job-state-pill'),
    jobStepPill: document.getElementById('job-step-pill'),
    jobElapsed: document.getElementById('job-elapsed'),
    autoscrollToggle: document.getElementById('autoscroll-toggle'),
    copyLogBtn: document.getElementById('copy-log-btn'),
    cancelJobBtn: document.getElementById('cancel-job-btn'),
    closeJobBtn: document.getElementById('close-job-btn'),
    jobError: document.getElementById('job-error'),
    jobLog: document.getElementById('job-log'),
    filterInput: document.getElementById('filter-input'),
    projectsError: document.getElementById('projects-error'),
    projectsList: document.getElementById('projects-list'),
    jobsList: document.getElementById('jobs-list'),
    confirmDialog: document.getElementById('confirm-dialog'),
    confirmTitle: document.getElementById('confirm-title'),
    confirmSummary: document.getElementById('confirm-summary'),
    confirmCommands: document.getElementById('confirm-commands'),
    confirmNote: document.getElementById('confirm-note'),
    confirmSubmitBtn: document.getElementById('confirm-submit-btn'),
  };

  // Fallback for browsers without native dialog closedby="any" light dismiss.
  if (!('closedBy' in HTMLDialogElement.prototype)) {
    const outside = (e, dialog) => {
      const r = dialog.getBoundingClientRect();
      return e.clientX < r.left || e.clientX > r.right || e.clientY < r.top || e.clientY > r.bottom;
    };
    let pressedOutside = false;
    el.confirmDialog.addEventListener('pointerdown', (e) => {
      pressedOutside = outside(e, el.confirmDialog);
    });
    el.confirmDialog.addEventListener('pointerup', (e) => {
      if (pressedOutside && outside(e, el.confirmDialog)) {
        el.confirmDialog.close();
      }
    });
  }

  function make(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined) node.textContent = text;
    return node;
  }

  function clear(node) {
    node.replaceChildren();
  }

  async function api(path, options = {}) {
    const headers = Object.assign({ Accept: 'application/json' }, options.headers || {});
    if (options.method && options.method !== 'GET') {
      headers['Content-Type'] = 'application/json';
      if (state.csrfToken) {
        headers['X-CSRF-Token'] = state.csrfToken;
      }
    }
    const resp = await fetch(path, Object.assign({}, options, { headers, credentials: 'same-origin' }));
    if (resp.status === 401 && path !== '/api/login') {
      showLogin();
      throw new Error('Session expired, please sign in again');
    }
    const text = await resp.text();
    let data = null;
    try {
      data = text ? JSON.parse(text) : null;
    } catch {
      data = null;
    }
    if (!resp.ok) {
      throw new Error((data && data.error) || text.trim() || `HTTP ${resp.status}`);
    }
    return data;
  }

  function showLogin() {
    stopStream();
    state.csrfToken = '';
    el.appView.hidden = true;
    el.topbarActions.hidden = true;
    el.loginView.hidden = false;
    el.loginError.textContent = '';
    el.tokenInput.value = '';
    el.tokenInput.focus();
  }

  function showApp() {
    el.loginView.hidden = true;
    el.appView.hidden = false;
    el.topbarActions.hidden = false;
  }

  function formatDuration(startIso, endIso) {
    if (!startIso) return '';
    const start = Date.parse(startIso);
    const end = endIso ? Date.parse(endIso) : Date.now();
    if (Number.isNaN(start) || Number.isNaN(end)) return '';
    const sec = Math.max(0, Math.floor((end - start) / 1000));
    const m = Math.floor(sec / 60);
    const s = sec % 60;
    return m > 0 ? `${m}m ${s}s` : `${s}s`;
  }

  function formatTime(iso) {
    if (!iso) return '';
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return iso;
    return d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' });
  }

  function anyRunningJob() {
    return state.jobs.find((j) => j.state === 'running') || null;
  }

  function updateRunningIndicator() {
    const running = anyRunningJob();
    if (running) {
      const target = running.service ? `${running.project}/${running.service}` : running.project;
      el.activePill.textContent = `${running.action} ${target} (${running.step || 'running'})`;
      el.activePill.hidden = false;
    } else {
      el.activePill.hidden = true;
    }
  }

  function renderRequests() {
    const pending = state.requests.filter((r) => r.state === 'pending');
    clear(el.requestsList);
    el.requestsSection.hidden = pending.length === 0;
    const busy = Boolean(anyRunningJob());
    for (const req of pending) {
      const row = make('div', 'request-row');
      const info = make('div', '');
      const target = req.service ? `${req.project} / ${req.service}` : req.project;
      const title = make('div', 'request-title', `${req.agent} requested ${req.action} on ${target}`);
      const meta = make('div', 'muted', `Expires ${formatTime(req.expires)} · ${(req.commands || []).join(' && ')}`);
      info.append(title, meta);

      const actions = make('div', 'project-actions');
      const approveBtn = make('button', 'btn btn-small btn-primary', 'Approve & Run');
      approveBtn.type = 'button';
      approveBtn.disabled = busy;
      approveBtn.addEventListener('click', () => approveRequest(req.id));
      const rejectBtn = make('button', 'btn btn-small btn-danger', 'Reject');
      rejectBtn.type = 'button';
      rejectBtn.addEventListener('click', () => rejectRequest(req.id));
      actions.append(approveBtn, rejectBtn);
      row.append(info, actions);
      el.requestsList.append(row);
    }
  }

  function renderProjects() {
    clear(el.projectsList);
    const q = state.filter.trim().toLowerCase();
    const busy = Boolean(anyRunningJob());
    let shown = 0;

    for (const proj of state.projects) {
      const projMatches = !q || proj.alias.toLowerCase().includes(q) || proj.name.toLowerCase().includes(q);
      const services = projMatches
        ? proj.services
        : proj.services.filter((s) =>
            s.name.toLowerCase().includes(q) ||
            (s.containers || []).some((c) => (c.name || '').toLowerCase().includes(q))
          );
      if (!projMatches && services.length === 0) continue;
      shown++;

      const card = make('article', 'project-card');
      const head = make('div', 'project-head');
      const titleWrap = make('div', 'project-title');
      titleWrap.append(make('span', '', proj.alias));

      let badgeClass = 'status-pill ok';
      if (proj.total === 0) badgeClass = 'status-pill warn';
      else if (proj.running < proj.total) badgeClass = 'status-pill err';
      titleWrap.append(make('span', badgeClass, `${proj.running}/${proj.total} running`));

      const projActions = make('div', 'project-actions');
      const rebuildProjBtn = make('button', 'btn btn-small btn-primary', 'Rebuild project');
      rebuildProjBtn.type = 'button';
      rebuildProjBtn.disabled = busy;
      rebuildProjBtn.addEventListener('click', () => askConfirm({
        project: proj.alias,
        service: '',
        action: 'rebuild',
        commands: proj.rebuild_commands || [],
        note: 'Builds new images with --no-cache --pull while running containers stay up, then force-recreates the project.',
      }));

      const restartProjBtn = make('button', 'btn btn-small', 'Restart project');
      restartProjBtn.type = 'button';
      restartProjBtn.disabled = busy;
      restartProjBtn.addEventListener('click', () => askConfirm({
        project: proj.alias,
        service: '',
        action: 'restart',
        commands: proj.restart_commands || [],
        note: 'Restarts all existing containers in this project without rebuilding images.',
      }));

      projActions.append(rebuildProjBtn, restartProjBtn);
      head.append(titleWrap, projActions);
      card.append(head);

      const ul = make('ul', 'service-list');
      for (const svc of services) {
        const li = make('li', 'service-row');
        const info = make('div', 'service-info');
        const nameLine = make('div', 'service-name-line');
        nameLine.append(make('span', '', svc.name));
        nameLine.append(make('span', 'meta-pill', svc.has_build ? 'build' : 'image'));

        const statePill = make('span', 'status-pill');
        if (svc.total === 0) {
          statePill.classList.add('warn');
          statePill.textContent = 'not created';
        } else if (svc.running === svc.total) {
          statePill.classList.add('ok');
          statePill.textContent = 'running';
        } else {
          statePill.classList.add('err');
          statePill.textContent = `${svc.running}/${svc.total}`;
        }
        nameLine.append(statePill);

        const statusDetail = svc.containers && svc.containers.length > 0
          ? svc.containers.map((c) => `${c.name}: ${c.status || c.state}`).join(' · ')
          : (svc.image || 'No containers yet');
        info.append(nameLine, make('div', 'service-status', statusDetail));

        const actions = make('div', 'service-actions');
        const rebuildBtn = make('button', 'btn btn-small btn-primary', 'Rebuild');
        rebuildBtn.type = 'button';
        rebuildBtn.disabled = busy;
        rebuildBtn.addEventListener('click', () => askConfirm({
          project: proj.alias,
          service: svc.name,
          action: 'rebuild',
          commands: svc.rebuild_commands || [],
          note: svc.has_build
            ? 'Builds this service with --no-cache --pull while the old container stays running, then recreates only this service.'
            : 'Pulls the latest image while the old container stays running, then recreates only this service.',
        }));

        const restartBtn = make('button', 'btn btn-small', 'Restart');
        restartBtn.type = 'button';
        restartBtn.disabled = busy;
        restartBtn.addEventListener('click', () => askConfirm({
          project: proj.alias,
          service: svc.name,
          action: 'restart',
          commands: svc.restart_commands || [],
          note: 'Restarts only this service container.',
        }));

        actions.append(rebuildBtn, restartBtn);
        li.append(info, actions);
        ul.append(li);
      }

      card.append(ul);
      el.projectsList.append(card);
    }

    if (shown === 0) {
      el.projectsList.append(make('p', 'muted', state.projects.length === 0
        ? 'No Compose projects found under projects_root.'
        : 'No projects or services match the current filter.'));
    }
  }

  function renderJobs() {
    clear(el.jobsList);
    if (state.jobs.length === 0) {
      el.jobsList.append(make('p', 'muted', 'No jobs run yet in this session.'));
      return;
    }
    const table = make('table', 'jobs-table');
    const thead = make('thead');
    const headRow = make('tr');
    for (const label of ['Started', 'Target', 'Action', 'State', 'Duration', 'Source', '']) {
      headRow.append(make('th', '', label));
    }
    thead.append(headRow);
    const tbody = make('tbody');

    for (const job of state.jobs) {
      const tr = make('tr');
      const target = job.service ? `${job.project} / ${job.service}` : job.project;
      tr.append(make('td', 'mono', formatTime(job.started)));
      tr.append(make('td', '', target));
      tr.append(make('td', '', job.action));
      const stateTd = make('td');
      stateTd.append(make('span', `status-pill ${job.state}`, job.state));
      tr.append(stateTd);
      tr.append(make('td', 'mono', formatDuration(job.started, job.finished)));
      tr.append(make('td', 'muted', job.source));
      const actionTd = make('td');
      const viewBtn = make('button', 'btn btn-small', job.id === state.activeJobId ? 'Viewing' : 'Log');
      viewBtn.type = 'button';
      viewBtn.addEventListener('click', () => openJob(job.id));
      actionTd.append(viewBtn);
      tr.append(actionTd);
      tbody.append(tr);
    }
    table.append(thead, tbody);
    el.jobsList.append(table);
  }

  function askConfirm(spec) {
    state.pendingConfirm = spec;
    const target = spec.service ? `${spec.project} / ${spec.service}` : `${spec.project} (entire project)`;
    el.confirmTitle.textContent = `${spec.action === 'rebuild' ? 'Rebuild' : 'Restart'} ${target}`;
    el.confirmSummary.textContent = 'The following fixed Docker Compose commands will run:';
    el.confirmCommands.textContent = (spec.commands || []).join('\n');
    el.confirmNote.textContent = spec.note || '';
    el.confirmSubmitBtn.textContent = spec.action === 'rebuild' ? 'Run rebuild' : 'Restart';
    el.confirmDialog.returnValue = '';
    el.confirmDialog.showModal();
  }

  el.confirmDialog.addEventListener('close', () => {
    const choice = el.confirmDialog.returnValue;
    el.confirmDialog.returnValue = '';
    const spec = state.pendingConfirm;
    state.pendingConfirm = null;
    if (choice === 'confirm' && spec) {
      startJob(spec.project, spec.service, spec.action);
    }
  });

  async function startJob(project, service, action) {
    el.projectsError.textContent = '';
    try {
      const job = await api('/api/jobs', {
        method: 'POST',
        body: JSON.stringify({ project, service, action }),
      });
      await refreshAll();
      openJob(job.id);
    } catch (err) {
      el.projectsError.textContent = err.message;
    }
  }

  async function approveRequest(id) {
    el.projectsError.textContent = '';
    try {
      const res = await api(`/api/requests/${encodeURIComponent(id)}/approve`, { method: 'POST', body: '{}' });
      await refreshAll();
      if (res && res.job && res.job.id) {
        openJob(res.job.id);
      }
    } catch (err) {
      el.projectsError.textContent = err.message;
    }
  }

  async function rejectRequest(id) {
    el.projectsError.textContent = '';
    try {
      await api(`/api/requests/${encodeURIComponent(id)}/reject`, { method: 'POST', body: '{}' });
      await refreshAll();
    } catch (err) {
      el.projectsError.textContent = err.message;
    }
  }

  function stopStream() {
    if (state.eventSource) {
      state.eventSource.close();
      state.eventSource = null;
    }
    if (state.timerId) {
      clearInterval(state.timerId);
      state.timerId = null;
    }
  }

  function updateJobHeader(job) {
    const target = job.service ? `${job.project} / ${job.service}` : job.project;
    el.jobHeading.textContent = `${job.action}: ${target}`;
    el.jobStatePill.className = `status-pill ${job.state}`;
    el.jobStatePill.textContent = job.state;
    el.jobStepPill.textContent = job.step ? `step: ${job.step}` : '';
    el.jobStepPill.hidden = !job.step;
    el.cancelJobBtn.hidden = job.state !== 'running';
    el.jobError.textContent = job.error || '';
    state.jobStartedAt = job.started;
    el.jobElapsed.textContent = formatDuration(job.started, job.finished);
  }

  function openJob(id) {
    stopStream();
    state.activeJobId = id;
    el.jobPanel.hidden = false;
    el.jobLog.textContent = '';
    el.jobError.textContent = '';
    renderJobs();

    const es = new EventSource(`/api/jobs/${encodeURIComponent(id)}/stream`, { withCredentials: true });
    state.eventSource = es;

    state.timerId = setInterval(() => {
      if (state.jobStartedAt) {
        el.jobElapsed.textContent = formatDuration(state.jobStartedAt, null);
      }
    }, 1000);

    es.addEventListener('state', (evt) => {
      try {
        const job = JSON.parse(evt.data);
        updateJobHeader(job);
      } catch {
        // ignore malformed frame
      }
    });

    es.addEventListener('log', (evt) => {
      try {
        const msg = JSON.parse(evt.data);
        if (msg.chunk) {
          el.jobLog.textContent += msg.chunk;
          if (el.autoscrollToggle.checked) {
            el.jobLog.scrollTop = el.jobLog.scrollHeight;
          }
        }
      } catch {
        // ignore malformed frame
      }
    });

    es.addEventListener('done', (evt) => {
      try {
        const job = JSON.parse(evt.data);
        updateJobHeader(job);
      } catch {
        // ignore
      }
      stopStream();
      refreshAll();
    });

    es.onerror = () => {
      stopStream();
      // Fallback: fetch final snapshot once if stream dropped.
      api(`/api/jobs/${encodeURIComponent(id)}`).then((detail) => {
        if (detail) {
          updateJobHeader(detail);
          el.jobLog.textContent = detail.log || '';
        }
        refreshAll();
      }).catch(() => {});
    };
  }

  async function refreshAll() {
    try {
      const [projRes, jobsRes, reqRes] = await Promise.all([
        api('/api/projects'),
        api('/api/jobs'),
        api('/api/requests'),
      ]);
      state.projects = (projRes && projRes.projects) || [];
      state.jobs = (jobsRes && jobsRes.jobs) || [];
      state.requests = (reqRes && reqRes.requests) || [];
      el.projectsError.textContent = '';
      updateRunningIndicator();
      renderRequests();
      renderProjects();
      renderJobs();

      const running = anyRunningJob();
      if (running && !state.activeJobId) {
        openJob(running.id);
      }
    } catch (err) {
      el.projectsError.textContent = err.message;
    }
  }

  el.toggleTokenBtn.addEventListener('click', () => {
    const show = el.tokenInput.type === 'password';
    el.tokenInput.type = show ? 'text' : 'password';
    el.toggleTokenBtn.textContent = show ? 'Hide' : 'Show';
    el.toggleTokenBtn.setAttribute('aria-pressed', String(show));
  });

  el.loginForm.addEventListener('submit', async (evt) => {
    evt.preventDefault();
    el.loginError.textContent = '';
    const token = el.tokenInput.value;
    if (!token) {
      el.loginError.textContent = 'Enter your operator token.';
      el.tokenInput.focus();
      return;
    }
    el.loginSubmit.disabled = true;
    try {
      const res = await api('/api/login', {
        method: 'POST',
        body: JSON.stringify({ token }),
      });
      state.csrfToken = (res && res.csrf_token) || '';
      el.tokenInput.value = '';
      showApp();
      await refreshAll();
    } catch (err) {
      el.loginError.textContent = err.message;
      el.tokenInput.focus();
    } finally {
      el.loginSubmit.disabled = false;
    }
  });

  el.logoutBtn.addEventListener('click', async () => {
    try {
      await api('/api/logout', { method: 'POST', body: '{}' });
    } catch {
      // clear UI regardless
    }
    showLogin();
  });

  el.refreshBtn.addEventListener('click', () => refreshAll());
  el.filterInput.addEventListener('input', () => {
    state.filter = el.filterInput.value;
    renderProjects();
  });

  el.cancelJobBtn.addEventListener('click', async () => {
    if (!state.activeJobId) return;
    try {
      await api(`/api/jobs/${encodeURIComponent(state.activeJobId)}/cancel`, { method: 'POST', body: '{}' });
    } catch (err) {
      el.jobError.textContent = err.message;
    }
  });

  el.closeJobBtn.addEventListener('click', () => {
    stopStream();
    state.activeJobId = '';
    el.jobPanel.hidden = true;
    renderJobs();
  });

  el.copyLogBtn.addEventListener('click', async () => {
    try {
      await navigator.clipboard.writeText(el.jobLog.textContent || '');
      el.copyLogBtn.textContent = 'Copied';
      setTimeout(() => { el.copyLogBtn.textContent = 'Copy log'; }, 1500);
    } catch {
      el.copyLogBtn.textContent = 'Copy failed';
      setTimeout(() => { el.copyLogBtn.textContent = 'Copy log'; }, 1500);
    }
  });

  async function init() {
    try {
      const sess = await api('/api/session');
      if (sess && sess.version) {
        const rev = sess.revision && sess.revision !== 'unknown' ? ` (${sess.revision.slice(0, 7)})` : '';
        el.versionTag.textContent = `${sess.version}${rev}`;
      }
      if (sess && sess.authenticated) {
        state.csrfToken = sess.csrf_token || '';
        showApp();
        await refreshAll();
      } else {
        showLogin();
      }
    } catch {
      showLogin();
    }
  }

  init();
})();
