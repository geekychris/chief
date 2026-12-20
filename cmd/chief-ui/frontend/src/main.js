import './style.css';
import './app.css';
import '@xterm/xterm/css/xterm.css';
import { Terminal } from '@xterm/xterm';
import { FitAddon } from '@xterm/addon-fit';

import {
  Ping, ListProjects, ListBacklog, GetTask,
  AddProject, RescanProject, ReadProjectFile,
  AddTask, UpdateTask, ReorderTask, DeleteTask,
  CmuxCandidates, CmuxBind, SendTask, SendTasksBatch,
  GetProjectSessions, RevealInFinder, OpenPath, OpenURL,
  OpenClaudeTrace, OpenClaudeTraceForProject,
  InstallAnalyzer,
  HistoryViewerStatus, InstallHistoryViewer, OpenHistoryViewer,
  ListFlags, CountOpenFlags, AnswerFlag,
  ApproveNextTask, SkipNextTask, SnoozeNextTask,
  NextUp, StatsDetailed,
  CodeGraphStatus, InstallCodeGraph, OpenCodeGraph,
  LogSearchStatus, InstallLogSearch, OpenLogSearch,
  Goto, BookmarkList, BookmarkSet,
  OpenTerminal,
  ListBoard, CloudOpen, SuggestDispatch, StartDispatch, ListGates, RespondGate,
  DispatchCatalog, RecipeOptions, ValidateParams, ConsoleConnect, ConsoleSessions,
} from '../wailsjs/go/main/App';

// -------- state --------

const state = {
  projects: [],          // ProjectSummary[]
  selectedProject: '',   // '' = All backlogs
  statusFilter: '',      // '' = all — completed rows inline styled distinctly
  tasks: [],             // BacklogRow[]
  selectedTaskId: '',
  batchSelection: new Set(), // task ids the user has checkboxed for batch-send
  board: {},             // task id → BoardRow (lights; cloud dispatch info)
  pendingSuggestion: null, // DispatchSuggestResponse awaiting confirm in the detail pane
  dispatchUI: null,      // proposal-panel edits (workflow catalog, env, params) for pendingSuggestion
  console: null,         // embedded cloud console (xterm + relay WebSocket) for the selected task
};

// -------- DOM refs --------

const $ = (id) => document.getElementById(id);
const els = {
  status: $('status'),
  btnRefresh: $('btn-refresh'),
  btnAdd: $('btn-add'),
  btnAddTask: $('btn-add-task'),
  projectList: $('project-list'),
  paneTitle: $('pane-title'),
  statusFilter: $('status-filter'),
  backlogBody: $('backlog-body'),
  projectMeta: $('project-meta'),
  pmPath: $('pm-path'),
  pmState: $('pm-state'),
  pmMode: $('pm-mode'),
  pmCreated: $('pm-created'),
  pmConstitution: $('pm-constitution'),
  pmProjectDoc: $('pm-project-doc'),
  detail: $('detail'),
  detailTitle: $('detail-title'),
  detailBody: $('detail-body'),
  detailClose: $('detail-close'),
  btnSendCmux: $('btn-send-cmux'),
  btnEditTask: $('btn-edit-task'),
  btnDeleteTask: $('btn-delete-task'),
  btnSendSelected: $('btn-send-selected'),
  selectAll: $('select-all'),
  // Modal: add-project
  modalAddProject: $('modal-add-project'),
  addProjectPath: $('add-project-path'),
  addProjectName: $('add-project-name'),
  addProjectSpawn: $('add-project-spawn'),
  addProjectError: $('add-project-error'),
  btnAddProjectSave: $('btn-add-project-save'),
  btnAddProjectCancel: $('btn-add-project-cancel'),
  // Modal: add-task
  modalAdd: $('modal-add'),
  addTitle: $('add-title'),
  addCategory: $('add-category'),
  addPriority: $('add-priority'),
  addBody: $('add-body'),
  btnAddSave: $('btn-add-save'),
  btnAddCancel: $('btn-add-cancel'),
  // Modal: edit-task
  modalEdit: $('modal-edit'),
  editId: $('edit-id'),
  editTitle: $('edit-title'),
  editCategory: $('edit-category'),
  editPriority: $('edit-priority'),
  editBody: $('edit-body'),
  btnEditSave: $('btn-edit-save'),
  btnEditCancel: $('btn-edit-cancel'),
  // Modal: cmux picker
  modalCmux: $('modal-cmux'),
  cmuxMatches: $('cmux-matches'),
  cmuxMatchesBlock: $('cmux-matches-block'),
  cmuxAll: $('cmux-all'),
  btnCmuxCancel: $('btn-cmux-cancel'),
  // Sessions block
  pmSessions: $('pm-sessions'),
  pmSessionsBody: $('pm-sessions-body'),
  pmSessionsHint: $('pm-sessions-hint'),
  btnOpenTrace: $('btn-open-trace'),
  btnOpenSessionsDir: $('btn-open-sessions-dir'),
  // History-viewer block
  btnOpenHistory: $('btn-open-history'),
  // pmHistoryHint / pmCodeGraphHint / pmLogSearchHint / pmTerminalHint
  // all point at the single shared toolbar hint element so status
  // messages for the four action buttons appear in one place under the
  // toolbar, not in four separate sections. See index.html #pm-action-hint.
  pmHistoryHint: $('pm-action-hint'),
  btnOpenCodeGraph: $('btn-open-codegraph'),
  pmCodeGraphHint: $('pm-action-hint'),
  btnOpenLogSearch: $('btn-open-logsearch'),
  pmLogSearchHint: $('pm-action-hint'),
  btnOpenTerminal: $('btn-open-terminal'),
  pmTerminalHint: $('pm-action-hint'),
  // Modal: install progress
  modalInstall: $('modal-install'),
  installStatus: $('install-status'),
  installStatusText: $('install-status-text'),
  installLog: $('install-log'),
  installTitle: $('install-title'),
  btnInstallStart: $('btn-install-start'),
  btnInstallClose: $('btn-install-close'),
  // Attention inbox
  btnInbox: $('btn-inbox'),
  inboxBadge: $('inbox-badge'),
  modalInbox: $('modal-inbox'),
  inboxList: $('inbox-list'),
  inboxCountLabel: $('inbox-count-label'),
  btnInboxClose: $('btn-inbox-close'),
  // Next Up modal
  btnNextUp: $('btn-next-up'),
  modalNextUp: $('modal-nextup'),
  nextUpList: $('nextup-list'),
  nextUpCountLabel: $('nextup-count-label'),
  btnNextUpClose: $('btn-nextup-close'),
  // Analytics dashboard
  btnStats: $('btn-stats'),
  modalStats: $('modal-stats'),
  statsCharts: $('stats-charts'),
  statsWindowLabel: $('stats-window-label'),
  statsWindowSelect: $('stats-window-select'),
  btnStatsClose: $('btn-stats-close'),
};

// Current sessions payload (set by loadProjectDocs).
let currentSessions = null;

// -------- wiring --------

els.btnRefresh.addEventListener('click', refreshAll);
els.btnAdd.addEventListener('click', openAddProjectModal);
els.btnAddProjectCancel.addEventListener('click', () => els.modalAddProject.classList.add('hidden'));
els.btnAddProjectSave.addEventListener('click', submitAddProject);
els.btnAddTask.addEventListener('click', openAddTaskModal);
els.statusFilter.addEventListener('change', (e) => {
  state.statusFilter = e.target.value;
  loadBacklog();
});
els.detailClose.addEventListener('click', () => {
  state.selectedTaskId = '';
  els.detail.classList.add('hidden');
  if (state.console && !state.console.popped) disposeConsole();
  renderBacklog();
});
$('console-modal-close').addEventListener('click', () => unpopConsole());
els.btnSendCmux.addEventListener('click', () => sendCurrentTaskToCmux());
els.btnEditTask.addEventListener('click', openEditTaskModal);
els.btnDeleteTask.addEventListener('click', deleteCurrentTask);
els.btnSendSelected.addEventListener('click', sendBatchToCmux);
els.selectAll.addEventListener('change', (e) => toggleSelectAll(e.target.checked));
els.btnAddSave.addEventListener('click', submitAddTask);
els.btnAddCancel.addEventListener('click', () => els.modalAdd.classList.add('hidden'));
els.btnEditSave.addEventListener('click', submitEditTask);
els.btnEditCancel.addEventListener('click', () => els.modalEdit.classList.add('hidden'));
els.btnCmuxCancel.addEventListener('click', () => els.modalCmux.classList.add('hidden'));
els.btnOpenTrace.addEventListener('click', openTraceForCurrentProject);
els.btnOpenSessionsDir.addEventListener('click', () => {
  if (currentSessions?.sessions_dir) OpenPath(currentSessions.sessions_dir);
});
els.btnOpenHistory.addEventListener('click', openHistoryForCurrentProject);
els.btnOpenCodeGraph.addEventListener('click', openCodeGraphForCurrentProject);
els.btnOpenLogSearch.addEventListener('click', openLogSearch);
els.btnOpenTerminal.addEventListener('click', openTerminalForCurrentProject);
els.btnInstallStart.addEventListener('click', runAnalyzerInstall);
els.btnInstallClose.addEventListener('click', () => els.modalInstall.classList.add('hidden'));
els.btnInbox.addEventListener('click', openInbox);
els.btnInboxClose.addEventListener('click', () => els.modalInbox.classList.add('hidden'));
els.btnNextUp.addEventListener('click', openNextUp);
els.btnNextUpClose.addEventListener('click', () => els.modalNextUp.classList.add('hidden'));
els.btnStats.addEventListener('click', openStats);
els.btnStatsClose.addEventListener('click', () => els.modalStats.classList.add('hidden'));
els.statsWindowSelect.addEventListener('change', () => { if (!els.modalStats.classList.contains('hidden')) renderStats(); });
document.addEventListener('keydown', (e) => {
  // Keys typed into an embedded console belong to the remote PTY (Esc,
  // Ctrl-R, …), not to app shortcuts.
  if (e.target && e.target.closest && e.target.closest('.xterm')) return;
  if ((e.metaKey || e.ctrlKey) && e.key === 'r') {
    e.preventDefault();
    refreshAll();
  }
  if (e.key === 'Escape' && !els.detail.classList.contains('hidden')) {
    state.selectedTaskId = '';
    els.detail.classList.add('hidden');
    if (state.console && !state.console.popped) disposeConsole();
    renderBacklog();
  }
  // Bookmark hotkeys (8e23): ⌘1..⌘9 jumps to the pinned project. Only
  // fires with Cmd (not shift/alt/etc.) so number-input in text fields
  // isn't hijacked.
  if ((e.metaKey || e.ctrlKey) && !e.shiftKey && !e.altKey &&
      e.key >= '1' && e.key <= '9') {
    // Don't hijack cmd+digit inside inputs / textareas.
    const t = e.target;
    if (t && (t.tagName === 'INPUT' || t.tagName === 'TEXTAREA' || t.isContentEditable)) return;
    e.preventDefault();
    const slot = parseInt(e.key, 10);
    Goto(slot).then((r) => {
      if (r && r.project_id) {
        selectProject(r.project_id);
        showToast(`⌘${slot} → ${r.project_name}`);
      }
    }).catch((err) => {
      showToast(`⌘${slot}: ${String(err.message || err)}`, true);
    });
  }
});

// Auto-refresh every 5s so live edits show up without clicking.
setInterval(refreshAll, 5000);

// Kick off.
refreshAll();

// -------- actions --------

async function refreshAll() {
  await Promise.all([updateStatus(), loadProjects(), loadBacklog(), refreshInboxBadge()]);
}

// ---- Attention inbox: badge, list, actions.
// Kept isolated so it can be lifted to its own module later.

async function refreshInboxBadge() {
  try {
    const n = await CountOpenFlags();
    if (n > 0) {
      els.inboxBadge.textContent = String(n);
      els.inboxBadge.classList.remove('hidden');
    } else {
      els.inboxBadge.classList.add('hidden');
    }
    // Re-render the list if the modal is open so approvals from CLI/keyboard
    // show up instantly rather than on next open.
    if (!els.modalInbox.classList.contains('hidden')) {
      renderInbox();
    }
  } catch (e) {
    // chiefd down or method missing — silent (status bar already reflects it).
  }
}

async function openInbox() {
  els.modalInbox.classList.remove('hidden');
  await renderInbox();
}

async function renderInbox() {
  els.inboxList.innerHTML = '<div class="empty">Loading…</div>';
  let flags = [];
  try {
    flags = await ListFlags('', true);
  } catch (e) {
    els.inboxList.innerHTML = `<div class="empty">error: ${e}</div>`;
    return;
  }
  els.inboxCountLabel.textContent = flags.length === 0 ? '(nothing)' : `(${flags.length} open)`;
  if (!flags || flags.length === 0) {
    els.inboxList.innerHTML = '<div class="empty">Inbox zero. No unresolved attention flags.</div>';
    return;
  }
  els.inboxList.innerHTML = '';
  for (const f of flags) {
    els.inboxList.appendChild(renderFlagCard(f));
  }
}

function renderFlagCard(f) {
  const card = document.createElement('div');
  card.className = `flag-card urgency-${f.urgency || 'attention'}`;
  card.dataset.flagId = f.id;

  const head = document.createElement('div');
  head.className = 'flag-head';
  head.innerHTML =
    `<span class="flag-project">${escapeHTML(f.project_name || '(unknown)')}</span>` +
    `<span>${escapeHTML(f.urgency)} · ${escapeHTML(f.kind)} · ${relativeTime(f.created_at)}</span>`;
  card.appendChild(head);

  const body = document.createElement('div');
  body.className = 'flag-body';
  body.textContent = f.question || '(no text)';
  card.appendChild(body);

  const actions = document.createElement('div');
  actions.className = 'flag-actions';

  if (f.kind === 'next_task') {
    // Approve/Skip/Snooze buttons for chief-suggested next tasks.
    const approve = document.createElement('button');
    approve.className = 'primary';
    approve.textContent = 'Approve → send to cmux';
    approve.title = 'Inject the suggested task into the project\'s Claude pane';
    approve.addEventListener('click', () => actOnNext('approve', f.id));

    const skip = document.createElement('button');
    skip.textContent = 'Skip';
    skip.addEventListener('click', () => actOnNext('skip', f.id));

    const snoozeInput = document.createElement('input');
    snoozeInput.type = 'text';
    snoozeInput.placeholder = 'snooze mins (e.g. 30)';
    snoozeInput.style.maxWidth = '160px';
    const snoozeBtn = document.createElement('button');
    snoozeBtn.textContent = 'Snooze';
    snoozeBtn.addEventListener('click', () => {
      const m = parseInt(snoozeInput.value, 10);
      if (!m || m <= 0) { showToast('Enter minutes > 0', true); return; }
      actOnNext('snooze', f.id, m);
    });

    actions.append(approve, skip, snoozeInput, snoozeBtn);
  } else {
    // Question flags: text reply → answer.
    const input = document.createElement('input');
    input.type = 'text';
    input.placeholder = 'Reply — press Enter or click Answer';
    input.addEventListener('keydown', (e) => {
      if (e.key === 'Enter') submitAnswer(f.id, input.value);
    });
    const ans = document.createElement('button');
    ans.className = 'primary';
    ans.textContent = 'Answer';
    ans.addEventListener('click', () => submitAnswer(f.id, input.value));

    const dismiss = document.createElement('button');
    dismiss.textContent = 'Dismiss';
    dismiss.title = 'Mark resolved without a reply';
    dismiss.addEventListener('click', async () => {
      try {
        await AnswerFlag(f.id, '', 'dismissed');
        showToast('Dismissed');
        await refreshInboxBadge();
      } catch (e) { showToast(String(e), true); }
    });

    actions.append(input, ans, dismiss);
  }

  card.appendChild(actions);
  return card;
}

async function submitAnswer(flagID, reply) {
  const text = (reply || '').trim();
  if (!text) { showToast('Reply text required', true); return; }
  try {
    await AnswerFlag(flagID, text, 'answered');
    showToast('Answered');
    await refreshInboxBadge();
  } catch (e) {
    showToast(String(e), true);
  }
}

async function actOnNext(kind, flagID, minutes = 0) {
  try {
    if (kind === 'approve') {
      const r = await ApproveNextTask(flagID);
      showToast(`Sent to ${r.surface_ref}`);
    } else if (kind === 'skip') {
      await SkipNextTask(flagID, '');
      showToast('Skipped');
    } else if (kind === 'snooze') {
      const r = await SnoozeNextTask(flagID, '', minutes);
      showToast(`Snoozed until ${new Date(r.until).toLocaleTimeString()}`);
    }
    await refreshInboxBadge();
  } catch (e) {
    showToast(String(e), true);
  }
}

function escapeHTML(s) {
  if (s == null) return '';
  return String(s).replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
}

// ---- Analytics dashboard.
// Inline SVG bar charts (no Chart.js CDN — the app is offline-capable
// and I want to keep the bundled dist small). Two chart shapes:
//   - Timeseries: N days of bars with the count above the bar
//   - Categorical: horizontal bars ranked by count

async function openStats() {
  els.modalStats.classList.remove('hidden');
  await renderStats();
}

async function renderStats() {
  els.statsCharts.innerHTML = '<div class="empty">Loading…</div>';
  const days = parseInt(els.statsWindowSelect.value, 10) || 14;
  let data;
  try {
    data = await StatsDetailed(days);
  } catch (e) {
    els.statsCharts.innerHTML = `<div class="empty">error: ${e}</div>`;
    return;
  }
  els.statsWindowLabel.textContent = `(${days}d window)`;
  els.statsCharts.innerHTML = '';
  // 1. Task velocity (rescan.completed events per day)
  els.statsCharts.appendChild(timeseriesChart('Completions per day', data.completions_per_day, 'var(--good)'));
  // 2. Flags raised per day
  els.statsCharts.appendChild(timeseriesChart('Flags raised per day', data.flags_per_day, 'var(--warn)'));
  // 3. Wake-up pokes per day (task.sent events)
  els.statsCharts.appendChild(timeseriesChart('Wake-up pokes per day', data.wake_pokes_per_day, 'var(--accent-2)'));
  // 4. Urgency distribution — categorical
  els.statsCharts.appendChild(categoricalChart('Notification urgency mix', data.urgency_breakdown, {
    urgent: 'var(--bad)', attention: 'var(--warn)', info: 'var(--text-dim)',
  }));
  // 5. Top categories (pending tasks by category)
  els.statsCharts.appendChild(categoricalChart('Top pending categories', data.category_breakdown, null, 8));
  // 6. Per-project activity (pending + done side by side)
  els.statsCharts.appendChild(stackedProjectChart(data.project_pending, data.project_done));
}

function timeseriesChart(title, points, color) {
  const div = document.createElement('div');
  div.className = 'chart';
  const h3 = document.createElement('h3');
  h3.textContent = title;
  div.appendChild(h3);
  if (!points || points.length === 0) {
    div.classList.add('empty-chart');
    div.appendChild(document.createTextNode('(no data in window)'));
    return div;
  }
  const max = Math.max(1, ...points.map(p => p.count));
  const w = 360, h = 130, pad = 8;
  const bw = (w - pad * 2) / points.length;
  const svgNS = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(svgNS, 'svg');
  svg.setAttribute('viewBox', `0 0 ${w} ${h}`);
  svg.setAttribute('preserveAspectRatio', 'none');
  points.forEach((p, i) => {
    const barH = (p.count / max) * (h - pad * 2);
    const x = pad + i * bw;
    const y = h - pad - barH;
    const rect = document.createElementNS(svgNS, 'rect');
    rect.setAttribute('x', x + 1);
    rect.setAttribute('y', y);
    rect.setAttribute('width', Math.max(1, bw - 2));
    rect.setAttribute('height', barH);
    rect.setAttribute('fill', color);
    rect.setAttribute('opacity', p.count > 0 ? '0.9' : '0.15');
    const t = document.createElementNS(svgNS, 'title');
    t.textContent = `${p.bucket}: ${p.count}`;
    rect.appendChild(t);
    svg.appendChild(rect);
  });
  div.appendChild(svg);
  const legend = document.createElement('div');
  legend.className = 'chart-legend';
  legend.innerHTML = `<span class="lbl">${points[0].bucket}</span><span class="lbl">${points[points.length - 1].bucket}</span><span class="lbl">max ${max}</span>`;
  div.appendChild(legend);
  return div;
}

function categoricalChart(title, bucketMap, colorMap, limit) {
  const div = document.createElement('div');
  div.className = 'chart';
  const h3 = document.createElement('h3');
  h3.textContent = title;
  div.appendChild(h3);
  let entries = Object.entries(bucketMap || {});
  entries.sort((a, b) => b[1] - a[1]);
  if (limit) entries = entries.slice(0, limit);
  if (entries.length === 0) {
    div.classList.add('empty-chart');
    div.appendChild(document.createTextNode('(no data)'));
    return div;
  }
  const max = Math.max(1, ...entries.map(e => e[1]));
  const rowH = 20;
  const w = 360, h = rowH * entries.length + 4;
  const svgNS = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(svgNS, 'svg');
  svg.setAttribute('viewBox', `0 0 ${w} ${h}`);
  svg.setAttribute('preserveAspectRatio', 'none');
  svg.style.height = h + 'px';
  entries.forEach(([label, count], i) => {
    const barW = Math.max(2, (count / max) * (w - 140));
    const rect = document.createElementNS(svgNS, 'rect');
    rect.setAttribute('x', 130);
    rect.setAttribute('y', i * rowH + 2);
    rect.setAttribute('width', barW);
    rect.setAttribute('height', rowH - 4);
    rect.setAttribute('fill', (colorMap && colorMap[label]) || 'var(--accent-2)');
    rect.setAttribute('rx', 2);
    svg.appendChild(rect);
    const text = document.createElementNS(svgNS, 'text');
    text.setAttribute('x', 4);
    text.setAttribute('y', i * rowH + rowH / 2 + 4);
    text.setAttribute('fill', 'var(--text)');
    text.setAttribute('font-size', '11');
    text.textContent = label.length > 18 ? label.slice(0, 16) + '…' : label;
    svg.appendChild(text);
    const val = document.createElementNS(svgNS, 'text');
    val.setAttribute('x', 130 + barW + 4);
    val.setAttribute('y', i * rowH + rowH / 2 + 4);
    val.setAttribute('fill', 'var(--text-dim)');
    val.setAttribute('font-size', '11');
    val.textContent = count;
    svg.appendChild(val);
  });
  div.appendChild(svg);
  return div;
}

function stackedProjectChart(pending, done) {
  const div = document.createElement('div');
  div.className = 'chart';
  const h3 = document.createElement('h3');
  h3.textContent = 'Per-project activity';
  div.appendChild(h3);
  const names = new Set([...Object.keys(pending || {}), ...Object.keys(done || {})]);
  if (names.size === 0) {
    div.classList.add('empty-chart');
    div.appendChild(document.createTextNode('(no projects)'));
    return div;
  }
  const rows = Array.from(names).map(n => ({
    name: n, pending: pending[n] || 0, done: done[n] || 0,
  })).sort((a, b) => (b.pending + b.done) - (a.pending + a.done)).slice(0, 8);
  const max = Math.max(1, ...rows.map(r => r.pending + r.done));
  const rowH = 20;
  const w = 360, h = rowH * rows.length + 4;
  const svgNS = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(svgNS, 'svg');
  svg.setAttribute('viewBox', `0 0 ${w} ${h}`);
  svg.style.height = h + 'px';
  rows.forEach((r, i) => {
    const total = r.pending + r.done;
    const y = i * rowH + 2;
    const nameText = document.createElementNS(svgNS, 'text');
    nameText.setAttribute('x', 4);
    nameText.setAttribute('y', y + rowH / 2 + 3);
    nameText.setAttribute('fill', 'var(--text)');
    nameText.setAttribute('font-size', '11');
    nameText.textContent = r.name.length > 14 ? r.name.slice(0, 12) + '…' : r.name;
    svg.appendChild(nameText);
    const scale = (w - 130) / max;
    // pending bar (accent color)
    if (r.pending > 0) {
      const rp = document.createElementNS(svgNS, 'rect');
      rp.setAttribute('x', 110);
      rp.setAttribute('y', y);
      rp.setAttribute('width', r.pending * scale);
      rp.setAttribute('height', rowH - 4);
      rp.setAttribute('fill', 'var(--accent)');
      rp.setAttribute('rx', 2);
      const tp = document.createElementNS(svgNS, 'title');
      tp.textContent = `${r.name}: ${r.pending} pending`;
      rp.appendChild(tp);
      svg.appendChild(rp);
    }
    // done bar (good color) — stacked next to pending
    if (r.done > 0) {
      const rd = document.createElementNS(svgNS, 'rect');
      rd.setAttribute('x', 110 + r.pending * scale);
      rd.setAttribute('y', y);
      rd.setAttribute('width', r.done * scale);
      rd.setAttribute('height', rowH - 4);
      rd.setAttribute('fill', 'var(--good)');
      rd.setAttribute('rx', 2);
      const td = document.createElementNS(svgNS, 'title');
      td.textContent = `${r.name}: ${r.done} done`;
      rd.appendChild(td);
      svg.appendChild(rd);
    }
    const val = document.createElementNS(svgNS, 'text');
    val.setAttribute('x', 110 + total * scale + 4);
    val.setAttribute('y', y + rowH / 2 + 4);
    val.setAttribute('fill', 'var(--text-dim)');
    val.setAttribute('font-size', '11');
    val.textContent = `${r.pending}/${r.done}`;
    svg.appendChild(val);
  });
  div.appendChild(svg);
  const legend = document.createElement('div');
  legend.className = 'chart-legend';
  legend.innerHTML = `<span class="lbl"><span class="swatch" style="background:var(--accent)"></span>pending</span><span class="lbl"><span class="swatch" style="background:var(--good)"></span>done</span>`;
  div.appendChild(legend);
  return div;
}

// ---- Next Up: cross-project ranked queue.
// "Which project should I focus on right now?" answered as a top-10
// list ranked by (priority DESC, source_line ASC). One-click Send
// injects the task into that project's bound cmux surface.

async function openNextUp() {
  els.modalNextUp.classList.remove('hidden');
  await renderNextUp();
}

async function renderNextUp() {
  els.nextUpList.innerHTML = '<div class="empty">Loading…</div>';
  let rows = [];
  try {
    rows = await NextUp(10);
  } catch (e) {
    els.nextUpList.innerHTML = `<div class="empty">error: ${e}</div>`;
    return;
  }
  els.nextUpCountLabel.textContent = rows.length === 0
    ? '(nothing pending)'
    : `(top ${rows.length})`;
  if (!rows || rows.length === 0) {
    els.nextUpList.innerHTML = '<div class="empty">No pending tasks anywhere. Add one to a project\'s backlog.md.</div>';
    return;
  }
  els.nextUpList.innerHTML = '';
  rows.forEach((r, i) => {
    els.nextUpList.appendChild(renderNextUpCard(r, i + 1));
  });
}

function renderNextUpCard(row, rank) {
  const card = document.createElement('div');
  // Reuse the inbox card styling with a priority-tinted stripe.
  const urgencyClass = row.priority >= 5 ? 'urgency-urgent'
    : row.priority >= 3 ? 'urgency-attention'
    : 'urgency-info';
  card.className = `flag-card ${urgencyClass}`;

  const head = document.createElement('div');
  head.className = 'flag-head';
  head.innerHTML =
    `<span><span class="rank-num">#${rank}</span> · <span class="flag-project">${escapeHTML(row.project_name || '(unknown)')}</span></span>` +
    `<span>prio ${row.priority} · ${escapeHTML(row.category || 'Backlog')} · id ${escapeHTML(row.id)}</span>`;
  card.appendChild(head);

  const title = document.createElement('div');
  title.className = 'flag-body';
  title.textContent = row.title;
  card.appendChild(title);

  if (row.body) {
    const details = document.createElement('details');
    const summary = document.createElement('summary');
    summary.textContent = 'body';
    summary.style.color = 'var(--text-dim)';
    summary.style.cursor = 'pointer';
    summary.style.fontSize = '11px';
    details.appendChild(summary);
    const pre = document.createElement('pre');
    pre.textContent = row.body;
    pre.style.whiteSpace = 'pre-wrap';
    pre.style.fontSize = '12px';
    pre.style.color = 'var(--text-dim)';
    pre.style.margin = '4px 0 0 0';
    details.appendChild(pre);
    card.appendChild(details);
  }

  const actions = document.createElement('div');
  actions.className = 'flag-actions';
  const sendBtn = document.createElement('button');
  sendBtn.className = 'primary';
  sendBtn.textContent = 'Send → cmux';
  sendBtn.title = 'Inject this task into its project\'s bound cmux Claude pane';
  sendBtn.addEventListener('click', () => sendNextUp(row));
  const openBtn = document.createElement('button');
  openBtn.textContent = 'Open';
  openBtn.title = 'Switch to this project and select the task';
  openBtn.addEventListener('click', async () => {
    els.modalNextUp.classList.add('hidden');
    await selectProject(row.project_id);
    await showTaskDetail(row.id);
  });
  actions.append(sendBtn, openBtn);
  card.appendChild(actions);
  return card;
}

async function sendNextUp(row) {
  // Reuse the single-task send RPC — the same needs_binding path opens
  // the cmux picker if the project isn't bound yet.
  try {
    const res = await SendTask(row.id, '');
    if (res.ok) {
      showToast(`Sent → ${res.surface_ref}`);
      // Optional: refresh the list so a done-transition removes the row.
      await renderNextUp();
      return;
    }
    if (res.needs_binding || res.surface_gone) {
      // Hop the picker over — this reuses openCmuxPicker which sends
      // once a surface is chosen. Persist state so we know which
      // task we're binding for.
      state.selectedTaskId = row.id;
      openCmuxPicker(res.candidates, row.id);
      return;
    }
    showToast('Send failed: ' + (res.error || 'unknown'), true);
  } catch (e) {
    showToast('Send failed: ' + (e.message || e), true);
  }
}

async function updateStatus() {
  try {
    const p = await Ping();
    els.status.textContent = `chiefd: up · v${p.version} · pid ${p.pid}`;
    els.status.classList.add('up');
    els.status.classList.remove('down');
  } catch (e) {
    els.status.textContent = 'chiefd: down';
    els.status.classList.add('down');
    els.status.classList.remove('up');
  }
}

async function loadProjects() {
  try {
    const projs = await ListProjects();
    state.projects = projs || [];
    renderSidebar();
  } catch (e) {
    console.error('ListProjects failed', e);
  }
}

async function loadBacklog() {
  try {
    state.tasks = await ListBacklog(state.selectedProject, state.statusFilter) || [];
  } catch (e) {
    state.tasks = [];
  }
  await loadBoard();
  renderBacklog();
  if (state.selectedTaskId && !els.detail.classList.contains('hidden')) {
    renderCloudSection(state.selectedTaskId);
  }
  if (state.selectedProject) {
    await loadProjectDocs(state.selectedProject);
  } else {
    els.projectMeta.classList.add('hidden');
  }
}

async function loadProjectDocs(projectID) {
  const proj = state.projects.find(p => p.id === projectID || p.name === projectID);
  if (!proj) return;
  els.pmPath.textContent = proj.path;
  els.pmState.textContent = proj.state;
  els.pmMode.textContent = proj.spawn_mode;
  els.pmCreated.textContent = proj.created_at;
  els.projectMeta.classList.remove('hidden');
  try {
    const [con, prj, sessions] = await Promise.all([
      ReadProjectFile(projectID, 'constitution.md'),
      ReadProjectFile(projectID, 'PROJECT.md'),
      GetProjectSessions(projectID),
    ]);
    els.pmConstitution.textContent = con && con.trim() ? con : '(no constitution.md)';
    els.pmProjectDoc.textContent = prj && prj.trim() ? prj : '(no PROJECT.md)';
    currentSessions = sessions;
    renderSessions(sessions);
  } catch (e) {
    els.pmConstitution.textContent = '(read error)';
    els.pmProjectDoc.textContent = '(read error)';
    currentSessions = null;
  }
}

function renderSessions(s) {
  if (!s) {
    els.pmSessionsBody.innerHTML = `<tr><td colspan="4" class="empty">—</td></tr>`;
    els.pmSessionsHint.classList.add('hidden');
    return;
  }
  // Install hint if analyzer isn't found.
  if (!s.analyzer_installed) {
    els.pmSessionsHint.classList.remove('hidden');
    els.pmSessionsHint.innerHTML = `Claude Session Analyzer not detected. Click <em>Install analyzer</em> — Chief will clone <a id="analyzer-repo-link" href="#">${escapeHtml(s.analyzer_repo_url)}</a> and build it.`;
    document.getElementById('analyzer-repo-link').addEventListener('click', (ev) => {
      ev.preventDefault();
      OpenURL(s.analyzer_repo_url);
    });
    els.btnOpenTrace.textContent = 'Install analyzer';
  } else {
    els.pmSessionsHint.classList.add('hidden');
    els.pmSessionsHint.textContent = '';
    els.btnOpenTrace.textContent = 'Open in Analyzer';
  }

  if (!s.sessions || s.sessions.length === 0) {
    els.pmSessionsBody.innerHTML = `<tr><td colspan="4" class="empty">no sessions yet under ${escapeHtml(s.sessions_dir)}</td></tr>`;
    return;
  }
  els.pmSessionsBody.innerHTML = s.sessions.map(row => `
    <tr>
      <td title="${escapeHtml(row.path)}">${escapeHtml(row.id.slice(0, 8))}…${escapeHtml(row.id.slice(-4))}</td>
      <td class="col-size">${humanBytes(row.size)}</td>
      <td class="col-mtime" title="${escapeHtml(row.modified)}">${relativeTime(row.modified)}</td>
      <td class="col-act"><button data-path="${escapeHtml(row.path)}" title="Reveal .jsonl in Finder">Reveal</button></td>
    </tr>
  `).join('');
  els.pmSessionsBody.querySelectorAll('button[data-path]').forEach(b => {
    b.addEventListener('click', (ev) => {
      ev.stopPropagation();
      RevealInFinder(b.dataset.path);
    });
  });
}

async function openTraceForCurrentProject() {
  if (!currentSessions) return;
  if (currentSessions.analyzer_installed) {
    // Deep-link straight to the focused project's view in the analyzer.
    // The slug is what the analyzer app expects for --project.
    await OpenClaudeTraceForProject(currentSessions.slug || '', currentSessions.sessions_dir);
  } else {
    openInstallModal();
  }
}

// -------- history_viewer (jump to zsh history filtered by project dir) --------

async function openCodeGraphForCurrentProject() {
  const projectID = state.selectedProject;
  if (!projectID) {
    showToast('No project selected — pick one first', true);
    return;
  }
  // Always show the hint area on click so the user sees the button
  // did something even if the RPC is slow. The old flow relied on
  // window.confirm() which is unreliable inside Wails webviews.
  els.pmCodeGraphHint.classList.remove('hidden');
  els.pmCodeGraphHint.textContent = 'Launching code graph…';
  try {
    const open = await OpenCodeGraph(projectID);
    const state = open.spawned ? 'spawned' : 'reused';
    const via = open.mode === 'app' ? 'Code Graph Search.app' : 'raw JAR + browser';
    els.pmCodeGraphHint.textContent =
      `${state} — ${via} on ${open.url}  (config: ${open.config_path})`;
    showToast(`code graph → ${via}`);
  } catch (e) {
    const msg = String(e && e.message || e);
    // Common case: JAR missing. Give the exact install command so the
    // user can run it in a terminal (better than a 5-min blocking UI
    // modal for a `mvn package` build).
    if (/JAR missing|not installed/i.test(msg)) {
      els.pmCodeGraphHint.innerHTML =
        `code_graph_search isn't built yet. ` +
        `In a terminal run: <code>chief codegraph install</code> ` +
        `(clones + mvn package, ~2-5min). Then re-click.`;
      showToast('code_graph_search not built — run `chief codegraph install`', true);
    } else {
      els.pmCodeGraphHint.textContent = 'Open failed: ' + msg;
      showToast('Open failed: ' + msg, true);
    }
    console.error('code graph open failed', e);
  }
}

// Open a plain cmux terminal at the selected project's cwd. Requires
// a selected project — same guard as the codegraph button. This is a
// regular unix shell, not a Claude session.
async function openTerminalForCurrentProject() {
  const projectID = state.selectedProject;
  if (!projectID) {
    showToast('No project selected — pick one first', true);
    return;
  }
  els.pmTerminalHint.classList.remove('hidden');
  els.pmTerminalHint.textContent = 'Opening cmux terminal…';
  try {
    const r = await OpenTerminal(projectID);
    const label = {
      'reused':        'reused existing terminal',
      'spawned':       'spawned in project workspace',
      'new-workspace': 'created new workspace (no match)',
    }[r.mode] || r.mode;
    const surface = r.surface_ref ? ` · ${r.surface_ref}` : '';
    const ws = r.workspace_ref ? ` in ${r.workspace_ref}` : '';
    els.pmTerminalHint.textContent = `${label}${ws} at ${r.project_path}${surface}`;
    showToast(`cmux terminal: ${label}`);
  } catch (e) {
    const msg = String(e && e.message || e);
    els.pmTerminalHint.textContent = 'Open failed: ' + msg;
    showToast('Open failed: ' + msg, true);
    console.error('open terminal failed', e);
  }
}

// Log search is a singleton — no project scoping. First click launches
// or focuses the .app; if it's not installed the user gets a hint with
// the exact install command (mvn + jpackage takes 3-6min so we don't
// block the UI on that).
async function openLogSearch() {
  els.pmLogSearchHint.classList.remove('hidden');
  els.pmLogSearchHint.textContent = 'Checking Little Log Peep…';
  try {
    const status = await LogSearchStatus();
    if (!status.installed) {
      const missing = [];
      if (!status.has_java) missing.push('java');
      if (!status.has_maven) missing.push('mvn');
      if (!status.has_jpackage) missing.push('jpackage');
      const missingHint = missing.length
        ? ` (missing prereqs: ${missing.join(', ')} — install a JDK 21+ + Maven first)`
        : '';
      els.pmLogSearchHint.innerHTML =
        `Little Log Peep isn't installed yet. In a terminal run: ` +
        `<code>chief logsearch install</code> (clones + mvn + jpackage, ~3-6min)` +
        missingHint + `. Then re-click.`;
      showToast('Little Log Peep not installed — run `chief logsearch install`', true);
      return;
    }
    const open = await OpenLogSearch();
    els.pmLogSearchHint.textContent =
      open.spawned
        ? `Launched ${open.app_path}`
        : `Focused existing instance (${open.app_path})`;
    showToast(open.spawned ? 'launched Little Log Peep' : 'focused Little Log Peep');
  } catch (e) {
    const msg = String(e && e.message || e);
    els.pmLogSearchHint.textContent = 'Open failed: ' + msg;
    showToast('Open failed: ' + msg, true);
    console.error('log search open failed', e);
  }
}

async function openHistoryForCurrentProject() {
  const projectID = state.selectedProject;
  if (!projectID) return;
  try {
    const status = await HistoryViewerStatus();
    if (!status.installed) {
      if (!confirm('history_viewer is not installed. Install it now (via brew or source)?')) return;
      els.pmHistoryHint.classList.remove('hidden');
      els.pmHistoryHint.textContent = 'Installing history_viewer…';
      const r = await InstallHistoryViewer();
      if (!r.ok) {
        els.pmHistoryHint.textContent = 'Install failed: ' + (r.error || 'unknown') + ' — see logs (' + Math.round(r.duration_ms / 1000) + 's)';
        console.error('history_viewer install log:\n' + r.log);
        return;
      }
      els.pmHistoryHint.textContent = 'Installed ' + (r.cli_path || '') + ' (' + Math.round(r.duration_ms / 1000) + 's); opening…';
    } else {
      els.pmHistoryHint.classList.add('hidden');
    }
    const open = await OpenHistoryViewer(projectID);
    els.pmHistoryHint.classList.remove('hidden');
    if (open.mode === 'app-navigate') {
      els.pmHistoryHint.textContent = `Redirected running History Viewer.app to ${open.filter_dir}`;
    } else if (open.mode === 'app') {
      els.pmHistoryHint.textContent = `Spawned History Viewer.app filtered by ${open.filter_dir}`;
    } else {
      els.pmHistoryHint.textContent = `Opened ${open.url}  (${open.spawned ? 'spawned new instance' : 'reused running instance'})`;
    }
  } catch (e) {
    console.error('history viewer open failed', e);
    els.pmHistoryHint.classList.remove('hidden');
    els.pmHistoryHint.textContent = 'Failed: ' + (e.message || e);
  }
}

// -------- analyzer install --------

function openInstallModal() {
  els.installLog.textContent = '(not started)';
  els.installStatus.classList.remove('ok', 'err');
  els.installStatusText.textContent = 'Ready — clone + build ct (+.app if wails is available).';
  els.installStatus.querySelector('.spinner').classList.add('hidden');
  els.btnInstallStart.disabled = false;
  els.btnInstallStart.textContent = 'Start install';
  els.modalInstall.classList.remove('hidden');
}

async function runAnalyzerInstall() {
  els.btnInstallStart.disabled = true;
  els.btnInstallStart.textContent = 'Installing…';
  els.installStatus.classList.remove('ok', 'err');
  els.installStatus.querySelector('.spinner').classList.remove('hidden');
  els.installStatusText.textContent = 'Cloning + building… may take up to 60s the first time.';
  els.installLog.textContent = '(running)';
  try {
    const r = await InstallAnalyzer();
    els.installStatus.querySelector('.spinner').classList.add('hidden');
    els.installLog.textContent = r.log || '(no output)';
    if (r.ok) {
      els.installStatus.classList.add('ok');
      const parts = ['✔ installed'];
      if (r.cli_path) parts.push(`CLI: ${r.cli_path}`);
      if (r.app_path) parts.push(`App: ${r.app_path}`);
      els.installStatusText.textContent = parts.join('  ·  ') + `  (${(r.duration_ms/1000).toFixed(1)}s)`;
      els.btnInstallStart.textContent = 'Reinstall (update)';
      els.btnInstallStart.disabled = false;
      // Refresh the sessions block so the Open button becomes usable.
      if (state.selectedProject) await loadProjectDocs(state.selectedProject);
    } else {
      els.installStatus.classList.add('err');
      els.installStatusText.textContent = 'Install failed: ' + (r.error || 'unknown');
      els.btnInstallStart.textContent = 'Retry';
      els.btnInstallStart.disabled = false;
    }
  } catch (e) {
    els.installStatus.querySelector('.spinner').classList.add('hidden');
    els.installStatus.classList.add('err');
    els.installStatusText.textContent = 'RPC failed: ' + (e.message || e);
    els.btnInstallStart.textContent = 'Retry';
    els.btnInstallStart.disabled = false;
  }
}

function humanBytes(n) {
  if (n < 1024) return n + ' B';
  if (n < 1024 * 1024) return (n / 1024).toFixed(1) + ' KB';
  if (n < 1024 * 1024 * 1024) return (n / (1024 * 1024)).toFixed(1) + ' MB';
  return (n / (1024 * 1024 * 1024)).toFixed(2) + ' GB';
}

function relativeTime(iso) {
  if (!iso) return '';
  const then = new Date(iso).getTime();
  const now = Date.now();
  const s = Math.max(0, Math.floor((now - then) / 1000));
  if (s < 60) return s + 's ago';
  if (s < 3600) return Math.floor(s / 60) + 'm ago';
  if (s < 86400) return Math.floor(s / 3600) + 'h ago';
  return Math.floor(s / 86400) + 'd ago';
}

function openAddProjectModal() {
  els.addProjectPath.value = '';
  els.addProjectName.value = '';
  els.addProjectSpawn.value = '';
  els.addProjectError.style.display = 'none';
  els.addProjectError.textContent = '';
  els.modalAddProject.classList.remove('hidden');
  // Focus the path field for immediate typing.
  setTimeout(() => els.addProjectPath.focus(), 50);
}

async function submitAddProject() {
  const path = (els.addProjectPath.value || '').trim();
  const name = (els.addProjectName.value || '').trim();
  const spawn = els.addProjectSpawn.value || '';
  if (!path) {
    els.addProjectError.textContent = 'Path is required.';
    els.addProjectError.style.display = 'block';
    return;
  }
  els.addProjectError.style.display = 'none';
  els.btnAddProjectSave.disabled = true;
  els.btnAddProjectSave.textContent = 'Adding…';
  try {
    const resp = await AddProject(path, name, spawn);
    els.modalAddProject.classList.add('hidden');
    showToast(`Added ${resp.project.name} — imported ${resp.tasks_imported} task(s)`);
    await refreshAll();
    // Select the newly-added project so the user immediately sees its backlog.
    if (resp.project && resp.project.id) {
      await selectProject(resp.project.id);
    }
  } catch (e) {
    const msg = String(e && e.message || e);
    els.addProjectError.textContent = 'Add failed: ' + msg;
    els.addProjectError.style.display = 'block';
    showToast('Add project failed: ' + msg, true);
  } finally {
    els.btnAddProjectSave.disabled = false;
    els.btnAddProjectSave.textContent = 'Add project';
  }
}

async function showTaskDetail(taskId) {
  state.selectedTaskId = taskId;
  try {
    const resp = await GetTask(taskId);
    const t = resp.task;
    els.detailTitle.textContent = t.title;
    els.detailBody.innerHTML = `
      <dl>
        <dt>ID</dt><dd><code>${escapeHtml(t.id)}</code></dd>
        <dt>Status</dt><dd class="st-${t.status}">${escapeHtml(t.status)}</dd>
        <dt>Project</dt><dd>${escapeHtml(resp.project_name || '')}</dd>
        <dt>Category</dt><dd>${escapeHtml(t.category || '—')}</dd>
        <dt>Priority</dt><dd>${t.priority}</dd>
        ${t.required_resources?.length ? `<dt>Resources</dt><dd>${t.required_resources.map(escapeHtml).join(', ')}</dd>` : ''}
        ${t.due ? `<dt>Due</dt><dd>${escapeHtml(t.due)}</dd>` : ''}
        <dt>Source</dt><dd><code>${escapeHtml(t.source_file)}</code></dd>
        <dt>Created</dt><dd>${escapeHtml(t.created_at)}</dd>
        ${t.completed_at ? `<dt>Done</dt><dd>${escapeHtml(t.completed_at)}</dd>` : ''}
      </dl>
      ${t.body ? `<div><strong>Body:</strong><pre class="body-pre">${escapeHtml(t.body)}</pre></div>` : ''}
      <div id="detail-cloud" class="cloud-section"></div>
      <div id="detail-console"></div>
    `;
    if (state.console && state.console.taskId !== taskId) {
      if (state.console.popped) unpopConsole();
      disposeConsole();
    }
    state.pendingSuggestion = null;
    state.dispatchUI = null;
    renderCloudSection(taskId);
    els.detail.classList.remove('hidden');
    renderBacklog();
  } catch (e) {
    console.error('GetTask failed', e);
  }
}

async function selectProject(projectID) {
  state.selectedProject = projectID;
  state.selectedTaskId = '';
  els.detail.classList.add('hidden');
  renderSidebar();
  const proj = state.projects.find(p => p.id === projectID);
  els.paneTitle.textContent = projectID ? (proj?.name || projectID) : 'All backlogs';
  // "+ Add task" is only meaningful when a specific project is selected.
  if (projectID) {
    els.btnAddTask.classList.remove('hidden');
  } else {
    els.btnAddTask.classList.add('hidden');
  }
  await loadBacklog();
}

// -------- add task modal --------

function openAddTaskModal() {
  if (!state.selectedProject) {
    alert('Select a project first');
    return;
  }
  els.addTitle.value = '';
  els.addCategory.value = '';
  els.addPriority.value = '0';
  els.addBody.value = '';
  els.modalAdd.classList.remove('hidden');
  setTimeout(() => els.addTitle.focus(), 30);
}

async function submitAddTask() {
  const title = els.addTitle.value.trim();
  if (!title) { els.addTitle.focus(); return; }
  const category = els.addCategory.value.trim();
  const priority = parseInt(els.addPriority.value, 10) || 0;
  const body = els.addBody.value;
  try {
    await AddTask(state.selectedProject, title, body, category, priority, []);
    els.modalAdd.classList.add('hidden');
    // Reset fields so a rapid reopen doesn't show stale content —
    // openAddTaskModal also clears, but resetting on close is defensive.
    els.addTitle.value = '';
    els.addCategory.value = '';
    els.addPriority.value = '0';
    els.addBody.value = '';
    await refreshAll();
  } catch (e) {
    alert('Add task failed: ' + (e.message || e));
  }
}

// -------- send to cmux --------

async function sendCurrentTaskToCmux(surfaceOverride = '') {
  if (!state.selectedTaskId) {
    showToast('No task selected', true);
    return;
  }
  try {
    const res = await SendTask(state.selectedTaskId, surfaceOverride);
    if (res.ok) {
      // Toast + brief button flash. Toast is the primary signal because
      // the button flash was easy to miss (bug report: "send doesn't work").
      showToast(`Sent → ${res.surface_ref}`);
      const prev = els.btnSendCmux.textContent;
      els.btnSendCmux.textContent = 'Sent';
      setTimeout(() => { els.btnSendCmux.textContent = prev; }, 2500);
      return;
    }
    if (res.needs_binding || res.surface_gone) {
      openCmuxPicker(res.candidates, state.selectedTaskId);
      return;
    }
    showToast('Send failed: ' + (res.error || 'unknown'), true);
  } catch (e) {
    showToast('Send failed: ' + (e.message || e), true);
  }
}

function openCmuxPicker(cands, taskId) {
  if (!cands) return;
  const matches = cands.cwd_matches || [];
  const all = cands.all_surfaces || [];
  const current = cands.current_surface || '';
  els.cmuxMatchesBlock.style.display = matches.length ? '' : 'none';
  els.cmuxMatches.innerHTML = matches.length
    ? matches.map(s => renderSurfaceRow(s, current)).join('')
    : '';
  els.cmuxAll.innerHTML = all.length
    ? all.map(s => renderSurfaceRow(s, current)).join('')
    : '<li class="empty-hint">no cmux surfaces (is cmux running?)</li>';
  attachSurfacePickers(taskId);
  els.modalCmux.classList.remove('hidden');
}

function renderSurfaceRow(s, currentRef) {
  const cls = s.ref === currentRef ? ' current' : '';
  const badge = s.is_claude
    ? `<span class="sbadge claude">Claude</span>`
    : `<span class="sbadge">${escapeHtml(s.launcher || s.type || '?')}</span>`;
  return `
    <li class="${cls}" data-ref="${escapeHtml(s.ref)}">
      <span class="sref">${escapeHtml(s.ref)}</span>
      <div>
        <span class="stitle">${escapeHtml(s.title || '(no title)')}</span>
        <span class="scwd">${escapeHtml(s.cwd || '')}</span>
      </div>
      ${badge}
    </li>
  `;
}

function attachSurfacePickers(taskId) {
  const handler = async (li) => {
    const ref = li.dataset.ref;
    els.modalCmux.classList.add('hidden');
    await sendCurrentTaskToCmux(ref);
  };
  els.cmuxMatches.querySelectorAll('li').forEach(li => {
    if (li.classList.contains('empty-hint')) return;
    li.addEventListener('click', () => handler(li));
  });
  els.cmuxAll.querySelectorAll('li').forEach(li => {
    if (li.classList.contains('empty-hint')) return;
    li.addEventListener('click', () => handler(li));
  });
}

// -------- render --------

function renderSidebar() {
  const items = [
    { id: '', name: 'All backlogs', pcount: state.projects.reduce((s, p) => s + p.pending_tasks, 0), all: true },
    ...state.projects.map(p => ({
      id: p.id, name: p.name, path: p.path,
      pcount: p.pending_tasks, dcount: p.done_tasks, ncount: p.deferred_tasks,
    })),
  ];
  els.projectList.innerHTML = items.map(it => {
    const sel = it.id === state.selectedProject ? ' selected' : '';
    const all = it.all ? ' all' : '';
    const pathLine = it.path ? `<span class="ppath">${escapeHtml(it.path)}</span>` : '';
    return `
      <li class="${sel}${all}" data-id="${escapeHtml(it.id)}">
        <div>
          <span class="pname">${escapeHtml(it.name)}</span>
          ${pathLine}
        </div>
        <span class="pcount"><span class="pnum">${it.pcount}</span> pending</span>
      </li>
    `;
  }).join('');
  els.projectList.querySelectorAll('li').forEach(li => {
    li.addEventListener('click', () => selectProject(li.dataset.id));
  });
}

function renderBacklog() {
  // Hide dropped items from the "all" view — they're archived; user has to
  // explicitly filter by "dropped" to see them.  Otherwise a fresh drop
  // stays visible (styled dim/strikethrough) and reads as "delete didn't
  // work" even though the row moved to dropped.md.
  const visible = state.statusFilter === ''
    ? (state.tasks || []).filter(t => t.status !== 'dropped')
    : (state.tasks || []);
  if (visible.length === 0) {
    els.backlogBody.innerHTML = `<tr><td colspan="9" class="empty">no tasks match</td></tr>`;
    updateBatchToolbar();
    return;
  }
  // Reorder controls only make sense within a single project and only for
  // non-done items in backlog.md. Precompute per-project neighbours so
  // ↑/↓ can be disabled at section edges.
  const projectView = !!state.selectedProject;
  els.backlogBody.innerHTML = visible.map((t, i) => {
    const glyph = statusGlyph(t.status);
    const sel = t.id === state.selectedTaskId ? ' selected' : '';
    const titleTruncated = t.title.length > 80 ? t.title.slice(0, 77) + '…' : t.title;
    const showReorder = projectView && t.status !== 'done' && t.source_file === 'backlog.md';
    const canBatch = t.status !== 'done' && t.source_file === 'backlog.md';
    const checked = state.batchSelection.has(t.id) ? 'checked' : '';
    let reorderHTML = '';
    if (showReorder) {
      const prev = visible[i - 1];
      const next = visible[i + 1];
      const canUp   = !!prev && prev.status === t.status && (prev.category || '') === (t.category || '') && prev.source_file === 'backlog.md';
      const canDown = !!next && next.status === t.status && (next.category || '') === (t.category || '') && next.source_file === 'backlog.md';
      reorderHTML = `
        <button class="btn-up"   data-id="${escapeHtml(t.id)}" ${canUp   ? '' : 'disabled'} title="Move up">↑</button>
        <button class="btn-down" data-id="${escapeHtml(t.id)}" ${canDown ? '' : 'disabled'} title="Move down">↓</button>
      `;
    }
    return `
      <tr class="${sel}" data-id="${escapeHtml(t.id)}">
        <td class="col-select">${canBatch ? `<input type="checkbox" class="row-check" data-id="${escapeHtml(t.id)}" ${checked}/>` : ''}</td>
        <td class="col-status st-${t.status}">${glyph}</td>
        <td class="col-id">${escapeHtml(t.id)}</td>
        <td class="col-prio">${t.priority || 0}</td>
        <td class="col-project">${escapeHtml(t.project_name || '')}</td>
        <td class="col-category">${escapeHtml(t.category || '')}</td>
        <td class="col-lights">${state.board[t.id] ? lightsHTML(state.board[t.id].lights) : ''}</td>
        <td class="col-title">${escapeHtml(titleTruncated)}</td>
        <td class="col-reorder">${reorderHTML}</td>
      </tr>
    `;
  }).join('');
  els.backlogBody.querySelectorAll('tr').forEach(tr => {
    tr.addEventListener('click', (ev) => {
      // Ignore clicks on the batch checkbox or the reorder buttons — they
      // shouldn't open the detail drawer.
      if (ev.target.closest('.col-reorder')) return;
      if (ev.target.closest('.col-select')) return;
      showTaskDetail(tr.dataset.id);
    });
  });
  els.backlogBody.querySelectorAll('button.btn-up').forEach(b => {
    b.addEventListener('click', (ev) => { ev.stopPropagation(); reorderTask(b.dataset.id, 'up'); });
  });
  els.backlogBody.querySelectorAll('button.btn-down').forEach(b => {
    b.addEventListener('click', (ev) => { ev.stopPropagation(); reorderTask(b.dataset.id, 'down'); });
  });
  els.backlogBody.querySelectorAll('input.row-check').forEach(cb => {
    cb.addEventListener('change', (ev) => {
      ev.stopPropagation();
      if (cb.checked) state.batchSelection.add(cb.dataset.id);
      else state.batchSelection.delete(cb.dataset.id);
      updateBatchToolbar();
    });
  });
  updateBatchToolbar();
}

// updateBatchToolbar shows/hides "Send N to cmux" based on selection.
// Works across projects: if the selection spans multiple projects, the
// button labels its cross-project split ("Send N to cmux (K projects)")
// and sendBatchToCmux fans out one batch RPC per project group so each
// subset lands on its own project's bound cmux surface.
function updateBatchToolbar() {
  const count = state.batchSelection.size;
  if (count > 0) {
    els.btnSendSelected.classList.remove('hidden');
    const projects = countProjectsInSelection();
    els.btnSendSelected.textContent = projects > 1
      ? `Send ${count} to cmux (${projects} projects)`
      : `Send ${count} to cmux`;
  } else {
    els.btnSendSelected.classList.add('hidden');
  }
  // Update select-all checkbox tri-state.
  const checkable = (state.tasks || []).filter(
    t => t.status !== 'done' && t.status !== 'dropped' && t.source_file === 'backlog.md');
  const selectedInView = checkable.filter(t => state.batchSelection.has(t.id));
  els.selectAll.indeterminate = selectedInView.length > 0 && selectedInView.length < checkable.length;
  els.selectAll.checked = checkable.length > 0 && selectedInView.length === checkable.length;
}

// countProjectsInSelection returns the number of distinct projects
// represented in the current batch selection. Uses whatever we have in
// state.tasks — for the All-backlogs view this is every visible task
// across all projects, so the lookup is complete.
function countProjectsInSelection() {
  const byPid = new Set();
  const idx = Object.fromEntries((state.tasks || []).map(t => [t.id, t.project_id]));
  for (const id of state.batchSelection) {
    const pid = idx[id];
    if (pid) byPid.add(pid);
  }
  return byPid.size;
}

// groupSelectionByProject returns { pid: [taskId, ...] } for every project
// present in the current selection. Task IDs whose row isn't in state.tasks
// are dropped (shouldn't happen, but defensive).
function groupSelectionByProject() {
  const idx = Object.fromEntries((state.tasks || []).map(t => [t.id, t.project_id]));
  const groups = {};
  for (const id of state.batchSelection) {
    const pid = idx[id];
    if (!pid) continue;
    (groups[pid] ||= []).push(id);
  }
  return groups;
}

function toggleSelectAll(check) {
  const checkable = (state.tasks || []).filter(
    t => t.status !== 'done' && t.status !== 'dropped' && t.source_file === 'backlog.md');
  checkable.forEach(t => {
    if (check) state.batchSelection.add(t.id);
    else state.batchSelection.delete(t.id);
  });
  renderBacklog();
}

async function sendBatchToCmux() {
  if (state.batchSelection.size === 0) return;
  const groups = groupSelectionByProject();
  const projectIDs = Object.keys(groups);
  if (projectIDs.length === 0) return;

  // Fan out: one SendTasksBatch call per project. If any group needs a
  // cmux binding (unbound or surface gone) we serialize a picker per
  // such project so the user picks a target for each. Groups that
  // succeed on the first try don't need any interaction.
  const nameByPid = Object.fromEntries((state.projects || []).map(p => [p.id, p.name]));
  const successes = [];
  const failures = [];
  const needsPicker = []; // [{pid, ids, candidates, surface_gone}]

  await Promise.all(projectIDs.map(async (pid) => {
    const ids = groups[pid];
    try {
      const res = await SendTasksBatch(ids, '');
      if (res.ok) {
        successes.push({ pid, count: res.count, surface: res.surface_ref });
      } else if (res.needs_binding || res.surface_gone) {
        needsPicker.push({ pid, ids, candidates: res.candidates, surface_gone: !!res.surface_gone });
      } else {
        failures.push({ pid, error: res.error || 'unknown' });
      }
    } catch (e) {
      failures.push({ pid, error: e.message || String(e) });
    }
  }));

  // Serialize the picker prompts so the user isn't flooded with modals.
  for (const need of needsPicker) {
    const name = nameByPid[need.pid] || need.pid;
    // eslint-disable-next-line no-await-in-loop
    const ref = await promptForCmuxSurface(need.candidates, name, need.surface_gone);
    if (!ref) {
      failures.push({ pid: need.pid, error: 'cancelled — no surface picked' });
      continue;
    }
    try {
      // eslint-disable-next-line no-await-in-loop
      const res = await SendTasksBatch(need.ids, ref);
      if (res.ok) {
        successes.push({ pid: need.pid, count: res.count, surface: res.surface_ref });
      } else {
        failures.push({ pid: need.pid, error: res.error || 'unknown' });
      }
    } catch (e) {
      failures.push({ pid: need.pid, error: e.message || String(e) });
    }
  }

  // Compose a summary toast. On mixed success/failure we still clear the
  // successful IDs so re-clicking Send only retries the failed ones.
  const succeededIDs = new Set(successes.flatMap(s => groups[s.pid] || []));
  for (const id of succeededIDs) state.batchSelection.delete(id);

  const sentCount = successes.reduce((n, s) => n + s.count, 0);
  const surfacesUsed = successes.map(s => `${nameByPid[s.pid] || s.pid} → ${s.surface}`).join(', ');
  if (failures.length === 0) {
    showToast(`Sent ${sentCount} task(s) · ${surfacesUsed}`);
  } else {
    const failText = failures.map(f => `${nameByPid[f.pid] || f.pid}: ${f.error}`).join(' · ');
    if (sentCount > 0) {
      showToast(`Sent ${sentCount} · failed: ${failText}`, true);
    } else {
      showToast(`Send failed: ${failText}`, true);
    }
  }
  updateBatchToolbar();
  await refreshAll();
}

// promptForCmuxSurface renders the picker modal, waits for the user to
// click a surface or cancel, and resolves with the ref (or null on
// cancel). Extracted from the old openCmuxPickerForBatch so batch
// send can await one picker per project.
function promptForCmuxSurface(cands, projectName, surfaceGone) {
  return new Promise((resolve) => {
    if (!cands) { resolve(null); return; }
    // Update modal header to name the project this picker is for.
    const header = els.modalCmux.querySelector('h2');
    if (header) {
      header.textContent = surfaceGone
        ? `Rebind cmux surface for "${projectName}"`
        : `Pick cmux surface for "${projectName}"`;
    }
    const matches = cands.cwd_matches || [];
    const all = cands.all_surfaces || [];
    const current = cands.current_surface || '';
    els.cmuxMatchesBlock.style.display = matches.length ? '' : 'none';
    els.cmuxMatches.innerHTML = matches.length
      ? matches.map(s => renderSurfaceRow(s, current)).join('')
      : '';
    els.cmuxAll.innerHTML = all.length
      ? all.map(s => renderSurfaceRow(s, current)).join('')
      : '<li class="empty-hint">no cmux surfaces (is cmux running?)</li>';

    const cleanup = () => {
      els.modalCmux.classList.add('hidden');
      els.btnCmuxCancel.removeEventListener('click', onCancel);
      // Detach the per-row handlers by replacing innerHTML on close is
      // not enough — we swapped the listeners above so re-open works.
    };
    const onCancel = () => { cleanup(); resolve(null); };
    els.btnCmuxCancel.addEventListener('click', onCancel);

    const attach = (li) => li.addEventListener('click', () => {
      const ref = li.dataset.ref;
      cleanup();
      resolve(ref);
    });
    els.cmuxMatches.querySelectorAll('li').forEach(li => {
      if (li.classList.contains('empty-hint')) return;
      attach(li);
    });
    els.cmuxAll.querySelectorAll('li').forEach(li => {
      if (li.classList.contains('empty-hint')) return;
      attach(li);
    });
    els.modalCmux.classList.remove('hidden');
  });
}

// (openCmuxPickerForBatch was replaced by promptForCmuxSurface, which
//  returns a promise so batch send can await one picker per project.)

async function deleteCurrentTask() {
  if (!state.selectedTaskId) return;
  const t = state.tasks.find(x => x.id === state.selectedTaskId);
  if (!t) return;
  if (t.source_file !== 'backlog.md') {
    alert('Only backlog.md items can be dropped in-app. Historical items in completedlog.md / dropped.md stay as archives.');
    return;
  }
  // No confirm() dialog — we soft-delete (archive to dropped.md), and the
  // toast below offers immediate visual confirmation + a path to recover.
  const droppedId = t.id;
  const droppedTitle = t.title;
  // Optimistic UI: strip the row from local state and hide the detail
  // drawer BEFORE the RPC returns, so the row disappears the instant the
  // Delete button is clicked. Otherwise the fsnotify -> Rescan ->
  // ListBacklog roundtrip can take a beat and read as "delete didn't fire".
  state.selectedTaskId = '';
  state.batchSelection.delete(droppedId);
  els.detail.classList.add('hidden');
  state.tasks = (state.tasks || []).filter(x => x.id !== droppedId);
  renderSidebar();
  renderBacklog();
  showToast(`Dropped ${droppedId} — ${clip(droppedTitle, 60)}. Archived to dropped.md.`);
  try {
    await DeleteTask(droppedId);
    await refreshAll();
  } catch (e) {
    // Rollback: re-refresh authoritative state and surface the error.
    await refreshAll();
    showToast(`Drop failed: ${e.message || e}`, /*isError*/ true);
  }
}

function clip(s, n) {
  s = String(s || '');
  return s.length > n ? s.slice(0, n - 1) + '…' : s;
}

// showToast displays a small transient status message in the top-right of
// the main pane.  Used for optimistic-UI feedback (drop, batch send, etc.).
function showToast(text, isError = false) {
  let toast = document.getElementById('toast');
  if (!toast) {
    toast = document.createElement('div');
    toast.id = 'toast';
    toast.className = 'toast';
    document.body.appendChild(toast);
  }
  toast.textContent = text;
  toast.classList.toggle('error', !!isError);
  toast.classList.add('show');
  clearTimeout(showToast._t);
  showToast._t = setTimeout(() => toast.classList.remove('show'), isError ? 6000 : 3200);
}

async function reorderTask(taskId, direction) {
  try {
    await ReorderTask(taskId, direction);
    await refreshAll();
  } catch (e) {
    console.error('reorder failed', e);
  }
}

// -------- edit task modal --------

function openEditTaskModal() {
  if (!state.selectedTaskId) return;
  const t = state.tasks.find(x => x.id === state.selectedTaskId);
  if (!t) return;
  if (t.source_file !== 'backlog.md') {
    alert("Only backlog.md items are editable in place — completed items live in completedlog.md and should be edited manually.");
    return;
  }
  els.editId.textContent = t.id;
  els.editTitle.value = t.title || '';
  els.editCategory.value = t.category || '';
  els.editPriority.value = String(t.priority || 0);
  els.editBody.value = t.body || '';
  els.modalEdit.classList.remove('hidden');
  setTimeout(() => els.editTitle.focus(), 30);
}

async function submitEditTask() {
  const taskId = els.editId.textContent;
  const title = els.editTitle.value.trim();
  if (!title) { els.editTitle.focus(); return; }
  const category = els.editCategory.value.trim();
  const priority = parseInt(els.editPriority.value, 10) || 0;
  const body = els.editBody.value;
  try {
    await UpdateTask(taskId, title, body, category, priority, true);
    els.modalEdit.classList.add('hidden');
    await refreshAll();
    // Re-open the detail drawer so the change is immediately visible.
    if (state.selectedTaskId === taskId) {
      await showTaskDetail(taskId);
    }
  } catch (e) {
    alert('Update failed: ' + (e.message || e));
  }
}

function statusGlyph(s) {
  switch (s) {
    case 'pending': return '[ ]';
    case 'active': return '[*]';
    case 'blocked': return '[⚠]';
    case 'deferred': return '[~]';
    case 'done': return '[x]';
    case 'dropped': return '[!]';
    default: return '[?]';
  }
}

function escapeHtml(s) {
  if (s == null) return '';
  return String(s)
    .replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;').replace(/'/g, '&#39;');
}


// -------- cloud dispatch (cloud_stack) --------
//
// Lights row per ticket (queued → merged), Claude / Terminal buttons that
// open a new cmux surface running `chief attach`, a dispatch flow with a
// confirm step, and approve/reject for open workflow gates.

const LIGHT_ORDER = ['queued', 'env', 'provision', 'login', 'plan', 'implement', 'test', 'review', 'pr', 'merged'];

async function loadBoard() {
  try {
    const rows = await ListBoard(false) || [];
    const m = {};
    for (const r of rows) m[r.task_id] = r;
    state.board = m;
  } catch (e) {
    state.board = {};
  }
}

function lightsHTML(lights, withLabels = false) {
  const l = lights || {};
  return `<span class="lights${withLabels ? ' lights-big' : ''}">` + LIGHT_ORDER.map(n => {
    const st = l[n] || 'off';
    const glyph = st === 'off' ? '○' : '●';
    const label = withLabels ? `<span class="light-label">${n}</span>` : '';
    return `<span class="light light-${st}" title="${n}: ${st}">${glyph}${label}</span>`;
  }).join('') + '</span>';
}

function renderCloudSection(taskId) {
  const box = document.getElementById('detail-cloud');
  if (!box) return;
  if (state.pendingSuggestion && state.pendingSuggestion.task?.id === taskId) return; // don't clobber the confirm view
  const row = state.board[taskId];
  if (!row) { box.innerHTML = ''; syncConsole(taskId, null); return; }
  const d = row.dispatch;
  if (row.where !== 'cloud' || !d) {
    box.innerHTML = `
      <div class="cloud-head"><strong>Cloud</strong></div>
      ${lightsHTML(row.lights, true)}
      <div class="cloud-actions">
        <button id="btn-cloud-dispatch" title="Suggest a cloud_stack workflow + environment for this ticket, then confirm">Dispatch to cloud…</button>
      </div>`;
    document.getElementById('btn-cloud-dispatch').addEventListener('click', () => suggestCloudDispatch(taskId));
    syncConsole(taskId, null);
    return;
  }
  const live = !d.finished_at;
  box.innerHTML = `
    <div class="cloud-head"><strong>Cloud</strong> · ${escapeHtml(d.endpoint)} · <code>${escapeHtml(d.branch || '')}</code> · stage <em>${escapeHtml(row.stage)}</em></div>
    ${lightsHTML(row.lights, true)}
    ${d.error ? `<div class="cloud-error">${escapeHtml(d.error)}</div>` : ''}
    ${d.pr_url ? `<div>PR: <a href="#" id="cloud-pr-link">${escapeHtml(d.pr_url)}</a> ${d.pr_state ? `(${escapeHtml(d.pr_state)})` : ''}</div>` : ''}
    <div id="cloud-gates"></div>`;
  document.getElementById('cloud-pr-link')?.addEventListener('click', (e) => { e.preventDefault(); OpenURL(d.pr_url); });
  if (live && Object.values(row.lights || {}).includes('waiting') && d.run_id) {
    renderCloudGates(taskId);
  }
  syncConsole(taskId, live && d.workspace_id ? d : null);
}

async function openCloud(taskId, term) {
  try {
    const r = await CloudOpen(taskId, term);
    showToast(`${term ? 'Terminal' : 'Claude'} opened in cmux ${r.workspace_ref || ''}`);
  } catch (e) {
    showToast(`cloud open: ${String(e.message || e)}`, true);
  }
}

// -------- embedded console (xterm.js ⇄ loopback relay ⇄ cloud_stack PTY) --------
//
// ConsoleConnect (Go) resolves the session via chiefd and returns a
// ws://127.0.0.1:<port>/attach/<ticket> URL; the relay in chief-ui adds the
// endpoint token upstream, so it never reaches this page. Wire protocol:
// binary frames = raw PTY bytes both ways; text {"type":"resize",rows,cols}.
// One console exists at a time; its panel element survives detail re-renders
// and moves into a modal for "Pop out".

const SESSION_STATE_TEXT = {
  awaiting_login: 'awaiting login — type /login in the Claude tab and follow the link',
  auth_failed: 'Claude authentication failed — run /login again',
  pending: 'starting…',
  ready: 'ready',
  running: 'running',
  waiting_for_input: 'waiting for input',
  completed: 'session ended',
  failed: 'session failed',
};

function sessionStateText(st) {
  if (!st) return '';
  return SESSION_STATE_TEXT[st] || st;
}

class ConsoleConn {
  constructor(term, fit, onStatus) {
    this.term = term;
    this.fit = fit;
    this.onStatus = onStatus;
    this.ws = null;
    this.closedByUs = false;
    this.encoder = new TextEncoder();
    this.disposers = [
      term.onData((data) => this.sendBytes(this.encoder.encode(data))),
      term.onBinary((data) => this.sendBytes(Uint8Array.from(data, (c) => c.charCodeAt(0) & 0xff))),
      term.onResize(({ cols, rows }) => this.sendResize(rows, cols)),
    ];
  }

  open(url) {
    this.close();
    this.closedByUs = false;
    const ws = new WebSocket(url);
    ws.binaryType = 'arraybuffer';
    this.ws = ws;
    ws.onopen = () => {
      this.onStatus({ connected: true });
      try { this.fit.fit(); } catch (_) { /* hidden */ }
      this.sendResize(this.term.rows, this.term.cols);
    };
    ws.onmessage = (ev) => {
      if (ev.data instanceof ArrayBuffer) this.term.write(new Uint8Array(ev.data));
      // Text frames are control messages; nothing to render.
    };
    ws.onclose = (ev) => {
      if (this.ws !== ws) return;
      this.ws = null;
      if (!this.closedByUs) this.onStatus({ connected: false, reason: ev.reason || (ev.code !== 1000 ? `closed (${ev.code})` : 'session closed') });
    };
    ws.onerror = () => { /* onclose follows with the reason */ };
  }

  sendBytes(bytes) {
    if (this.ws && this.ws.readyState === WebSocket.OPEN) this.ws.send(bytes);
  }

  sendResize(rows, cols) {
    if (this.ws && this.ws.readyState === WebSocket.OPEN && rows > 0 && cols > 0) {
      this.ws.send(JSON.stringify({ type: 'resize', rows, cols }));
    }
  }

  close() {
    if (this.ws) {
      this.closedByUs = true;
      try { this.ws.close(1000); } catch (_) { /* already closed */ }
      this.ws = null;
    }
  }

  dispose() {
    this.close();
    this.disposers.forEach((d) => d.dispose());
  }
}

// state.console = { taskId, dispatch, panel, term, fit, conn, tabs, active, popped, sessionsAt, ro }

function syncConsole(taskId, dispatchRow) {
  const box = document.getElementById('detail-console');
  if (!dispatchRow) {
    if (state.console && state.console.taskId === taskId) disposeConsole();
    if (box) box.innerHTML = '';
    els.detail.classList.remove('with-console');
    return;
  }
  const c = state.console;
  if (c && c.taskId === taskId) {
    c.dispatch = dispatchRow;
    if (!c.popped && box && c.panel.parentElement !== box) {
      box.innerHTML = '';
      box.appendChild(c.panel);
      fitConsoleSoon();
    }
    els.detail.classList.add('with-console');
    if (Date.now() - (c.sessionsAt || 0) > 10000) refreshConsoleSessions();
    return;
  }
  disposeConsole();
  if (!box) return;
  createConsole(box, taskId, dispatchRow);
}

function createConsole(box, taskId, d) {
  const panel = document.createElement('div');
  panel.className = 'console-panel';
  panel.innerHTML = `
    <div class="console-head">
      <strong>Console</strong>
      <div class="console-tabs"></div>
      <span class="console-spacer"></span>
      <button class="console-reconnect" title="Reconnect this tab">Reconnect</button>
      <button class="console-pop" title="Open this console in a larger window">Pop out</button>
    </div>
    <div class="console-state"></div>
    <div class="console-term"></div>
    <div class="console-secondary">
      <span>Open in cmux:</span>
      <button class="console-cmux-claude" title="Open a new cmux surface attached to the Claude session">Claude</button>
      <button class="console-cmux-term" title="Open a new cmux surface with a plain shell in the workspace">Terminal</button>
    </div>`;
  box.innerHTML = '';
  box.appendChild(panel);
  els.detail.classList.add('with-console');

  const term = new Terminal({
    cursorBlink: true,
    convertEol: false,
    fontFamily: 'ui-monospace, SFMono-Regular, Menlo, monospace',
    fontSize: 12,
    scrollback: 5000,
    theme: { background: '#0f0f14', foreground: '#e6e6ea' },
  });
  const fit = new FitAddon();
  term.loadAddon(fit);
  term.open(panel.querySelector('.console-term'));

  const c = {
    taskId, dispatch: d, panel, term, fit, conn: null,
    tabs: [], active: '', popped: false, sessionsAt: 0, status: '', sessionState: '',
  };
  c.conn = new ConsoleConn(term, fit, (st) => {
    if (state.console !== c) return;
    if (st.connected) c.status = '';
    else c.status = `disconnected: ${st.reason}`;
    renderConsoleState();
  });
  c.ro = new ResizeObserver(() => fitConsoleSoon());
  c.ro.observe(panel.querySelector('.console-term'));
  state.console = c;

  panel.querySelector('.console-pop').addEventListener('click', () => (c.popped ? unpopConsole() : popConsole()));
  panel.querySelector('.console-reconnect').addEventListener('click', () => connectTab(c.active, true));
  panel.querySelector('.console-cmux-claude').addEventListener('click', () => openCloud(taskId, false));
  panel.querySelector('.console-cmux-term').addEventListener('click', () => openCloud(taskId, true));

  c.tabs = baseTabs(d);
  renderConsoleTabs();
  const first = c.tabs.find((t) => t.key === 'claude');
  if (first) connectTab('claude');
  else {
    c.status = 'Pick a tab to connect (Terminal opens a shell in the workspace).';
    renderConsoleState();
  }
  refreshConsoleSessions();
}

function baseTabs(d) {
  const tabs = [];
  if (d.claude_session_id) tabs.push({ key: 'claude', label: 'Claude', sessionId: '', term: false, state: '' });
  tabs.push({ key: 'term', label: 'Terminal', sessionId: '', term: true, state: '' });
  return tabs;
}

async function refreshConsoleSessions() {
  const c = state.console;
  if (!c) return;
  c.sessionsAt = Date.now();
  try {
    const resp = await ConsoleSessions(c.taskId);
    if (state.console !== c) return;
    const sessions = resp.sessions || [];
    const tabs = baseTabs(c.dispatch);
    if (!tabs.find((t) => t.key === 'claude') && sessions.some((s) => s.role === 'claude')) {
      tabs.unshift({ key: 'claude', label: 'Claude', sessionId: '', term: false, state: '' });
    }
    for (const s of sessions) {
      if (s.role === 'claude') { tabs.find((t) => t.key === 'claude').state = s.state; continue; }
      if (s.role === 'term') { tabs.find((t) => t.key === 'term').state = s.state; continue; }
      // Other sessions (workflow plan/review nodes, …): live ones, or the
      // one already open.
      const ended = s.state === 'completed' || s.state === 'failed';
      if (ended && c.active !== 'ses:' + s.id) continue;
      tabs.push({ key: 'ses:' + s.id, label: s.name || s.id, sessionId: s.id, term: false, state: s.state, kind: s.kind });
    }
    c.tabs = tabs;
    const active = tabs.find((t) => t.key === c.active);
    if (active && active.state) c.sessionState = active.state;
    renderConsoleTabs();
    renderConsoleState();
  } catch (e) {
    // Listing is best-effort (older cloud_stack); the base tabs still work.
  }
}

function renderConsoleTabs() {
  const c = state.console;
  if (!c) return;
  const box = c.panel.querySelector('.console-tabs');
  box.innerHTML = c.tabs.map((t) => `
    <button class="console-tab${t.key === c.active ? ' active' : ''}" data-key="${escapeHtml(t.key)}"
      title="${escapeHtml(t.sessionId || t.label)}${t.state ? ' — ' + escapeHtml(t.state) : ''}">
      ${escapeHtml(clip(t.label, 22))}${t.state ? `<span class="console-dot st-${escapeHtml(t.state)}"></span>` : ''}
    </button>`).join('');
  box.querySelectorAll('.console-tab').forEach((b) => b.addEventListener('click', () => connectTab(b.dataset.key)));
}

function renderConsoleState() {
  const c = state.console;
  if (!c) return;
  const el = c.panel.querySelector('.console-state');
  const parts = [];
  const st = c.sessionState;
  if (st) parts.push(`<span class="console-sstate st-${escapeHtml(st)}">${escapeHtml(sessionStateText(st))}</span>`);
  if (c.status) parts.push(`<span class="console-status">${escapeHtml(c.status)}</span>`);
  el.innerHTML = parts.join(' · ');
  el.classList.toggle('warn', st === 'awaiting_login' || st === 'auth_failed');
}

async function connectTab(key, force = false) {
  const c = state.console;
  if (!c || !key) return;
  const tab = c.tabs.find((t) => t.key === key);
  if (!tab) return;
  if (c.active === key && !force && c.conn.ws) return;
  c.active = key;
  c.conn.close();
  c.term.reset();
  c.sessionState = tab.state || '';
  c.status = 'connecting…';
  renderConsoleTabs();
  renderConsoleState();
  try {
    const target = await ConsoleConnect(c.taskId, tab.sessionId || '', !!tab.term);
    if (state.console !== c || c.active !== key) return;
    c.sessionState = target.state || c.sessionState;
    tab.state = target.state || tab.state;
    c.status = '';
    renderConsoleTabs();
    renderConsoleState();
    c.conn.open(target.wsURL);
    c.term.focus();
  } catch (e) {
    if (state.console !== c) return;
    c.status = String(e.message || e);
    renderConsoleState();
  }
}

let fitTimer = null;
function fitConsoleSoon() {
  clearTimeout(fitTimer);
  fitTimer = setTimeout(() => {
    const c = state.console;
    if (!c || !c.panel.isConnected) return;
    try { c.fit.fit(); } catch (_) { /* not visible yet */ }
  }, 50);
}

function popConsole() {
  const c = state.console;
  if (!c) return;
  const host = $('console-modal-host');
  $('console-modal-title').textContent = `Console — ${c.taskId}`;
  host.appendChild(c.panel);
  c.popped = true;
  c.panel.classList.add('popped');
  c.panel.querySelector('.console-pop').textContent = 'Dock';
  $('modal-console').classList.remove('hidden');
  const box = document.getElementById('detail-console');
  if (box) box.innerHTML = '<div class="empty">Console is popped out.</div>';
  fitConsoleSoon();
  c.term.focus();
}

function unpopConsole() {
  const c = state.console;
  $('modal-console').classList.add('hidden');
  if (!c) return;
  c.popped = false;
  c.panel.classList.remove('popped');
  c.panel.querySelector('.console-pop').textContent = 'Pop out';
  const box = document.getElementById('detail-console');
  if (box && state.selectedTaskId === c.taskId) {
    box.innerHTML = '';
    box.appendChild(c.panel);
    fitConsoleSoon();
  } else {
    disposeConsole();
  }
}

function disposeConsole() {
  const c = state.console;
  if (!c) return;
  state.console = null;
  try { c.ro.disconnect(); } catch (_) { /* ignore */ }
  c.conn.dispose();
  c.term.dispose();
  c.panel.remove();
  if (c.popped) $('modal-console').classList.add('hidden');
}

// -------- dispatch proposal: workflow picker, environment editor, parameters --------

async function suggestCloudDispatch(taskId) {
  const box = document.getElementById('detail-cloud');
  if (!box) return;
  box.innerHTML = `<div class="cloud-head"><strong>Cloud</strong></div><div class="empty">asking chief for a suggestion (catalog + Claude)…</div>`;
  try {
    const [s, catalog, options] = await Promise.all([
      SuggestDispatch(taskId, ''),
      DispatchCatalog(taskId).catch(() => null),
      RecipeOptions(taskId).catch(() => null),
    ]);
    state.pendingSuggestion = s;
    state.dispatchUI = {
      taskId,
      catalog: catalog?.entries || null,
      options,
      env: cloneEnv(s.env),
      envEdited: false,
      saveEnv: false,
      paramText: {},
      problems: s.suggestion?.problems || [],
      busy: '',
    };
    resetParamText(s);
    renderSuggestion(s);
  } catch (e) {
    state.pendingSuggestion = null;
    box.innerHTML = `<div class="cloud-error">${escapeHtml(String(e.message || e))}</div>`;
  }
}

function cloneEnv(env) {
  return { base: env?.base || '', packs: [...(env?.packs || [])], bundle: env?.bundle || '' };
}

function selectedWorkflow(s) {
  const sug = s.suggestion || {};
  return sug.mode === 'workflow' && sug.workflow ? sug.workflow : 'interactive-session';
}

function catalogEntry(name) {
  return (state.dispatchUI?.catalog || []).find((e) => e.name === name) || null;
}

// paramKind: 'string' cells are sent as typed; 'json' cells are parsed.
// Declared string/enum fields are strings; other declared types are JSON;
// undeclared parameters keep the kind of the value chief suggested.
function paramKind(entry, name) {
  const f = entry?.parameterSpec?.[name];
  if (f) return f.type === 'string' || (f.enum && f.enum.length > 0) ? 'string' : 'json';
  return state.dispatchUI?.paramKinds?.[name] || 'string';
}

function resetParamText(s) {
  const ui = state.dispatchUI;
  const entry = catalogEntry(selectedWorkflow(s));
  ui.paramText = {};
  ui.paramKinds = {};
  for (const [k, v] of Object.entries(s.plan?.parameters || {})) {
    ui.paramKinds[k] = typeof v === 'string' ? 'string' : 'json';
    ui.paramText[k] = paramKind(entry, k) === 'string' && typeof v === 'string' ? v : JSON.stringify(v);
  }
}

function paramNames(entry, s) {
  const names = new Set();
  (entry?.parameters || []).forEach((n) => names.add(n));
  Object.keys(entry?.parameterSpec || {}).forEach((n) => names.add(n));
  Object.keys(s.plan?.parameters || {}).forEach((n) => names.add(n));
  Object.keys(state.dispatchUI?.paramText || {}).forEach((n) => names.add(n));
  return [...names].sort();
}

// parseParams turns the editor's text cells into typed values. Returns
// {params, errors}.
function parseParams(entry) {
  const ui = state.dispatchUI;
  const params = {};
  const errors = [];
  for (const [k, text] of Object.entries(ui.paramText)) {
    if (text === '' || text == null) continue;
    if (paramKind(entry, k) === 'string') { params[k] = text; continue; }
    try {
      params[k] = JSON.parse(text);
    } catch (_) {
      if (entry?.parameterSpec?.[k]) errors.push(`parameter "${k}": not valid JSON`);
      else params[k] = text; // undeclared shape: accept as a string
    }
  }
  return { params, errors };
}

function renderSuggestion(s) {
  const box = document.getElementById('detail-cloud');
  if (!box) return;
  const ui = state.dispatchUI;
  const sug = s.suggestion || {};
  const plan = s.plan || {};
  const wf = selectedWorkflow(s);
  const entry = catalogEntry(wf);
  const isWorkflow = wf !== 'interactive-session';

  // Workflow picker.
  let entries = ui.catalog || [{ name: 'interactive-session', title: 'Interactive Claude session', builtin: true }];
  if (!entries.find((e) => e.name === wf)) entries = [...entries, { name: wf, title: '(not in catalog)' }];
  const wfOptions = entries.map((e) => {
    const label = e.title ? `${e.title} — ${e.name}${e.version ? '@' + e.version : ''}` : e.name;
    return `<option value="${escapeHtml(e.name)}" ${e.name === wf ? 'selected' : ''}>${escapeHtml(label)}</option>`;
  }).join('');
  const help = entry ? [
    entry.summary ? `<div>${escapeHtml(entry.summary)}</div>` : '',
    entry.whenToUse ? `<div><em>When to use:</em> ${escapeHtml(entry.whenToUse)}</div>` : '',
    entry.interactive && !entry.builtin ? `<div><em>Needs a human at some point (gates or an attended session).</em></div>` : '',
  ].join('') : '';

  box.innerHTML = `
    <div class="cloud-head"><strong>Proposed dispatch</strong> → ${escapeHtml(s.endpoint)} · <code>${escapeHtml(s.branch)}</code></div>
    <div class="dp-row"><label>Workflow</label>
      <select id="dp-workflow" ${ui.busy ? 'disabled' : ''}>${wfOptions}</select></div>
    <div class="dp-help">${help}</div>
    ${ui.busy ? `<div class="empty">${escapeHtml(ui.busy)}</div>` : ''}
    <div class="dp-section"><div class="dp-title">Environment</div>${envEditorHTML()}</div>
    ${isWorkflow ? `<div class="dp-section"><div class="dp-title">Parameters</div>${paramsTableHTML(entry, s)}</div>` : ''}
    ${sug.rationale ? `<div class="cloud-why">${escapeHtml(sug.rationale)}${sug.source ? ` [${escapeHtml(sug.source)}]` : ''}</div>` : ''}
    <div id="dp-problems">${problemsHTML()}</div>
    <div class="cloud-actions">
      <button id="btn-cloud-confirm" class="primary">Confirm dispatch</button>
      <button id="btn-cloud-interactive" title="Skip the workflow; run an interactive Claude session">Interactive instead</button>
      <button id="btn-cloud-cancel">Cancel</button>
    </div>`;
  updateConfirmEnabled();

  document.getElementById('dp-workflow').addEventListener('change', (e) => resuggest(s, e.target.value));
  wireEnvEditor();
  if (isWorkflow) wireParamsTable(entry, s);
  document.getElementById('btn-cloud-confirm').addEventListener('click', () => confirmFromUI(s));
  document.getElementById('btn-cloud-interactive').addEventListener('click', () =>
    confirmCloudDispatch({ ...plan, mode: 'interactive-session', workflow: '', version: '', digest: '', parameters: null, env: ui.env, add_packs: null, bundle: '' }, ui.saveEnv));
  document.getElementById('btn-cloud-cancel').addEventListener('click', () => {
    state.pendingSuggestion = null;
    state.dispatchUI = null;
    renderCloudSection(s.task.id);
  });
}

async function resuggest(s, workflow) {
  const ui = state.dispatchUI;
  ui.busy = 'refilling parameters for ' + workflow + '…';
  renderSuggestion(s);
  try {
    const next = await SuggestDispatch(s.task.id, workflow);
    if (state.dispatchUI !== ui) return;
    state.pendingSuggestion = next;
    if (!ui.envEdited) ui.env = cloneEnv(next.env);
    ui.problems = next.suggestion?.problems || [];
    resetParamText(next);
    ui.busy = '';
    renderSuggestion(next);
  } catch (e) {
    ui.busy = '';
    ui.problems = [String(e.message || e)];
    renderSuggestion(s);
  }
}

function envEditorHTML() {
  const ui = state.dispatchUI;
  const env = ui.env;
  const o = ui.options;
  if (!o) {
    return `
      <div class="dp-row"><label>Base</label><input id="dp-base" type="text" value="${escapeHtml(env.base)}"/></div>
      <div class="dp-row"><label>Bundle</label><input id="dp-bundle" type="text" value="${escapeHtml(env.bundle)}" placeholder="(none)"/></div>
      <div class="dp-row"><label>Packs</label><input id="dp-packs" type="text" value="${escapeHtml(env.packs.join(', '))}"/></div>
      <div class="dp-hint">Couldn't list the endpoint's recipe options; edit names directly.</div>
      ${saveEnvHTML()}`;
  }
  const bases = [...(o.bases || [])];
  if (env.base && !bases.find((b) => b.name === env.base)) bases.push({ name: env.base, description: '(not listed)' });
  const bundles = [...(o.bundles || [])];
  if (env.bundle && !bundles.find((b) => b.name === env.bundle)) bundles.push({ name: env.bundle, description: '(not listed)' });
  const packs = [...(o.packs || [])];
  for (const p of env.packs) if (!packs.find((x) => x.name === p)) packs.push({ name: p, description: '(not listed)' });
  const bundle = bundles.find((b) => b.name === env.bundle);
  const fromBundle = new Set(bundle?.packs || []);
  return `
    <div class="dp-row"><label>Base</label><select id="dp-base">
      ${bases.map((b) => `<option value="${escapeHtml(b.name)}" ${b.name === env.base ? 'selected' : ''} title="${escapeHtml(b.description || '')}">${escapeHtml(b.name)}</option>`).join('')}
    </select></div>
    <div class="dp-row"><label>Bundle</label><select id="dp-bundle">
      <option value="" ${!env.bundle ? 'selected' : ''}>(none)</option>
      ${bundles.map((b) => `<option value="${escapeHtml(b.name)}" ${b.name === env.bundle ? 'selected' : ''} title="${escapeHtml(b.description || '')}">${escapeHtml(b.name)}</option>`).join('')}
    </select></div>
    ${bundle && bundle.packs?.length ? `<div class="dp-hint">bundle ${escapeHtml(bundle.name)} adds: ${escapeHtml(bundle.packs.join(', '))}${bundle.suggestedBase && bundle.suggestedBase !== env.base ? ` · suggests base ${escapeHtml(bundle.suggestedBase)}` : ''}</div>` : ''}
    <div class="dp-packs">
      ${packs.map((p) => {
        const tip = [p.description, p.requires?.length ? 'requires ' + p.requires.join(', ') : ''].filter(Boolean).join(' · ');
        return `<label class="dp-pack${fromBundle.has(p.name) ? ' via-bundle' : ''}" title="${escapeHtml(tip)}">
          <input type="checkbox" value="${escapeHtml(p.name)}" ${env.packs.includes(p.name) ? 'checked' : ''}/> ${escapeHtml(p.name)}</label>`;
      }).join('')}
    </div>
    ${saveEnvHTML()}`;
}

function saveEnvHTML() {
  return `<label class="dp-save"><input id="dp-save-env" type="checkbox" ${state.dispatchUI.saveEnv ? 'checked' : ''}/> Save as project default (.chief/project.yaml cloud.recipe)</label>`;
}

function wireEnvEditor() {
  const ui = state.dispatchUI;
  const s = () => state.pendingSuggestion;
  const changed = (rerender) => { ui.envEdited = true; if (rerender) renderSuggestion(s()); };
  const base = document.getElementById('dp-base');
  const bundle = document.getElementById('dp-bundle');
  const packsText = document.getElementById('dp-packs');
  base?.addEventListener('change', (e) => { ui.env.base = e.target.value.trim(); changed(false); });
  bundle?.addEventListener('change', (e) => { ui.env.bundle = e.target.value.trim(); changed(!!ui.options); });
  if (packsText && packsText.tagName === 'INPUT') {
    packsText.addEventListener('change', (e) => {
      ui.env.packs = e.target.value.split(',').map((x) => x.trim()).filter(Boolean);
      changed(false);
    });
  }
  document.querySelectorAll('.dp-packs input[type=checkbox]').forEach((cb) => cb.addEventListener('change', () => {
    const name = cb.value;
    ui.env.packs = cb.checked ? [...new Set([...ui.env.packs, name])] : ui.env.packs.filter((p) => p !== name);
    changed(false);
  }));
  document.getElementById('dp-save-env')?.addEventListener('change', (e) => { ui.saveEnv = e.target.checked; });
}

function paramsTableHTML(entry, s) {
  const ui = state.dispatchUI;
  const names = paramNames(entry, s);
  if (!names.length) return '<div class="dp-hint">This workflow declares no parameters.</div>';
  const required = new Set(entry?.parameters || []);
  for (const [n, f] of Object.entries(entry?.parameterSpec || {})) {
    if (f.optional) required.delete(n); else required.add(n);
  }
  const rows = names.map((n) => {
    const f = entry?.parameterSpec?.[n];
    const hint = entry?.parameterHints?.[n] || f?.description || '';
    const auto = n === entry?.workspaceParam || ui.paramText[n] === '${workspaceId}';
    const type = f ? (f.enum?.length ? 'enum' : f.type) : '';
    const val = ui.paramText[n] ?? '';
    const isLong = paramKind(entry, n) === 'json' || val.length > 60 || val.includes('\n');
    const input = f?.enum?.length
      ? `<select data-param="${escapeHtml(n)}"><option value=""></option>${f.enum.map((v) => `<option ${v === val ? 'selected' : ''}>${escapeHtml(v)}</option>`).join('')}</select>`
      : isLong
        ? `<textarea data-param="${escapeHtml(n)}" rows="${Math.min(6, Math.max(2, val.split('\n').length))}">${escapeHtml(val)}</textarea>`
        : `<input type="text" data-param="${escapeHtml(n)}" value="${escapeHtml(val)}"/>`;
    return `<tr>
      <td class="dp-pname" title="${escapeHtml(hint)}">${escapeHtml(n)}${required.has(n) ? '<span class="dp-req">*</span>' : ''}</td>
      <td class="dp-ptype">${escapeHtml(type)}</td>
      <td>${input}${auto ? '<div class="dp-hint">filled in by chief once the workspace exists</div>' : ''}</td>
    </tr>`;
  }).join('');
  return `<table class="dp-params"><tbody>${rows}</tbody></table>
    <div class="dp-hint">Strings as-is; objects, arrays, numbers and booleans as JSON.</div>`;
}

let validateTimer = null;
function wireParamsTable(entry, s) {
  const ui = state.dispatchUI;
  document.querySelectorAll('[data-param]').forEach((el) => {
    const ev = el.tagName === 'SELECT' ? 'change' : 'input';
    el.addEventListener(ev, () => {
      ui.paramText[el.dataset.param] = el.value;
      clearTimeout(validateTimer);
      validateTimer = setTimeout(() => validateParamsUI(entry), 250);
    });
  });
}

async function validateParamsUI(entry) {
  const ui = state.dispatchUI;
  if (!ui) return;
  const { params, errors } = parseParams(entry);
  let problems = [...errors];
  if (entry && !entry.builtin) {
    try {
      const res = await ValidateParams(entry.parameters || [], entry.parameterSpec || {}, params);
      problems = problems.concat(res.problems || []);
    } catch (e) {
      problems.push(String(e.message || e));
    }
  }
  if (state.dispatchUI !== ui) return;
  ui.problems = problems;
  const box = document.getElementById('dp-problems');
  if (box) box.innerHTML = problemsHTML();
  updateConfirmEnabled();
}

function problemsHTML() {
  return (state.dispatchUI?.problems || []).map((p) => `<div class="cloud-error">${escapeHtml(p)}</div>`).join('');
}

function updateConfirmEnabled() {
  const b = document.getElementById('btn-cloud-confirm');
  if (b) b.disabled = !!(state.dispatchUI?.problems || []).length || !!state.dispatchUI?.busy;
}

async function confirmFromUI(s) {
  const ui = state.dispatchUI;
  const wf = selectedWorkflow(s);
  const entry = catalogEntry(wf);
  let plan = { ...s.plan, env: ui.env, add_packs: null, bundle: '' };
  if (wf !== 'interactive-session') {
    const { params, errors } = parseParams(entry);
    if (errors.length) { ui.problems = errors; renderSuggestion(s); return; }
    if (entry && !entry.builtin) {
      const res = await ValidateParams(entry.parameters || [], entry.parameterSpec || {}, params);
      if ((res.problems || []).length) { ui.problems = res.problems; renderSuggestion(s); return; }
      plan.parameters = res.parameters || params;
    } else {
      plan.parameters = params;
    }
  }
  if (!ui.env.base && !ui.env.packs.length && !ui.env.bundle) plan.env = null;
  await confirmCloudDispatch(plan, ui.saveEnv && !!plan.env);
}

async function confirmCloudDispatch(plan, saveEnv = false) {
  if (plan.env && !plan.env.base && !(plan.env.packs || []).length && !plan.env.bundle) plan = { ...plan, env: null };
  try {
    await StartDispatch(plan, !!(saveEnv && plan.env));
    showToast(`dispatched ${plan.task_id} to the cloud${saveEnv && plan.env ? ' (environment saved as project default)' : ''}`);
  } catch (e) {
    showToast(`dispatch: ${String(e.message || e)}`, true);
  }
  state.pendingSuggestion = null;
  state.dispatchUI = null;
  await loadBoard();
  renderBacklog();
  renderCloudSection(plan.task_id);
}

async function renderCloudGates(taskId) {
  const box = document.getElementById('cloud-gates');
  if (!box) return;
  try {
    const resp = await ListGates();
    const gates = (resp.gates || []).filter(g => g.task_id === taskId);
    box.innerHTML = gates.map(g => `
      <div class="cloud-gate">
        <div>${escapeHtml(g.human_task.question || 'approval needed')}</div>
        <button class="primary" data-gate="${escapeHtml(g.human_task.id)}" data-decision="approve">Approve</button>
        <button class="danger" data-gate="${escapeHtml(g.human_task.id)}" data-decision="reject">Reject</button>
      </div>`).join('');
    box.querySelectorAll('button[data-gate]').forEach(b => b.addEventListener('click', async () => {
      try {
        await RespondGate(b.dataset.gate, b.dataset.decision, '');
        showToast(`${b.dataset.decision}d`);
        box.innerHTML = '';
      } catch (e) {
        showToast(`gate: ${String(e.message || e)}`, true);
      }
    }));
  } catch (e) {
    box.innerHTML = '';
  }
}
